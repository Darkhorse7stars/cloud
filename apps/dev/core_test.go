package dev

import "testing"

// Every caller of the core gets the one core, however many ask at once and
// whether or not the boot's own prefetch has finished.
func TestOpenCoreIsOneCore(t *testing.T) {
	core := openCore()
	first, err := core()
	if err != nil || first == nil {
		t.Fatalf("core: %v, %v", first, err)
	}
	t.Cleanup(func() { _ = first.Close(t.Context()) })
	done := make(chan *[2]any, 8)
	for range cap(done) {
		go func() {
			c, err := core()
			done <- &[2]any{c, err}
		}()
	}
	for range cap(done) {
		got := <-done
		if got[1] != nil || got[0] != any(first) {
			t.Fatalf("a caller got %v, %v; want the first core", got[0], got[1])
		}
	}
}
