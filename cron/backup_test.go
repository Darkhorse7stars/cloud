// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
)

func TestBackupSwitchHoldsAndOnlyTouchesBackups(t *testing.T) {
	ctx := context.Background()
	k := &fakeKube{entries: map[string]entry{
		"kv-backup":     {Name: "kv-backup", Schedule: "3 3 1 1 *", Kind: kindJob, JobYAML: []byte("x"), Backup: "KV"},
		"billing-renew": {Name: "billing-renew", Schedule: "0 3 1 1 *", Kind: kindJob, JobYAML: []byte("x")},
	}}
	_, view := newTestEngine(t, k)
	rec := func() {
		t.Helper()
		if err := reconcile(ctx, view, k, luxlog.NewNoOpLogger()); err != nil {
			t.Fatal(err)
		}
	}
	one := func() Backup {
		t.Helper()
		l, err := Backups(ctx)
		if err != nil || len(l) != 1 || l[0].Name != "kv-backup" {
			t.Fatalf("Backups = %+v, %v; want kv-backup alone", l, err)
		}
		return l[0]
	}
	rec()
	if b := one(); !b.On || b.Next == "" || b.Stored != nil {
		t.Fatalf("fresh backup = %+v; want on, with a next run and no report", b)
	}
	if err := SetBackup(ctx, "kv-backup", false, "admin/z"); err != nil {
		t.Fatal(err)
	}
	rec()
	if b := one(); b.On || b.Next != "" {
		t.Fatalf("after off = %+v", b)
	}
	// An edit of the schedule is not a decision to turn it back on.
	e := k.entries["kv-backup"]
	e.Schedule = "4 3 1 1 *"
	k.entries["kv-backup"] = e
	rec()
	if b := one(); b.On || b.Schedule != "4 3 1 1 *" {
		t.Fatalf("after a schedule edit = %+v; want it still off", b)
	}
	for _, n := range []string{"billing-renew", "reconcile", "nope"} {
		if err := SetBackup(ctx, n, false, "admin/z"); !errors.Is(err, ErrNoBackup) {
			t.Fatalf("SetBackup(%s) = %v; want ErrNoBackup", n, err)
		}
		if err := RunBackup(ctx, n, "admin/z"); !errors.Is(err, ErrNoBackup) {
			t.Fatalf("RunBackup(%s) = %v; want ErrNoBackup", n, err)
		}
	}
	// Run now works while it is off, and its outcome is on the row.
	if err := RunBackup(ctx, "kv-backup", "admin/z"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); one().Result != "ok"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("run now never finished: %+v", one())
		}
	}
	if err := SetBackup(ctx, "kv-backup", true, "admin/z"); err != nil {
		t.Fatal(err)
	}
	if !one().On {
		t.Fatal("still off after on")
	}
}

func TestBackupReport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status/kv-backup.json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"name":"kv-backup","at":"2026-12-16T23:22:22Z","bytes":1375337,"note":"read back","free":5,"total":8}`))
	}))
	defer srv.Close()
	if s := stored(context.Background(), "kv-backup"); s != nil {
		t.Fatalf("no URL configured, got %+v", s)
	}
	t.Setenv("BACKUP_STATUS_URL", srv.URL+"/status/")
	if s := stored(context.Background(), "kv-backup"); s == nil || s.Bytes != 1375337 || s.Total != 8 {
		t.Fatalf("report = %+v", s)
	}
	if s := stored(context.Background(), "sql-backup"); s != nil {
		t.Fatalf("missing report = %+v; want nil, not a zero", s)
	}
}
