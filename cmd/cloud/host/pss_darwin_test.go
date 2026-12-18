//go:build darwin

package host

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type procMemSample struct {
	PSSBytes        uint64
	PrivateRSSBytes uint64
	RSSBytes        uint64
	Method          string
}

func parseSizeBytes(tok string) uint64 {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return 0
	}
	mult := float64(1)
	switch tok[len(tok)-1] {
	case 'K', 'k':
		mult = 1024
		tok = tok[:len(tok)-1]
	case 'M', 'm':
		mult = 1024 * 1024
		tok = tok[:len(tok)-1]
	case 'G', 'g':
		mult = 1024 * 1024 * 1024
		tok = tok[:len(tok)-1]
	case 'B', 'b':
		tok = tok[:len(tok)-1]
	}
	v, err := strconv.ParseFloat(tok, 64)
	if err != nil || v < 0 {
		return 0
	}
	return uint64(v * mult)
}

func sampleProcMem(pid int) procMemSample {
	if pid <= 0 {
		pid = os.Getpid()
	}
	pidStr := strconv.Itoa(pid)
	out := procMemSample{Method: "darwin:vmmap+ps"}
	if b, err := exec.Command("ps", "-o", "rss=", "-p", pidStr).Output(); err == nil {
		if kb, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); err == nil {
			out.RSSBytes = kb * 1024
		}
	}
	if b, err := exec.Command("vmmap", "-summary", pidStr).Output(); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "Physical footprint:") {
				fields := strings.Fields(line)
				if len(fields) >= 3 {
					fp := parseSizeBytes(fields[2])
					out.PSSBytes = fp
					out.PrivateRSSBytes = fp
				}
				break
			}
		}
	}
	if out.PSSBytes == 0 {
		out.PSSBytes = out.RSSBytes
		out.PrivateRSSBytes = out.RSSBytes
	}
	return out
}
