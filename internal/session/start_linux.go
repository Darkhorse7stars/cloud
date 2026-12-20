package session

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// procInfo returns when process pid started, its kernel-attested parent pid,
// and its resolved executable path from /proc.
func procInfo(pid int) (time.Time, int, string, error) {
	pidStr := strconv.Itoa(pid)
	b, err := os.ReadFile("/proc/" + pidStr + "/stat")
	if err != nil {
		return time.Time{}, 0, "", err
	}
	// The command name is in parentheses and may contain spaces; the fields after the
	// last ')' are numbered from 3 (f[0]=state, f[1]=ppid, ..., f[19]=starttime).
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return time.Time{}, 0, "", errors.New("session: unreadable process record")
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return time.Time{}, 0, "", errors.New("session: unreadable process record")
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return time.Time{}, 0, "", err
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return time.Time{}, 0, "", err
	}
	up, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, 0, "", err
	}
	exe, _ := os.Readlink("/proc/" + pidStr + "/exe")
	exe = strings.TrimSuffix(exe, " (deleted)")
	for _, line := range strings.Split(string(up), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, 0, "", err
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * time.Second / 100), ppid, exe, nil
		}
	}
	return time.Time{}, 0, "", errors.New("session: no boot time")
}
