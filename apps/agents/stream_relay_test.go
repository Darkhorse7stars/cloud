package agents

import (
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// A session write on pod B reaches the stream a client holds on pod A, carrying the
// org, flow, owner and channel the stream filters on.
func TestSessionStreamCrossesPods(t *testing.T) {
	pod := coordtest.Memory(t)
	a, b := newBus(), newBus()
	a.link(pod("a"))
	b.link(pod("b"))
	defer a.close()
	defer b.close()

	mine, cancelMine := a.subscribe("acme")
	defer cancelMine()
	other, cancelOther := a.subscribe("globex")
	defer cancelOther()
	here, cancelHere := b.subscribe("acme")
	defer cancelHere()

	b.publish(streamUpdate{Org: "acme", RootID: "r1", Actor: "u1", Channel: "c1", Type: "session", Session: &sessionView{}})

	select {
	case u := <-mine:
		if u.Org != "acme" || u.RootID != "r1" || u.Actor != "u1" || u.Channel != "c1" || u.Type != "session" || u.Session == nil {
			t.Fatalf("pod a got %+v", u)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a subscriber on pod a never saw an update published on pod b")
	}
	select {
	case <-here:
	case <-time.After(time.Second):
		t.Fatal("the publishing pod's own subscriber saw nothing")
	}
	select {
	case u := <-here:
		t.Fatalf("the publishing pod delivered twice: %+v", u)
	case u := <-other:
		t.Fatalf("another org's subscriber saw %+v", u)
	case <-time.After(150 * time.Millisecond):
	}
}
