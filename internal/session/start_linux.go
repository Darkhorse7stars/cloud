package session

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// procStart is when process pid started, from the kernel's tick count since boot.
func procStart(pid int) (time.Time, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return time.Time{}, err
	}
	// The command name is in parentheses and may contain spaces; the fields after the
	// last ')' are numbered from 3.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return time.Time{}, errors.New("session: unreadable process record")
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return time.Time{}, errors.New("session: unreadable process record")
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	up, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(up), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * time.Second / 100), nil
		}
	}
	return time.Time{}, errors.New("session: no boot time")
}
