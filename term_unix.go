//go:build linux || darwin

package main

import (
	"syscall"
	"unsafe"
)

func getTermios(fd int) (*syscall.Termios, error) {
	var t syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlGetTermios, uintptr(unsafe.Pointer(&t))); e != 0 {
		return nil, e
	}
	return &t, nil
}

func setTermios(fd int, t *syscall.Termios) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlSetTermios, uintptr(unsafe.Pointer(t))); e != 0 {
		return e
	}
	return nil
}

func isTerminal(fd int) bool {
	_, err := getTermios(fd)
	return err == nil
}

// disableEcho turns off terminal echo and returns a function that restores
// the original state. Line editing and Ctrl+C (ISIG) stay enabled.
func disableEcho(fd int) (restore func(), err error) {
	orig, err := getTermios(fd)
	if err != nil {
		return nil, err
	}
	noEcho := *orig
	noEcho.Lflag &^= syscall.ECHO
	if err := setTermios(fd, &noEcho); err != nil {
		return nil, err
	}
	return func() { _ = setTermios(fd, orig) }, nil
}
