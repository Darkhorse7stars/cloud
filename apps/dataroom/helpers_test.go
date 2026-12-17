package dataroom

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// mustJSON decodes raw into v or fails the test.
func mustJSON(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("not JSON: %v (%.200s)", err, raw)
	}
}

// getWith drives one GET with extra request headers and answers the status, the
// response headers and the body. org (when set) is the validated admin.
func getWith(t *testing.T, app *zip.App, path, org string, hdr map[string]string) (int, http.Header, []byte) {
	t.Helper()
	rq := httptest.NewRequest(http.MethodGet, path, nil)
	if org != "" {
		rq.Header.Set("X-Org-Id", org)
		rq.Header.Set("X-User-Id", "u_"+org)
		rq.Header.Set("X-User-IsOrgAdmin", "true")
	}
	for k, v := range hdr {
		rq.Header.Set(k, v)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

// room is a data room with documents in it, as the owner built it.
type room struct {
	id   string
	docs []string
	pdfs [][]byte
}

// newRoom opens a room in org and puts one PDF per title in it, through the real
// routes.
func newRoom(t *testing.T, app *zip.App, org string, titles ...string) room {
	t.Helper()
	code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", org, map[string]any{"name": "Room of " + org})
	if code != http.StatusOK {
		t.Fatalf("create room: %d %v", code, m)
	}
	r := room{id: str(m, "dataroom", "id")}
	for i, title := range titles {
		pdf := buildMinimalValidPDF(title)
		code, raw := req(t, app, http.MethodPost, fmt.Sprintf("/v1/dataroom/documents?name=%s.pdf&numPages=%d", title, i+1), org, "application/pdf", pdf)
		if code != http.StatusOK {
			t.Fatalf("upload %s: %d %s", title, code, raw)
		}
		var up map[string]any
		mustJSON(t, raw, &up)
		id := str(up, "document", "id")
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+r.id+"/documents", org, map[string]any{"documentId": id}); code != http.StatusOK {
			t.Fatalf("attach %s: %d %v", title, code, m)
		}
		r.docs, r.pdfs = append(r.docs, id), append(r.pdfs, pdf)
	}
	return r
}

// newLink mints a share link over a room and answers its id.
func newLink(t *testing.T, app *zip.App, org, roomID string, opts map[string]any) string {
	t.Helper()
	body := map[string]any{"dataroomId": roomID}
	for k, v := range opts {
		body[k] = v
	}
	code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, body)
	if code != http.StatusOK {
		t.Fatalf("create link: %d %v", code, m)
	}
	return str(m, "link", "id")
}

// enter opens a viewing session on a link and answers its id.
func enter(t *testing.T, app *zip.App, linkID string, body map[string]any) string {
	t.Helper()
	code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", body)
	if code != http.StatusOK {
		t.Fatalf("authenticate: %d %v", code, m)
	}
	return str(m, "viewId")
}

// expire closes a link's time in the store, as the clock would.
func expire(t *testing.T, org, linkID string) {
	t.Helper()
	err := mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE link SET expires_at = 1 WHERE id = $1`, linkID)
		return e
	})
	if err != nil {
		t.Fatalf("expire %s: %v", linkID, err)
	}
}

// setLists puts a deny list on a link and clears its email flag, the way a row
// written before the lists implied the gate would carry them.
func setLists(org, linkID, deny string) error {
	return mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE link SET deny_list = $1, email_protected = 0 WHERE id = $2`, deny, linkID)
		return e
	})
}
