package postgres

import (
	"testing"
	"time"
)

func TestRoleAndLockPoolIdlePolicyPreventsChurn(t *testing.T) {
	// Role pool idle time must exceed periodic 60s sweep intervals so active
	// brokered role connections (sandbox, kms, gateway) stay warm instead of
	// tearing down and re-dialing :5435 every minute.
	if poolIdleFor < 2*time.Minute {
		t.Fatalf("poolIdleFor = %v; must be >= 2m to span 60s sweep ticks without ZT circuit churn", poolIdleFor)
	}

	// Host mode: bootstrap pools (administrator, Locks) keep 1 warm idle conn
	// instead of MaxIdleConns(0) dial-and-close per query.
	t.Setenv("ZIP_ADDR", "")
	t.Setenv(MaxIdleEnv, "")
	if got := bootstrapMaxIdle(); got < 1 {
		t.Fatalf("host bootstrapMaxIdle() = %d; want >= 1 to keep administrator/Locks pools warm", got)
	}
	if got := sharedIdleTime(); got < time.Minute {
		t.Fatalf("host sharedIdleTime() = %v; want >= 1m", got)
	}

	// Plugin subprocess mode: bootstrap pools stay at 0 idle so spawned plugins
	// never pin idle PG backends.
	t.Setenv("ZIP_ADDR", "/var/lib/cloud/run/plugin.sock")
	if got := bootstrapMaxIdle(); got != 0 {
		t.Fatalf("plugin bootstrapMaxIdle() = %d; want 0", got)
	}
	if got := sharedIdleTime(); got != pluginSharedIdleFor {
		t.Fatalf("plugin sharedIdleTime() = %v; want %v", got, pluginSharedIdleFor)
	}
}
