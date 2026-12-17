package cloud

import "testing"

// A push is ours when the login is empty, carries GitHub's App suffix in any
// case, or is the forge account that writes on the estate's behalf. Anything else
// is a person, including a name that merely starts like ours and hanzo-sync,
// which no longer exists and whose name anyone may now hold.
func TestIsBotActor(t *testing.T) {
	for login, want := range map[string]bool{
		"":                 true,
		"  ":               true,
		"hanzo-actions":    true,
		"Hanzo-Actions":    true,
		"hanzo-sync":       false,
		"Hanzo-Sync":       false,
		"renovate[BOT]":    true,
		"hanzo-cloud[bot]": true,
		"zeekay":           false,
		"hanzo-syncer":     false,
		"sync":             false,
	} {
		if got := IsBotActor(login); got != want {
			t.Errorf("IsBotActor(%q) = %v, want %v", login, got, want)
		}
	}
}
