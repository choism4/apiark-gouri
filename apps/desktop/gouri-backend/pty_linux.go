//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type ptySession struct {
	master *os.File
	cmd    *exec.Cmd
}

func (s *ptySession) Read(p []byte) (int, error) {
	return s.master.Read(p)
}

func (s *ptySession) Write(p []byte) (int, error) {
	return s.master.Write(p)
}

func (s *ptySession) Resize(cols, rows uint16) error {
	ws := &unix.Winsize{Row: rows, Col: cols}
	return unix.IoctlSetWinsize(int(s.master.Fd()), unix.TIOCSWINSZ, ws)
}

func (s *ptySession) Wait() error {
	if s.cmd != nil {
		return s.cmd.Wait()
	}
	return nil
}

func (s *ptySession) Close() error {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	if s.master != nil {
		return s.master.Close()
	}
	return nil
}

func openNativePTY(cols, rows uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := master.Fd()

	// Unlock slave PTY (TIOCSPTLCK with int 0).
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, unix.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", errno)
	}

	// Query slave PTY number (TIOCGPTN).
	var ptyNum uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, unix.TIOCGPTN, uintptr(unsafe.Pointer(&ptyNum))); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", errno)
	}

	slaveName := fmt.Sprintf("/dev/pts/%d", ptyNum)
	slave, err := os.OpenFile(slaveName, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}

	ws := &unix.Winsize{Row: rows, Col: cols}
	_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	return master, slave, nil
}

func spawnNativeTerminal(cols, rows uint16, cwd string) (*ptySession, error) {
	master, slave, err := openNativePTY(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("failed to open PTY: %w", err)
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		if _, statErr := os.Stat("/bin/bash"); statErr == nil {
			shell = "/bin/bash"
		} else {
			shell = "/bin/sh"
		}
	}
	cmd := exec.Command(shell)
	if cwd != "" {
		cmd.Dir = cwd
	} else if home, hErr := os.UserHomeDir(); hErr == nil {
		cmd.Dir = home
	}
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
	}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, fmt.Errorf("failed to spawn shell: %w", err)
	}
	_ = slave.Close()
	return &ptySession{master: master, cmd: cmd}, nil
}
