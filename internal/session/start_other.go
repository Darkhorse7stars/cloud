//go:build !linux && !darwin

package session

import (
	"errors"
	"time"
)

func procStart(int) (time.Time, error) {
	return time.Time{}, errors.New("session: process identity needs linux or darwin")
}
