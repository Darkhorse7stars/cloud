//go:build !linux && !darwin

package session

import (
	"errors"
	"net"
)

func peerPID(*net.UnixConn) (int, error) {
	return 0, errors.New("session: peer identity needs linux or darwin")
}
