package dataroom

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// buildMinimalValidPDF returns syntactically valid PDF 1.4 bytes containing title
// in a page content stream with proper object offsets, xref table, trailer, and %%EOF.
func buildMinimalValidPDF(title string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, 0, 5)
	addObj := func(body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}

	stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", title)
	addObj("<< /Type /Catalog /Pages 2 0 R >>")
	addObj("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>")
	addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefPos)
	return buf.Bytes()
}

// TestDataroomEndToEndFlow exercises the full production HTTP lifecycle over real
// per-tenant SQLite, in-memory S3 object.Blobs, and an httptest Google Drive v3 API:
// room creation, real PDF uploads across nested folders, ordered attachment, folder
// tree projection, Shared Drive linking + idempotent bidirectional sync, email-gated
// watermarked view-only share link enforcement, and cross-org tenant isolation.
func TestDataroomEndToEndFlow(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fakeDrive := newFakeGoogleDriveAPI()
		app, vfs := mountDriveApp(t, fakeDrive)

		const (
			orgA = "genesis-bank"
			orgB = "rival-bank"
		)

		// 1. Create the Genesis Bank Unified data room.
		code, roomResp := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", orgA, map[string]any{
			"name":        "Genesis Bank Unified",
			"description": "Executive, ESG, and financial diligence room",
		})
		if code != http.StatusOK {
			t.Fatalf("create dataroom want 200, got %d (%v)", code, roomResp)
		}
		roomID := str(roomResp, "dataroom", "id")
		if roomID == "" {
			t.Fatalf("missing dataroom.id in %v", roomResp)
		}
		if got := str(roomResp, "dataroom", "name"); got != "Genesis Bank Unified" {
			t.Fatalf("dataroom.name = %q, want %q", got, "Genesis Bank Unified")
		}

		// 2. Upload 3 real minimal valid PDFs and verify bytes land in object.Blobs.
		type seedDoc struct {
			name       string
			folderPath string
			numPages   int
			orderIndex int
			pdf        []byte
			id         string
			fileKey    string
		}
		seeds := []seedDoc{
			{
				name:       "Deck.pdf",
				folderPath: "00_Executive_Deck/Deck.pdf",
				numPages:   12,
				orderIndex: 1,
				pdf:        buildMinimalValidPDF("Genesis Bank Executive Deck"),
			},
			{
				name:       "Memo.pdf",
				folderPath: "01_ESG_Impact/Memo.pdf",
				numPages:   6,
				orderIndex: 2,
				pdf:        buildMinimalValidPDF("Genesis Bank ESG Impact Memo"),
			},
			{
				name:       "PL.pdf",
				folderPath: "02_Financials/PL.pdf",
				numPages:   4,
				orderIndex: 3,
				pdf:        buildMinimalValidPDF("Genesis Bank P&L Financials"),
			},
		}

		for i := range seeds {
			u := fmt.Sprintf("/v1/dataroom/documents?name=%s&numPages=%d", url.QueryEscape(seeds[i].name), seeds[i].numPages)
			code, raw := req(t, app, http.MethodPost, u, orgA, "application/pdf", seeds[i].pdf)
			if code != http.StatusOK {
				t.Fatalf("upload %s want 200, got %d (%s)", seeds[i].name, code, raw)
			}
			var up map[string]any
			if err := json.Unmarshal(raw, &up); err != nil {
				t.Fatalf("unmarshal upload %s: %v", seeds[i].name, err)
			}
			seeds[i].id = str(up, "document", "id")
			seeds[i].fileKey = str(up, "document", "fileKey")
			if seeds[i].id == "" || seeds[i].fileKey == "" {
				t.Fatalf("upload %s missing id/fileKey: %s", seeds[i].name, raw)
			}
			stored, err := vfs.Get(t.Context(), seeds[i].fileKey)
			if err != nil {
				t.Fatalf("vfs.Get(%q): %v", seeds[i].fileKey, err)
			}
			if !bytes.Equal(stored, seeds[i].pdf) {
				t.Fatalf("stored PDF bytes for %s differ from upload", seeds[i].name)
			}
		}

		// 3. Attach all 3 PDFs with nested folderPath and explicit orderIndex.
		for _, s := range seeds {
			code, att := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/documents", orgA, map[string]any{
				"documentId": s.id,
				"folderPath": s.folderPath,
				"orderIndex": s.orderIndex,
			})
			if code != http.StatusOK {
				t.Fatalf("attach %s want 200, got %d (%v)", s.name, code, att)
			}
			if got := str(att, "folderPath"); got != s.folderPath {
				t.Fatalf("attach %s folderPath = %q, want %q", s.name, got, s.folderPath)
			}
		}

		// 4. GET /v1/dataroom/datarooms/:id — assert 3 docs, exact nested folders, and orderIndex.
		code, roomDetail := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID, orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("get dataroom want 200, got %d (%v)", code, roomDetail)
		}
		drObj, _ := roomDetail["dataroom"].(map[string]any)
		docs, _ := drObj["documents"].([]any)
		if len(docs) != 3 {
			t.Fatalf("want 3 documents, got %d (%v)", len(docs), docs)
		}
		for i, s := range seeds {
			d := docs[i].(map[string]any)
			if d["id"] != s.id {
				t.Errorf("doc[%d].id = %v, want %s", i, d["id"], s.id)
			}
			if d["folderPath"] != s.folderPath {
				t.Errorf("doc[%d].folderPath = %v, want %s", i, d["folderPath"], s.folderPath)
			}
			if idx, _ := d["orderIndex"].(float64); int(idx) != s.orderIndex {
				t.Errorf("doc[%d].orderIndex = %v, want %d", i, d["orderIndex"], s.orderIndex)
			}
		}
		folders, _ := drObj["folders"].([]any)
		wantFolders := []struct {
			name  string
			path  string
			docID string
		}{
			{"00_Executive_Deck", "00_Executive_Deck", seeds[0].id},
			{"01_ESG_Impact", "01_ESG_Impact", seeds[1].id},
			{"02_Financials", "02_Financials", seeds[2].id},
		}
		if len(folders) != len(wantFolders) {
			t.Fatalf("want %d folders, got %d (%v)", len(wantFolders), len(folders), folders)
		}
		for i, wf := range wantFolders {
			fn := folders[i].(map[string]any)
			if fn["name"] != wf.name || fn["path"] != wf.path {
				t.Errorf("folder[%d] = (%v, %v), want (%s, %s)", i, fn["name"], fn["path"], wf.name, wf.path)
			}
			docIDs, _ := fn["documentIds"].([]any)
			if len(docIDs) != 1 || docIDs[0] != wf.docID {
				t.Errorf("folder[%d].documentIds = %v, want [%s]", i, docIDs, wf.docID)
			}
		}

		// 5. Link Shared Drive + bidirectional sync (pull remote & push local) + idempotent re-sync + GET /drive.
		code, linked := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/link", orgA, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("drive/link want 200, got %d (%v)", code, linked)
		}
		if linked["isSharedDrive"] != true {
			t.Fatalf("expected isSharedDrive=true, got %v", linked)
		}
		driveID, _ := linked["driveId"].(string)
		if driveID == "" {
			t.Fatalf("expected non-empty driveId, got %v", linked)
		}
		if mf, _ := linked["mirroredFiles"].(float64); mf != 3 {
			t.Fatalf("expected mirroredFiles=3 on initial link, got %v", linked["mirroredFiles"])
		}

		// Seed a new remote folder+file in the linked Shared Drive AND upload a new local-only file
		// so the bidirectional sync simultaneously pulls remote and pushes local files.
		remoteCharterPDF := buildMinimalValidPDF("Genesis Bank Governance Charter")
		fakeDrive.addFolder("f_gov", "03_Governance", driveID, driveID)
		fakeDrive.addFile("g_charter_1", "Charter.pdf", "application/pdf", "f_gov", driveID, "2026-12-14T10:00:00Z", remoteCharterPDF)

		localNDAPDF := buildMinimalValidPDF("Genesis Bank Mutual NDA")
		code, rawNDA := req(t, app, http.MethodPost, "/v1/dataroom/documents?name=NDA.pdf&numPages=2", orgA, "application/pdf", localNDAPDF)
		if code != http.StatusOK {
			t.Fatalf("upload NDA.pdf want 200, got %d (%s)", code, rawNDA)
		}
		var upNDA map[string]any
		_ = json.Unmarshal(rawNDA, &upNDA)
		ndaDocID := str(upNDA, "document", "id")
		if code, att := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/documents", orgA, map[string]any{
			"documentId": ndaDocID,
			"folderPath": "04_Legal/NDA.pdf",
			"orderIndex": 4,
		}); code != http.StatusOK {
			t.Fatalf("attach NDA.pdf want 200, got %d (%v)", code, att)
		}

		// First bidirectional sync: pulls 1 remote file (Charter.pdf) and pushes 1 local file (NDA.pdf).
		code, sync1 := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/sync", orgA, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("drive/sync #1 want 200, got %d (%v)", code, sync1)
		}
		if sync1["pulled"] != float64(1) || sync1["pushed"] != float64(1) || sync1["updated"] != float64(0) || sync1["skipped"] != float64(3) {
			t.Fatalf("drive/sync #1 unexpected counters: %v", sync1)
		}

		// Second bidirectional sync must be completely idempotent (0 pulled, 0 pushed, 0 updated, 5 skipped, 0 duplicates).
		code, sync2 := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/sync", orgA, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("drive/sync #2 want 200, got %d (%v)", code, sync2)
		}
		if sync2["pulled"] != float64(0) || sync2["pushed"] != float64(0) || sync2["updated"] != float64(0) || sync2["skipped"] != float64(5) {
			t.Fatalf("drive/sync #2 not idempotent: %v", sync2)
		}

		// Verify GET /v1/dataroom/datarooms/:id/drive reports linked Shared Drive with 5/5 synced docs.
		code, driveStatus := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID+"/drive", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("get drive status want 200, got %d (%v)", code, driveStatus)
		}
		if driveStatus["linked"] != true || driveStatus["isSharedDrive"] != true || driveStatus["driveId"] != driveID {
			t.Fatalf("unexpected drive status: %v", driveStatus)
		}
		if driveStatus["syncedDocs"] != float64(5) || driveStatus["totalDocs"] != float64(5) {
			t.Fatalf("want syncedDocs=5 totalDocs=5, got %v", driveStatus)
		}

		// Confirm room has exactly 5 documents (zero duplicates after re-sync).
		code, roomAfterSync := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID, orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("get dataroom after sync: %d %v", code, roomAfterSync)
		}
		if syncedDocs, _ := roomAfterSync["dataroom"].(map[string]any)["documents"].([]any); len(syncedDocs) != 5 {
			t.Fatalf("want 5 documents after idempotent sync, got %d", len(syncedDocs))
		}

		// 6. Mint email-gated, watermarked, view-only share link.
		code, linkResp := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", orgA, map[string]any{
			"dataroomId":      roomID,
			"name":            "Genesis Bank Executive Link",
			"emailProtected":  true,
			"allowDownload":   false,
			"enableWatermark": true,
			"allowList":       []string{"ralph@genesisbanktrust.com"},
		})
		if code != http.StatusOK {
			t.Fatalf("create link want 200, got %d (%v)", code, linkResp)
		}
		linkObj := linkResp["link"].(map[string]any)
		linkID := str(linkResp, "link", "id")
		if linkID == "" {
			t.Fatalf("missing link.id: %v", linkResp)
		}
		if linkObj["emailProtected"] != true || linkObj["allowDownload"] != false || linkObj["enableWatermark"] != true {
			t.Fatalf("link flags wrong: %v", linkObj)
		}

		// 7. GET /v1/dataroom/view/:linkId — public metadata shows email gate, watermark, no download.
		code, viewMeta := jsonReq(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /view/%s want 200, got %d (%v)", linkID, code, viewMeta)
		}
		vLink := viewMeta["link"].(map[string]any)
		if vLink["emailProtected"] != true || vLink["enableWatermark"] != true || vLink["allowDownload"] != false {
			t.Fatalf("public view metadata flags wrong: %v", vLink)
		}
		// Gated links must not leak room documents before authentication.
		if vDR, _ := vLink["dataroom"].(map[string]any); vDR != nil {
			if _, leaked := vDR["documents"]; leaked {
				t.Fatalf("email-gated link leaked documents before authenticate: %v", vDR)
			}
		}

		// 8. POST /v1/dataroom/view/:linkId/authenticate: disallowed email -> 403; allowed email -> 200 + docs + folders.
		if code, deny := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", map[string]any{
			"email": "unauthorized@otherbank.com",
		}); code != http.StatusForbidden {
			t.Fatalf("disallowed email want 403, got %d (%v)", code, deny)
		}

		code, authResp := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", map[string]any{
			"email": "ralph@genesisbanktrust.com",
		})
		if code != http.StatusOK {
			t.Fatalf("allowed email authenticate want 200, got %d (%v)", code, authResp)
		}
		viewID := str(authResp, "viewId")
		if viewID == "" {
			t.Fatalf("authenticate missing viewId: %v", authResp)
		}
		if authResp["allowDownload"] != false || authResp["enableWatermark"] != true {
			t.Fatalf("authenticate flags wrong: %v", authResp)
		}
		authDocs, _ := authResp["documents"].([]any)
		if len(authDocs) != 5 {
			t.Fatalf("authenticated viewer want 5 documents, got %d (%v)", len(authDocs), authDocs)
		}
		authFolders, _ := authResp["folders"].([]any)
		if len(authFolders) != 5 {
			t.Fatalf("authenticated viewer want 5 hierarchical folders, got %d (%v)", len(authFolders), authFolders)
		}

		// Verify view-only enforcement: inline PDF viewing succeeds with the reader's own
		// stamped copy (the link is watermarked), never the stored bytes; ?download=1 is 403.
		code, viewedPDF := req(t, app, http.MethodGet,
			"/v1/dataroom/view/"+linkID+"/document/"+seeds[0].id+"/file?viewId="+viewID, "", "", nil)
		if code != http.StatusOK || bytes.Equal(viewedPDF, seeds[0].pdf) || !bytes.HasPrefix(viewedPDF, []byte("%PDF")) {
			t.Fatalf("inline view Deck.pdf: code=%d len=%d, want 200 and a stamped PDF other than the stored %d bytes", code, len(viewedPDF), len(seeds[0].pdf))
		}
		if code, _ := req(t, app, http.MethodGet,
			"/v1/dataroom/view/"+linkID+"/document/"+seeds[0].id+"/file?viewId="+viewID+"&download=1", "", "", nil); code != http.StatusForbidden {
			t.Fatalf("download=1 on view-only link want 403, got %d", code)
		}

		// 9. Cross-org tenant isolation: Org B cannot read Org A's room, documents, or Drive link (404).
		for _, tc := range []struct {
			method, path string
		}{
			{http.MethodGet, "/v1/dataroom/datarooms/" + roomID},
			{http.MethodGet, "/v1/dataroom/documents/" + seeds[0].id},
			{http.MethodGet, "/v1/dataroom/documents/" + seeds[0].id + "/file"},
			{http.MethodGet, "/v1/dataroom/datarooms/" + roomID + "/drive"},
			{http.MethodPost, "/v1/dataroom/datarooms/" + roomID + "/drive/sync"},
			{http.MethodPost, "/v1/dataroom/datarooms/" + roomID + "/drive/link"},
		} {
			var body any
			if tc.method == http.MethodPost {
				body = map[string]any{}
			}
			if code, resp := jsonReq(t, app, tc.method, tc.path, orgB, body); code != http.StatusNotFound {
				t.Errorf("cross-org %s %s as %s want 404, got %d (%v)", tc.method, tc.path, orgB, code, resp)
			}
		}
		code, orgBRooms := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms", orgB, nil)
		if code != http.StatusOK {
			t.Fatalf("orgB list rooms want 200, got %d", code)
		}
		if rooms, _ := orgBRooms["datarooms"].([]any); len(rooms) != 0 {
			t.Fatalf("orgB must see 0 rooms, got %v", rooms)
		}
	})
}
