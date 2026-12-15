package world

import (
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// A refresh on pod B reaches the stream a client holds on pod A, and only the
// stream of its own org.
func TestStreamUpdateCrossesPods(t *testing.T) {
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

	b.publish(streamUpdate{Org: "acme", Project: "p1", Items: []NewsItem{{Title: "x"}}})

	select {
	case u := <-mine:
		if u.Org != "acme" || u.Project != "p1" || len(u.Items) != 1 || u.Items[0].Title != "x" {
			t.Fatalf("pod a got %+v", u)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a subscriber on pod a never saw an update published on pod b")
	}
	select {
	case u := <-here:
		if u.Org != "acme" {
			t.Fatalf("pod b got %+v", u)
		}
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
