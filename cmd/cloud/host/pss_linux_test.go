//go:build linux

package host

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type procMemSample struct {
	PSSBytes        uint64
	PrivateRSSBytes uint64
	RSSBytes        uint64
	Method          string
}

func sampleProcMem(pid int) procMemSample {
	if pid <= 0 {
		pid = os.Getpid()
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return procMemSample{Method: "smaps_rollup_unavailable"}
	}
	var out procMemSample
	out.Method = "linux:/proc/smaps_rollup"
	var privClean, privDirty uint64
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		bytes := kb * 1024
		switch fields[0] {
		case "Pss:":
			out.PSSBytes = bytes
		case "Rss:":
			out.RSSBytes = bytes
		case "Private_Clean:":
			privClean = bytes
		case "Private_Dirty:":
			privDirty = bytes
		}
	}
	out.PrivateRSSBytes = privClean + privDirty
	return out
}
