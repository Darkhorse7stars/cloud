package coord

import "encoding/json"

// Relay joins one pod's in-memory fan-out to every other pod's, for a hub whose
// subscribers are connections held by the pod that accepted them (an SSE stream, a
// socket). send tells the other pods about v; deliver is called with each value
// another pod sends, on a goroutine of its own, in order. The pod that sent keeps
// delivering to its own subscribers itself, so a value is never delivered to the same
// pod twice. stop ends the listening.
//
// Delivery is the bus's: a value sent while the KV is out of reach is lost, so a hub
// carries what a reader can fetch again from its store of record. A value that does
// not marshal, or a message that does not unmarshal, is dropped.
//
// A nil Coord, or one that answers for this process alone, gives a send that does
// nothing: this pod is the deployment.
func Relay[T any](c *Coord, subject string, deliver func(T)) (send func(T), stop func()) {
	if c == nil || !c.Shared() {
		return func(T) {}, func() {}
	}
	stop = c.Subscribe(subject, func(_ string, payload []byte) {
		var v T
		if json.Unmarshal(payload, &v) == nil {
			deliver(v)
		}
	}, nil)
	send = func(v T) {
		if b, err := json.Marshal(v); err == nil {
			_ = c.Publish(subject, b)
		}
	}
	return send, stop
}
