package host

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkingSetExcludesInactiveFile(t *testing.T) {
	stat := "anon 1000\nfile 9000\ninactive_file 7000\nactive_file 2000\n"
	if got := inactiveFile(stat, "inactive_file"); got != 7000 {
		t.Fatalf("inactive_file = %d, want 7000", got)
	}
	if got := inactiveFile(stat, "total_inactive_file"); got != 0 {
		t.Fatalf("an absent counter must read 0, got %d", got)
	}
	path := filepath.Join(t.TempDir(), "memory.stat")
	if err := os.WriteFile(path, []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := workingSet(10000, path, "inactive_file"); got != 3000 {
		t.Fatalf("workingSet = %d, want 3000", got)
	}
	// Never below zero, and the whole usage when the stat cannot be read.
	if got := workingSet(5000, path, "inactive_file"); got != 0 {
		t.Fatalf("workingSet clamps at 0, got %d", got)
	}
	if got := workingSet(10000, filepath.Join(t.TempDir(), "absent"), "inactive_file"); got != 10000 {
		t.Fatalf("an unreadable stat must leave usage whole, got %d", got)
	}
}
