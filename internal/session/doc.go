// Package session is the one local connection between a plugin child and the host
// that spawned it, multiplexed into streams, one stream per service use.
//
// A child opens no connection but this one. SQL, KV, Datastore, egress, telemetry and
// tasks are services the host registers on it by name; the child opens a stream to a
// service, exchanges messages, and closes it. The host holds every external
// connection, so it can limit, meter and trace everything that crosses.
//
// Interface, child side:
//
//	c := session.Dial(path)                          // lazy: no socket is touched yet
//	st, err := c.Open(ctx, "sql", open)              // open is the service's first message
//	err = st.Send(ctx, msg)                          // blocks while the peer's window is full
//	msg, err := st.Recv(ctx)                         // io.EOF after the peer closed, ErrReset after a reset
//	st.Close()                                       // peer's Recv returns io.EOF after what was sent
//	st.Reset(reason)                                 // peer's Recv returns *ResetError at once
//	c.Close()                                        // ends every stream; the next Open redials
//
// Interface, host side:
//
//	srv := session.NewServer(session.Config{Identify: who, MaxStreams: 32})
//	srv.Handle("sql", func(ctx context.Context, p session.Peer, open []byte, st *session.Stream) { ... })
//	go srv.Serve(listener)
//
// The handler runs once per stream, in its own goroutine; ctx ends when the stream is
// reset or the child's connection ends, so work started for a child stops when the child
// dies. Peer names the child. It comes from the kernel's record of who is on the other
// end of the socket (Identify receives that process id), never from anything the child
// sends, and the wire has no field in which a child could claim an identity.
//
// A message is a byte slice a service encodes as one ZAP object. The transport
// splits it into frames of at most 32 KiB and reassembles it, up to MaxMessage. Each
// stream has a receive window; a sender that has spent it waits for credit, so a
// reader that stops reading stalls its own stream and nothing else, and the host
// buffers at most one window per stream.
//
// A service that needs a host-side resource per stream (a database connection)
// bounds it with its own per-peer accounting; Config.MaxStreams bounds the streams a
// peer may have open at all.
//
// Frames: u32 length of what follows, u32 stream id, u8 kind, u8 flags, payload.
// Kinds: open, data, credit, close, reset. Streams the child opens have odd ids.
package session
