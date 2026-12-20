//go:build !linux && !darwin

package session

import (
	"errors"
	"time"
)

func procInfo(int) (time.Time, int, string, error) {
	return time.Time{}, 0, "", errors.New("session: process identity needs linux or darwin")
}
