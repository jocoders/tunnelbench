//go:build darwin

package main

import "syscall"

// platformHostInfo reads what macOS offers via sysctl; never fails.
func platformHostInfo() (kernelRelease, cpuModel string, memTotal int64) {
	kernelRelease, _ = syscall.Sysctl("kern.osrelease")
	cpuModel, _ = syscall.Sysctl("machdep.cpu.brand_string")
	memTotal = -1
	// hw.memsize is a raw little-endian uint64; syscall.Sysctl drops a
	// trailing zero byte, so pad back to 8.
	if s, err := syscall.Sysctl("hw.memsize"); err == nil && len(s) <= 8 {
		b := make([]byte, 8)
		copy(b, s)
		var v uint64
		for i := 7; i >= 0; i-- { // little-endian
			v = v<<8 | uint64(b[i])
		}
		memTotal = int64(v)
	}
	return kernelRelease, cpuModel, memTotal
}
