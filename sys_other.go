//go:build !linux && !darwin

package main

import (
	"errors"
	"time"
)

// Only Linux (the generator host) and macOS are supported targets. On other
// platforms the tool builds but refuses to read a password it cannot hide.

func fdLimit() (cur, max uint64, err error) { return 0, 0, errors.New("unsupported platform") }
func processCPUTime() (time.Duration, bool) { return 0, false }
func peakRSSBytes() int64                   { return 0 }
func isTerminal(int) bool                   { return true }
func disableEcho(int) (func(), error)       { return nil, errors.New("unsupported platform") }
