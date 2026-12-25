//go:build darwin

package main

import "syscall"

func getMaxRSSMB() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	// On Darwin, ru.Maxrss is reported in bytes.
	return float64(ru.Maxrss) / (1024.0 * 1024.0)
}
