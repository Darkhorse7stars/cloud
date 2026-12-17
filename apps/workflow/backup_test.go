// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zap-proto.io/zip"
)

// Every way in refuses a caller who is not a SuperAdmin: the route, and the op with no
// route in front of it.
func TestBackupsAreASuperAdminsAlone(t *testing.T) {
	app := zip.New(zip.Config{})
	useBackups(app)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/admin/backup", ""},
		{http.MethodPut, "/v1/admin/backup/kv-backup", `{"on":false}`},
		{http.MethodPost, "/v1/admin/backup/kv-backup/run", ""},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-User-Id", "hanzo/member")
		r.Header.Set("X-Org-Id", "hanzo")
		resp, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s = %d; want it refused", c.method, c.path, resp.StatusCode)
		}
	}
	ctx, off := context.Background(), false
	if _, err := listBackups(ctx, nil); err == nil {
		t.Error("listBackups answered nobody")
	}
	if _, err := switchBackup(ctx, &backupSwitch{Name: "kv-backup", On: &off}); err == nil {
		t.Error("switchBackup answered nobody")
	}
	if _, err := runBackup(ctx, &backupRef{Name: "kv-backup"}); err == nil {
		t.Error("runBackup answered nobody")
	}
}
