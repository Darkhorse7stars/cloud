//go:build !linux

package confine

import "context"

// SocketName is the launcher's hand-over socket; only Linux has one.
const SocketName = "confine.sock"

// Listen does nothing off Linux: refusals there are the system's, not the host's.
func Listen(context.Context, string, Identify, Recorder) error { return nil }
