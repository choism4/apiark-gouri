//go:build darwin

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

// macOS Darwin PTY ioctl constants (from <sys/ttycom.h>)
const (
	darwinTIOCPTYGRANT = 0x20007454
	darwinTIOCPTYUNLK  = 0x20007452
	darwinTIOCPTYGNAME = 0x40807453
	darwinTIOCSWINSZ   = 0x80087467
)

type ptyWinsize struct {
	Rows   uint16
	Cols   uint16
	Xpixel uint16
	Ypixel uint16
}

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
	ws := ptyWinsize{Rows: rows, Cols: cols}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, s.master.Fd(), darwinTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	if errno != 0 {
		return errno
	}
	return nil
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
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := master.Fd()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYGRANT, 0); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYUNLK, 0); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", errno)
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", errno)
	}
	slaveName := string(bytes.TrimRight(nameBuf[:], "\x00"))
	slave, err := os.OpenFile(slaveName, os.O_RDWR, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	ws := ptyWinsize{Rows: rows, Cols: cols}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, darwinTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	return master, slave, nil
}

func spawnNativeTerminal(cols, rows uint16, cwd string) (*ptySession, error) {
	master, slave, err := openNativePTY(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("failed to open PTY: %w", err)
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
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
