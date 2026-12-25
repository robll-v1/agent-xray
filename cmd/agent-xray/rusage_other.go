//go:build !darwin && !linux

package main

import "runtime"

func getMaxRSSMB() float64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.Sys) / (1024.0 * 1024.0)
}
