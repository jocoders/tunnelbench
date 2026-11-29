//go:build !linux

package main

// setnsSysctls: network namespaces exist only on Linux (inspect static runs
// only there); elsewhere every value is unreadable.
func setnsSysctls(pid int, names []string) []SysctlReading {
	return netnsStatusAll(names, readUnreadable)
}
