//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const procThreadAttributePseudoConsole = 0x00020016

var (
	kernel32DLL              = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePseudoConsole  = kernel32DLL.NewProc("CreatePseudoConsole")
	procResizePseudoConsole  = kernel32DLL.NewProc("ResizePseudoConsole")
	procClosePseudoConsole   = kernel32DLL.NewProc("ClosePseudoConsole")
)

type ptySession struct {
	mu      sync.Mutex
	hpc     windows.Handle
	inPipe  *os.File
	outPipe *os.File
	proc    windows.Handle
	cmd     *exec.Cmd
	closed  bool
}

func (s *ptySession) Read(p []byte) (int, error) {
	return s.outPipe.Read(p)
}

func (s *ptySession) Write(p []byte) (int, error) {
	return s.inPipe.Write(p)
}

func (s *ptySession) Resize(cols, rows uint16) error {
	s.mu.Lock()
	hpc := s.hpc
	s.mu.Unlock()
	if hpc == 0 {
		return nil
	}
	coord := uintptr(uint32(cols) | (uint32(rows) << 16))
	r1, _, err := procResizePseudoConsole.Call(uintptr(hpc), coord)
	if r1 != 0 {
		return fmt.Errorf("ResizePseudoConsole failed: HRESULT 0x%x (%v)", r1, err)
	}
	return nil
}

func (s *ptySession) Wait() error {
	if s.cmd != nil {
		return s.cmd.Wait()
	}
	if s.proc != 0 {
		_, err := windows.WaitForSingleObject(s.proc, windows.INFINITE)
		return err
	}
	return nil
}

func (s *ptySession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	hpc := s.hpc
	s.hpc = 0
	proc := s.proc
	s.proc = 0
	s.mu.Unlock()

	if hpc != 0 {
		_, _, _ = procClosePseudoConsole.Call(uintptr(hpc))
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	if proc != 0 {
		_ = windows.TerminateProcess(proc, 1)
		_ = windows.CloseHandle(proc)
	}
	if s.inPipe != nil {
		_ = s.inPipe.Close()
	}
	if s.outPipe != nil {
		_ = s.outPipe.Close()
	}
	return nil
}

func windowsShellPath() string {
	if comspec := os.Getenv("COMSPEC"); comspec != "" {
		return comspec
	}
	return "cmd.exe"
}

func spawnNativeTerminal(cols, rows uint16, cwd string) (*ptySession, error) {
	if cwd == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cwd = home
		}
	}
	if procCreatePseudoConsole.Find() == nil {
		if sess, err := spawnConPTY(cols, rows, cwd); err == nil {
			return sess, nil
		}
	}
	return spawnPipedShell(cwd)
}

func spawnConPTY(cols, rows uint16, cwd string) (*ptySession, error) {
	var inRead, inWrite windows.Handle
	var outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return nil, err
	}

	coord := uintptr(uint32(cols) | (uint32(rows) << 16))
	var hpc windows.Handle
	r1, _, callErr := procCreatePseudoConsole.Call(
		coord,
		uintptr(inRead),
		uintptr(outWrite),
		0,
		uintptr(unsafe.Pointer(&hpc)),
	)
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	if r1 != 0 {
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, fmt.Errorf("CreatePseudoConsole failed: HRESULT 0x%x (%v)", r1, callErr)
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		_, _, _ = procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, err
	}
	defer attrList.Delete()

	if err := attrList.Update(
		procThreadAttributePseudoConsole,
		*(*unsafe.Pointer)(unsafe.Pointer(&hpc)), // the handle itself, not its address
		unsafe.Sizeof(hpc),
	); err != nil {
		_, _, _ = procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, err
	}

	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.ProcThreadAttributeList = attrList.List()

	cmdLine, err := windows.UTF16PtrFromString(windowsShellPath())
	if err != nil {
		_, _, _ = procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, err
	}
	var dirPtr *uint16
	if cwd != "" {
		dirPtr, _ = windows.UTF16PtrFromString(cwd)
	}

	var pi windows.ProcessInformation
	if err := windows.CreateProcess(
		nil,
		cmdLine,
		nil,
		nil,
		false,
		windows.EXTENDED_STARTUPINFO_PRESENT,
		nil,
		dirPtr,
		&siEx.StartupInfo,
		&pi,
	); err != nil {
		_, _, _ = procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, err
	}
	_ = windows.CloseHandle(pi.Thread)

	return &ptySession{
		hpc:     hpc,
		inPipe:  os.NewFile(uintptr(inWrite), "conpty-in"),
		outPipe: os.NewFile(uintptr(outRead), "conpty-out"),
		proc:    pi.Process,
	}, nil
}

func spawnPipedShell(cwd string) (*ptySession, error) {
	cmd := exec.Command(windowsShellPath())
	if cwd != "" {
		cmd.Dir = cwd
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout

	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		_, _ = io.Copy(stdinPipe, inR)
		_ = stdinPipe.Close()
	}()

	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	go func() {
		_, _ = io.Copy(outW, stdoutPipe)
		_ = outW.Close()
	}()

	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}
	return &ptySession{
		inPipe:  inW,
		outPipe: outR,
		cmd:     cmd,
	}, nil
}
