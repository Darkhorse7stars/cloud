package dataroom

// upload_test.go proves the upload flow end to end over the real routes: the bytes
// land on object storage under the tenant's own key, the relational row holds the
// key and nothing of the file, and a request that cannot become a document leaves
// nothing behind.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// brokenBlobs is object storage that refuses every write.
type brokenBlobs struct{ *memVFS }

func (brokenBlobs) Put(context.Context, string, []byte) error { return errors.New("s3 is down") }

// documentRows reads every document row of org as text, columns joined, so a test
// can look for bytes where bytes must not be.
func documentRows(t *testing.T, org string) []string {
	t.Helper()
	var out []string
	err := mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT * FROM document`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			var line []string
			for _, v := range vals {
				line = append(line, fmt.Sprint(v))
			}
			out = append(out, strings.Join(line, "|"))
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read document rows: %v", err)
	}
	return out
}

// TestUploadKeepsTheBytesOnObjectStorageUnderTheTenantsKey is the storage rule: the
// file is on the object store at dataroom/<tenant segment>/<128 random bits>, the
// document row holds that key, and nothing of the file is in the relational store.
func TestUploadKeepsTheBytesOnObjectStorageUnderTheTenantsKey(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, vfs := mountFlowApp(t)
		payload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("SECRETMARKER"), 4096)...)

		keys := map[string]string{}
		for _, org := range []string{"acme", "globex"} {
			code, raw := req(t, app, http.MethodPost, "/v1/dataroom/documents?name=deck.pdf&numPages=3", org, "application/pdf", payload)
			if code != http.StatusOK {
				t.Fatalf("%s upload: %d %s", org, code, raw)
			}
			var up map[string]any
			mustJSON(t, raw, &up)
			doc, _ := up["document"].(map[string]any)
			key, _ := doc["fileKey"].(string)

			prefix := "dataroom/" + goja.TenantSegment(org) + "/"
			rest, ok := strings.CutPrefix(key, prefix)
			if !ok {
				t.Fatalf("%s: fileKey %q is not under the tenant's own prefix %q", org, key, prefix)
			}
			if b, err := hex.DecodeString(rest); err != nil || len(b) != 16 {
				t.Fatalf("%s: the key's last segment %q is not 128 random bits of hex", org, rest)
			}
			if got, err := vfs.Get(context.Background(), key); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("%s: the bytes are not on object storage under %q: %v", org, key, err)
			}
			if doc["fileSize"] != float64(len(payload)) || doc["numPages"] != float64(3) || doc["contentType"] != "application/pdf" {
				t.Errorf("%s: the row's metadata is wrong: %v", org, doc)
			}
			keys[org] = key
		}
		if len(vfs.m) != 2 {
			t.Errorf("two uploads left %d objects, want 2", len(vfs.m))
		}
		if keys["acme"] == keys["globex"] || strings.Split(keys["acme"], "/")[1] == strings.Split(keys["globex"], "/")[1] {
			t.Errorf("two orgs share a key prefix: %q and %q", keys["acme"], keys["globex"])
		}

		// The relational row names the key and carries none of the file.
		rows := documentRows(t, "acme")
		if len(rows) != 1 || !strings.Contains(rows[0], keys["acme"]) {
			t.Fatalf("acme's document row does not hold its key: %v", rows)
		}
		if strings.Contains(rows[0], "SECRETMARKER") || len(rows[0]) > 1024 {
			t.Errorf("the document row carries file content (%d bytes): %.200s", len(rows[0]), rows[0])
		}

		// The other org's id does not reach acme's file.
		var acme map[string]any
		_, raw := req(t, app, http.MethodGet, "/v1/dataroom/documents", "acme", "", nil)
		mustJSON(t, raw, &acme)
		docID := acme["documents"].([]any)[0].(map[string]any)["id"].(string)
		for _, path := range []string{"/v1/dataroom/documents/" + docID, "/v1/dataroom/documents/" + docID + "/file"} {
			if code, _ := req(t, app, http.MethodGet, path, "globex", "", nil); code != http.StatusNotFound {
				t.Errorf("globex reached acme's %s: %d, want 404", path, code)
			}
		}
	})
}

// TestUploadRefusalsLeaveNothingBehind: a body that cannot be a document, a file
// over the cap, a name the store cannot hold and a storage outage are each refused
// with their own status, and none leaves a file on object storage or a row in the
// store — a document never exists without its file, and a refused file is never
// kept.
func TestUploadRefusalsLeaveNothingBehind(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		// A body limit above the route's own ceiling, so the route is what answers.
		app := zip.New(zip.Config{Logger: luxlog.New("test"), BodyLimit: maxUpload + 1<<20})
		vfs := newMemVFS()
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		if err := useWith(app, cloud.Deps{}, vfs); err != nil {
			t.Fatal(err)
		}
		const org = "acme"
		pdf := []byte("%PDF-1.7\nX\n%%EOF")

		nothingKept := func(what string) {
			t.Helper()
			if len(vfs.m) != 0 {
				t.Errorf("%s left %d object(s) on storage", what, len(vfs.m))
			}
			if rows := documentRows(t, org); len(rows) != 0 {
				t.Errorf("%s left %d document row(s): %v", what, len(rows), rows)
			}
		}

		// An empty body is not a file.
		code, raw := req(t, app, http.MethodPost, "/v1/dataroom/documents?name=a.pdf", org, "application/pdf", []byte{})
		if code != http.StatusBadRequest || !strings.Contains(string(raw), "empty body") {
			t.Errorf("an empty upload answered %d %s, want 400 saying the body is empty", code, raw)
		}
		nothingKept("an empty upload")

		// One byte over the cap is refused 413 before anything is stored. (A deployment's
		// edge refuses a body over its own limit before this route runs; this mount
		// admits one, so the route's own ceiling is what answers.)
		code, raw = req(t, app, http.MethodPost, "/v1/dataroom/documents?name=big.bin", org, "application/octet-stream", make([]byte, maxUpload+1))
		if code != http.StatusRequestEntityTooLarge || !strings.Contains(string(raw), "too large") {
			t.Errorf("an upload one byte over the cap answered %d %.120s, want 413 saying it is too large", code, raw)
		}
		nothingKept("an upload over the cap")

		// A name the store cannot hold is refused before the bytes go anywhere, in the
		// data room's own {"error": …} envelope.
		for _, name := range []string{"a%00b.pdf", "%ff%fe.pdf"} {
			code, raw = req(t, app, http.MethodPost, "/v1/dataroom/documents?name="+name, org, "application/pdf", pdf)
			var env map[string]any
			_ = json.Unmarshal(raw, &env)
			if code != http.StatusBadRequest || env["error"] == nil || strings.Contains(string(raw), "SECRET") {
				t.Errorf("name %q answered %d %s, want 400 with the data room's {\"error\"}", name, code, raw)
			}
		}
		nothingKept("an upload with an unstorable name")

		// A blank name is the default name, not an error.
		code, raw = req(t, app, http.MethodPost, "/v1/dataroom/documents?name=%20%20", org, "application/pdf", pdf)
		if code != http.StatusOK || !strings.Contains(string(raw), `"name":"document"`) {
			t.Errorf("a blank name answered %d %s, want 200 named document", code, raw)
		}
	})

	// Storage down: 502 and no row.
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := zip.New(zip.Config{Logger: luxlog.New("test")})
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		if err := useWith(app, cloud.Deps{}, brokenBlobs{newMemVFS()}); err != nil {
			t.Fatal(err)
		}
		code, raw := req(t, app, http.MethodPost, "/v1/dataroom/documents?name=a.pdf", "acme", "application/pdf", []byte("%PDF-1.7\nX\n%%EOF"))
		if code != http.StatusBadGateway {
			t.Errorf("an upload with storage down answered %d %s, want 502", code, raw)
		}
		if rows := documentRows(t, "acme"); len(rows) != 0 {
			t.Errorf("a failed storage write left a document row: %v", rows)
		}
	})
}

// TestUploadRemovesTheFileWhenTheRowIsRefused: the engine is the last judge of a
// document, and a file it turned away is deleted again rather than orphaned.
func TestUploadRemovesTheFileWhenTheRowIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		_, vfs := mountFlowApp(t)
		resp, err := store(context.Background(), luxlog.New("test"), mounted.State, "acme", "x", "application/pdf", "", []byte("%PDF-1.7\nX\n%%EOF"))
		if err != nil || resp.Status != http.StatusOK || len(vfs.m) != 1 {
			t.Fatalf("a good upload: %v %v objects=%d", err, resp, len(vfs.m))
		}
		// Make the next row fail: the table is gone, so documents.create errors.
		if err := mounted.State.host.Tx(context.Background(), "acme", func(tx *sql.Tx) error {
			_, e := tx.Exec(`DROP TABLE document`)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store(context.Background(), luxlog.New("test"), mounted.State, "acme", "y", "application/pdf", "", []byte("%PDF-1.7\nY\n%%EOF")); err == nil {
			t.Fatal("a row that could not be recorded was answered as a success")
		}
		if len(vfs.m) != 1 {
			t.Errorf("the file of a refused document was kept: %d objects, want 1", len(vfs.m))
		}
	})
}
