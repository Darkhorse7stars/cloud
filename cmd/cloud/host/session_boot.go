package host

import (
	"strconv"
	"strings"

	"hanzo.ai/cloud/manifest"
)

// parseProcPPID extracts field 4 (ppid) from a Linux /proc/<pid>/stat line.
// The comm field in parentheses may contain spaces or parentheses, so fields are
// parsed strictly after the last ')'.
func parseProcPPID(stat string) (int, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:])
	if len(f) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil || ppid <= 0 {
		return 0, false
	}
	return ppid, true
}

func matchSpawnedApp(name string) (string, bool) {
	for _, a := range manifest.Apps {
		if a.Name == name && !a.Embedded && !a.Coresident {
			return a.Name, true
		}
	}
	return "", false
}
