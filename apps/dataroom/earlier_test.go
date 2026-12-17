package dataroom

// earlier_test.go proves a store the earlier engine wrote reads end to end through
// today's routes: the rows keep their own id shapes, the files keep their own keys,
// and nothing is migrated away from them.

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
	"hanzo.ai/cek"
	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
)

// beforeTheTrail is the schema as the earlier engine left it: today's DDL without
// the audit table, which is added to a store the first time it is opened.
func beforeTheTrail() string {
	before, rest, _ := strings.Cut(schema, "-- The audit trail")
	_, after, _ := strings.Cut(rest, "-- === trust center")
	return strings.NewReplacer("BIGINT", "INTEGER").Replace(before + "-- === trust center" + after)
}

// TestAStoreTheEarlierEngineWroteReadsThroughEveryRoute builds a tenant file with
// the earlier id shapes (room_<hex>, public dr_<hex12>, link_<33 hex>, doc_<hex>),
// files at dataroom/<tenant segment>/<key>, a bcrypt-gated link, an archived link
// and recorded views, and reads it through the admin and the viewer routes.
func TestAStoreTheEarlierEngineWroteReadsThroughEveryRoute(t *testing.T) {
	t.Setenv(locus.Env, "")
	dir := t.TempDir()
	const org = "acme"
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		t.Fatal(err)
	}

	const (
		roomID  = "room_4f1c0a9d2b7e8315a6c94d02e7b15f38"
		publicP = "dr_9a31c7e05b2d"
		docID   = "doc_c07b3e91a4d85f2610e93b7a58d4c126"
		linkID  = "link_k3x9a1b7c5d2e8f0g4h6j2m9n1p3q5r7s"
		goneID  = "link_z8y6x4w2v0u9t7s5r3q1p9o7n5m3k1j9h"
	)
	fileKey := "dataroom/" + goja.TenantSegment(org) + "/0b9e6d3f1a7c4825b0d9e63f1a7c4825"
	pdf := buildMinimalValidPDF("Earlier engine deck")
	hash, err := bcrypt.GenerateFromPassword([]byte("earlier-secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	tenant, err := cek.Open(ns, "dataroom", dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{beforeTheTrail(), nil},
		{`INSERT INTO document (id, name, file_key, content_type, num_pages, file_size, created_at, updated_at) VALUES (?, 'Deck.pdf', ?, 'application/pdf', 7, ?, 1700000000000, 1700000000000)`, []any{docID, fileKey, len(pdf)}},
		{`INSERT INTO dataroom (id, p_id, name, description, created_at, updated_at) VALUES (?, ?, 'Series A', 'diligence', 1700000000000, 1700000000000)`, []any{roomID, publicP}},
		{`INSERT INTO dataroom_document (id, dataroom_id, document_id, order_index, created_at) VALUES ('dd_1', ?, ?, 0, 1700000000000)`, []any{roomID, docID}},
		{`INSERT INTO link (id, link_type, dataroom_id, name, password_hash, email_protected, allow_list, deny_list, allow_download, created_at, updated_at) VALUES (?, 'DATAROOM_LINK', ?, 'Investors', ?, 1, '["@acme.com"]', '[]', 1, 1700000000000, 1700000000000)`, []any{linkID, roomID, string(hash)}},
		{`INSERT INTO link (id, link_type, dataroom_id, name, email_protected, is_archived, created_at, updated_at) VALUES (?, 'DATAROOM_LINK', ?, 'Old', 0, 1, 1700000000000, 1700000000000)`, []any{goneID, roomID}},
		{`INSERT INTO viewer (id, email, created_at, updated_at) VALUES ('vwr_1', 'lp@acme.com', 1700000000000, 1700000000000)`, nil},
		{`INSERT INTO view (id, link_id, dataroom_id, viewer_id, viewer_email, viewed_at) VALUES ('vw_1', ?, ?, 'vwr_1', 'lp@acme.com', 1700000000000)`, []any{linkID, roomID}},
		{`INSERT INTO page_view (id, view_id, link_id, document_id, dataroom_id, page_number, duration, viewed_at) VALUES ('pv_1', 'vw_1', ?, ?, ?, 1, 4000, 1700000000000), ('pv_2', 'vw_1', ?, ?, ?, 2, 2000, 1700000000000)`, []any{linkID, docID, roomID, linkID, docID, roomID}},
	} {
		if _, err := tenant.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatalf("build the earlier tenant file: %v\n%s", err, stmt.sql)
		}
	}
	if err := tenant.Close(); err != nil {
		t.Fatal(err)
	}

	index, err := cek.Open(namespace.System(), "link_index", dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE link_index (link_id TEXT PRIMARY KEY, org TEXT NOT NULL)`,
		`CREATE TABLE trust_index (slug TEXT PRIMARY KEY, org TEXT NOT NULL UNIQUE)`,
		`INSERT INTO link_index (link_id, org) VALUES ('` + linkID + `', 'acme'), ('` + goneID + `', 'acme')`,
	} {
		if _, err := index.Exec(stmt); err != nil {
			t.Fatalf("build the earlier index: %v\n%s", err, stmt)
		}
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	app, vfs := mountFlowAppAt(t, dir)
	if err := vfs.Put(context.Background(), fileKey, pdf); err != nil {
		t.Fatal(err)
	}

	// The owner reads the room, the document, its bytes, the live links and the
	// analytics, with the earlier ids as they were.
	code, m := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID, org, nil)
	docs, _ := m["dataroom"].(map[string]any)["documents"].([]any)
	if code != http.StatusOK || str(m, "dataroom", "pId") != publicP || len(docs) != 1 || str(docs[0].(map[string]any), "fileKey") != fileKey {
		t.Fatalf("the earlier room does not read: %d %v", code, m)
	}
	if code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/documents/"+docID, org, nil); code != http.StatusOK || str(m, "document", "name") != "Deck.pdf" {
		t.Fatalf("the earlier document does not read: %d %v", code, m)
	}
	if code, got := req(t, app, http.MethodGet, "/v1/dataroom/documents/"+docID+"/file", org, "", nil); code != http.StatusOK || !bytes.Equal(got, pdf) {
		t.Fatalf("the earlier file does not read: %d (%d bytes, want %d)", code, len(got), len(pdf))
	}
	code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/links", org, nil)
	if links, _ := m["links"].([]any); code != http.StatusOK || len(links) != 1 || str(links[0].(map[string]any), "id") != linkID {
		t.Fatalf("the live links are not the one that was never archived: %d %v", code, m)
	}
	code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/analytics/link/"+linkID, org, nil)
	if code != http.StatusOK || m["totalViews"] != float64(1) || m["totalPageViews"] != float64(2) {
		t.Fatalf("the earlier views do not count: %d %v", code, m)
	}

	// A visitor holding an earlier link id opens it through its gates.
	code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", nil)
	if code != http.StatusOK || m["link"].(map[string]any)["hasPassword"] != true || m["link"].(map[string]any)["emailProtected"] != true {
		t.Fatalf("the earlier link's face is wrong: %d %v", code, m)
	}
	if code, _ = jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "",
		map[string]any{"email": "lp@acme.com", "password": "not-it"}); code != http.StatusUnauthorized {
		t.Fatalf("a wrong password on an earlier link answered %d, want 401", code)
	}
	code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "",
		map[string]any{"email": "lp@acme.com", "password": "earlier-secret"})
	viewID, _ := m["viewId"].(string)
	if code != http.StatusOK || viewID == "" {
		t.Fatalf("the earlier link does not open: %d %v", code, m)
	}
	if code, got := req(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID+"/document/"+docID+"/file?viewId="+viewID+"&download=1", "", "", nil); code != http.StatusOK || !bytes.Equal(got, pdf) {
		t.Fatalf("the visitor cannot read the earlier file: %d", code)
	}
	if code, _ = jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "",
		map[string]any{"viewId": viewID, "pageNumber": 3, "documentId": docID}); code != http.StatusOK {
		t.Fatalf("a page view on an earlier link answered %d, want 200", code)
	}
	// The archived one stays closed.
	if code, _ = jsonReq(t, app, http.MethodGet, "/v1/dataroom/view/"+goneID, "", nil); code != http.StatusNotFound {
		t.Fatalf("an earlier archived link answered %d, want 404", code)
	}

	// The store was upgraded in place: the trail exists and holds what just happened.
	code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit", org, nil)
	events, _ := m["events"].([]any)
	if code != http.StatusOK || len(events) < 4 {
		t.Fatalf("the upgraded store has no trail: %d %v", code, m)
	}

	// And it takes today's writes alongside the earlier rows.
	if code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, map[string]any{"dataroomId": roomID, "name": "New"}); code != http.StatusOK {
		t.Fatalf("a new link on an earlier room: %d %v", code, m)
	}
	code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/links", org, nil)
	if links, _ := m["links"].([]any); code != http.StatusOK || len(links) != 2 {
		t.Fatalf("the earlier link and the new one are not both live: %d %v", code, m)
	}
}
