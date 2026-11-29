//go:build linux

package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
)

// setnsSysctls reads sysctls inside the network namespace of pid.
//
// /proc/sys/net/* answers for the network namespace of the thread that opens
// the file, so reading /proc/PID/root/proc/sys/net/... from the host shows the
// HOST's values. Instead, a dedicated goroutine locks itself to its OS thread,
// joins the namespace with setns(2) and reads /proc/sys/net there. The thread
// is never unlocked: when the goroutine exits, the Go runtime terminates the
// thread instead of reusing it, so no other goroutine ever runs in that
// namespace. Read-only: setns changes only this thread, and nothing is written.
func setnsSysctls(pid int, names []string) []SysctlReading {
	ch := make(chan []SysctlReading, 1)
	go func() {
		runtime.LockOSThread() // deliberately never unlocked
		ch <- readInNetns(pid, names)
	}()
	return <-ch
}

func readInNetns(pid int, names []string) []SysctlReading {
	f, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return netnsStatusAll(names, classifyReadErr(err))
	}
	defer f.Close()
	trap, ok := setnsTrap()
	if !ok {
		return netnsStatusAll(names, readUnreadable)
	}
	if _, _, errno := syscall.RawSyscall(trap, f.Fd(), syscall.CLONE_NEWNET, 0); errno != 0 {
		status := readUnreadable
		if errno == syscall.EPERM || errno == syscall.EACCES {
			status = readNeedsRoot
		}
		return netnsStatusAll(names, status)
	}
	out := make([]SysctlReading, 0, len(names))
	for _, name := range names {
		b, err := os.ReadFile(sysctlPath(name))
		switch {
		case err != nil:
			out = append(out, SysctlReading{Name: name, Status: classifyReadErr(err)})
		default:
			out = append(out, SysctlReading{Name: name, Value: strings.TrimSpace(string(b)), Status: readOK})
		}
	}
	return out
}

// setnsTrap is the setns(2) system call number. The frozen syscall package
// does not define SYS_SETNS on every architecture (linux/amd64 lacks it), so
// the numbers come from the kernel's syscall tables.
func setnsTrap() (uintptr, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 308, true
	case "arm64", "riscv64", "loong64":
		return 268, true
	case "386":
		return 346, true
	case "arm":
		return 375, true
	case "ppc64", "ppc64le":
		return 350, true
	case "s390x":
		return 339, true
	case "mips64", "mips64le":
		return 5303, true
	}
	return 0, false
}
