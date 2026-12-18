//go:build !linux && !darwin

package host

import "runtime"

type procMemSample struct {
	PSSBytes        uint64
	PrivateRSSBytes uint64
	RSSBytes        uint64
	Method          string
}

func sampleProcMem(_ int) procMemSample {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return procMemSample{
		PSSBytes:        ms.Sys,
		PrivateRSSBytes: ms.HeapInuse,
		RSSBytes:        ms.Sys,
		Method:          "go:runtime.MemStats",
	}
}
