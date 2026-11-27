//go:build kernelstub

package main

// Built only with -tags kernelstub (the e2e tests build the binary this
// way): the binary then reports a fixed healthy generator instead of reading
// the host kernel, so e2e results do not depend on the test machine.
func init() { defaultKernel = newHealthyKernel() }
