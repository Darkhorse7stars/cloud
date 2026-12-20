package coding

import (
	"context"
	"strings"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
)

func TestStoragePressureCodingGating(t *testing.T) {
	pol := cloud.DefaultStoragePolicy()
	const total uint64 = 4 << 40 // 4 TiB
	now := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name     string
		usedPct  uint64
		wantErr  string
		routed   bool
		checkHit bool
	}{
		{
			name:    "85pct monitor allows disposable run past storage gate",
			usedPct: 85,
			wantErr: "git is not available", // proves storage gate allowed execution through
		},
		{
			name:    "90pct elevate defers disposable run",
			usedPct: 90,
			wantErr: "storage elevated: deferring disposable coding run",
		},
		{
			name:    "95pct warning refuses disposable workspace",
			usedPct: 95,
			wantErr: "storage warning: refusing new disposable workspace",
		},
		{
			name:    "97pct critical refuses disposable workspace",
			usedPct: 97,
			wantErr: "storage warning: refusing new disposable workspace",
		},
		{
			name:    "routed run skips local storage gate even at 97pct",
			usedPct: 97,
			routed:  true,
			wantErr: "routing is not available",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			free := total * (100 - tc.usedPct) / 100
			a := pol.Evaluate(free, total, cloud.TierNormal, nil, now)
			d := Dispatcher{
				StorageCheck: func() cloud.PressureAssessment { return a },
			}
			req := Req{
				Org:    "acme",
				Repo:   "app",
				Prompt: "fix tests",
			}
			if tc.routed {
				req.TargetID = "tgt-remote"
			}
			res := d.Run(context.Background(), req)
			if !strings.Contains(res.Error, tc.wantErr) {
				t.Fatalf("Run() error = %q, want substring %q", res.Error, tc.wantErr)
			}
		})
	}
}

func TestStoragePressureClosesAlreadyOpenedSession(t *testing.T) {
	pol := cloud.DefaultStoragePolicy()
	const total uint64 = 4 << 40
	a := pol.Evaluate(total*8/100, total, cloud.TierNormal, nil, time.Unix(1_700_000_000, 0))
	sess := &fakeSessions{}
	d := Dispatcher{
		Sessions:     sess,
		StorageCheck: func() cloud.PressureAssessment { return a },
	}
	res := d.Run(context.Background(), Req{
		Org:       "acme",
		UserID:    "u1",
		SessionID: "sess_preopened",
		Repo:      "app",
		Prompt:    "fix tests",
	})
	if !strings.Contains(res.Error, "storage elevated: deferring disposable coding run") {
		t.Fatalf("Run() error = %q, want storage elevated error", res.Error)
	}
	if len(sess.closes) != 1 || sess.closes[0].session != "sess_preopened" || sess.closes[0].status != statusError {
		t.Fatalf("closes = %+v, want sess_preopened closed with status %q", sess.closes, statusError)
	}
	if len(sess.events) == 0 || sess.events[0].kind != kindStatus || !strings.Contains(sess.events[0].payload, "storage elevated") {
		t.Fatalf("events = %+v, want mirrored error status", sess.events)
	}
}
