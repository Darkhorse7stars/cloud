package relay

import "context"

// Stream is one stream of the session a child holds with the host, as the
// session package's Stream has it: whole messages, in order, each way.
type Stream interface {
	Context() context.Context
	Send(ctx context.Context, msg []byte) error
	Recv(ctx context.Context) ([]byte, error)
	Close() error
}

// Opener opens a stream to one of the host's services; the open message is the
// service's first.
type Opener interface {
	Open(ctx context.Context, service string, open []byte) (Stream, error)
}

// Peer is the child on the other end, as the kernel and the host's own table of
// what it spawned say.
type Peer struct {
	App string
	PID int
}
