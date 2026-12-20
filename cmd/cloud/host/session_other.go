//go:build !linux

package host

import (
	"time"

	"hanzo.ai/cloud/internal/session"
)

func bootChildOf(_ session.Cred, _ string, _ time.Time) (string, bool) {
	return "", false
}
