package coord_test

import (
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

type note struct {
	Org  string `json:"org"`
	Body string `json:"body"`
}

func TestRelayCarriesAValueToTheOtherPodsOnly(t *testing.T) {
	pod := coordtest.Memory(t)
	a, b := pod("a"), pod("b")
	atA, atB := make(chan note, 4), make(chan note, 4)
	sendA, stopA := coord.Relay(a, "t.relay", func(n note) { atA <- n })
	_, stopB := coord.Relay(b, "t.relay", func(n note) { atB <- n })
	defer stopA()
	defer stopB()

	sendA(note{Org: "acme", Body: "hello"})

	select {
	case n := <-atB:
		if n.Org != "acme" || n.Body != "hello" {
			t.Fatalf("pod b heard %+v", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pod b never heard what pod a sent")
	}
	select {
	case n := <-atA:
		t.Fatalf("the sending pod heard its own value %+v: it would deliver twice", n)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRelayAloneSendsNothingAndDoesNotPanic(t *testing.T) {
	send, stop := coord.Relay(nil, "t.alone", func(note) { t.Fatal("delivered with no other pod") })
	send(note{Org: "acme"})
	stop()
	send, stop = coord.Relay(coord.Alone(), "t.alone", func(note) { t.Fatal("delivered with no other pod") })
	send(note{Org: "acme"})
	stop()
}
