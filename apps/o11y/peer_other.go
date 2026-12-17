//go:build !linux && !darwin

package o11y

import (
	"errors"
	"net"
)

// peerCred has no kernel answer here, so no peer is vouched for.
func peerCred(*net.UnixConn) (int, int, error) {
	return 0, 0, errors.New("no peer credentials on this platform")
}
