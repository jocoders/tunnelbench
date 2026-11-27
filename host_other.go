//go:build !darwin

package main

// platformHostInfo has nothing beyond /proc to offer here (Linux reads /proc
// directly in hostInfo; other platforms report unknown values).
func platformHostInfo() (kernelRelease, cpuModel string, memTotal int64) { return "", "", -1 }
