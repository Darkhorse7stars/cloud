package dataroom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// fakeGoogleDriveAPI is an in-memory Google Drive v3 httptest server supporting
// Shared Drive creation (with toggleable 403 fallback), folder creation, recursive
// listing with supportsAllDrives/includeItemsFromAllDrives, binary alt=media download,
// native Google Workspace PDF export, and multipart uploads.
type fakeGoogleDriveAPI struct {
	mu                sync.Mutex
	forbidSharedDrive bool
	sharedDriveReqs   []string
	exportCalls       map[string]string
	downloadCalls     map[string]int
	listAllDrivesSeen bool
	drives            map[string]string
	items             map[string]fakeDriveNode
	contents          map[string][]byte
	nextID            int
}

type fakeDriveNode struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         string   `json:"size,omitempty"`
	ModifiedTime string   `json:"modifiedTime,omitempty"`
	WebViewLink  string   `json:"webViewLink,omitempty"`
	Parents      []string `json:"parents,omitempty"`
	DriveID      string   `json:"driveId,omitempty"`
}

func newFakeGoogleDriveAPI() *fakeGoogleDriveAPI {
	return &fakeGoogleDriveAPI{
		exportCalls:   map[string]string{},
		downloadCalls: map[string]int{},
		drives:        map[string]string{},
		items:         map[string]fakeDriveNode{},
		contents:      map[string][]byte{},
	}
}

func (f *fakeGoogleDriveAPI) addFolder(id, name, parentID, driveID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var parents []string
	if parentID != "" {
		parents = []string{parentID}
	}
	f.items[id] = fakeDriveNode{
		ID:          id,
		Name:        name,
		MimeType:    "application/vnd.google-apps.folder",
		Parents:     parents,
		DriveID:     driveID,
		WebViewLink: "https://drive.google.com/drive/folders/" + id,
	}
}

func (f *fakeGoogleDriveAPI) addFile(id, name, mimeType, parentID, driveID, modTime string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[id] = fakeDriveNode{
		ID:           id,
		Name:         name,
		MimeType:     mimeType,
		Size:         fmt.Sprintf("%d", len(body)),
		ModifiedTime: modTime,
		Parents:      []string{parentID},
		DriveID:      driveID,
		WebViewLink:  "https://drive.google.com/file/d/" + id + "/view",
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	f.contents[id] = cp
}

func (f *fakeGoogleDriveAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-drive-token" {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 401, "message": "unauthorized"}})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	p := r.URL.Path
	switch {
	case p == "/drive/v3/drives" && r.Method == http.MethodPost:
		f.sharedDriveReqs = append(f.sharedDriveReqs, r.URL.Query().Get("requestId"))
		if f.forbidSharedDrive {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 403, "message": "User cannot create Shared Drives"},
			})
			return
		}
		var reqBody struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		f.nextID++
		id := fmt.Sprintf("sdrv_%d", f.nextID)
		f.drives[id] = reqBody.Name
		f.items[id] = fakeDriveNode{
			ID:          id,
			Name:        reqBody.Name,
			MimeType:    "application/vnd.google-apps.folder",
			DriveID:     id,
			WebViewLink: "https://drive.google.com/drive/folders/" + id,
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "name": reqBody.Name})

	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		if r.URL.Query().Get("supportsAllDrives") == "true" && r.URL.Query().Get("includeItemsFromAllDrives") == "true" {
			f.listAllDrivesSeen = true
		}
		q := r.URL.Query().Get("q")
		wantFolderOnly := strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'")
		var wantName string
		if idx := strings.Index(q, "name = '"); idx >= 0 {
			rest := q[idx+len("name = '"):]
			if end := strings.Index(rest, "'"); end >= 0 {
				wantName = rest[:end]
			}
		}
		out := make([]fakeDriveNode, 0)
		for _, it := range f.items {
			if len(it.Parents) == 0 {
				continue
			}
			if !strings.Contains(q, "'"+it.Parents[0]+"' in parents") {
				continue
			}
			if wantFolderOnly && it.MimeType != "application/vnd.google-apps.folder" {
				continue
			}
			if wantName != "" && it.Name != wantName {
				continue
			}
			out = append(out, it)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})

	case p == "/drive/v3/files" && r.Method == http.MethodPost:
		var body struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextID++
		id := fmt.Sprintf("fld_%d", f.nextID)
		node := fakeDriveNode{
			ID:          id,
			Name:        body.Name,
			MimeType:    body.MimeType,
			Parents:     body.Parents,
			WebViewLink: "https://drive.google.com/drive/folders/" + id,
		}
		f.items[id] = node
		_ = json.NewEncoder(w).Encode(node)

	case strings.HasPrefix(p, "/upload/drive/v3/files") && (r.Method == http.MethodPost || r.Method == http.MethodPatch):
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		partMeta, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var meta struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		_ = json.NewDecoder(partMeta).Decode(&meta)
		partFile, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(partFile)
		f.nextID++
		id := fmt.Sprintf("ufil_%d", f.nextID)
		node := fakeDriveNode{
			ID:           id,
			Name:         meta.Name,
			MimeType:     meta.MimeType,
			Parents:      meta.Parents,
			Size:         fmt.Sprintf("%d", len(data)),
			ModifiedTime: "2026-12-13T12:00:00Z",
			WebViewLink:  "https://drive.google.com/file/d/" + id + "/view",
		}
		f.items[id] = node
		f.contents[id] = data
		_ = json.NewEncoder(w).Encode(node)

	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/export") && r.Method == http.MethodGet:
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/export")
		f.exportCalls[id] = r.URL.Query().Get("mimeType")
		data, ok := f.contents[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", r.URL.Query().Get("mimeType"))
		_, _ = w.Write(data)

	case strings.HasPrefix(p, "/drive/v3/files/") && r.Method == http.MethodGet:
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		if r.URL.Query().Get("alt") == "media" {
			f.downloadCalls[id]++
			data, ok := f.contents[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
			return
		}
		node, ok := f.items[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "not found"}})
			return
		}
		_ = json.NewEncoder(w).Encode(node)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func mountDriveApp(t *testing.T, fake *fakeGoogleDriveAPI) (*zip.App, *memVFS) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(srv.Close)

	app, vfs := mountFlowApp(t)
	mounted.State.driveFactory = func(_ context.Context, _, _ string) driveClient {
		return provider.NewGoogleDriveClient(srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3", "test-drive-token", srv.Client())
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	return app, vfs
}

// TestDataroomDriveProvisionSharedDriveAndMirror proves:
//  1. POST /v1/dataroom/datarooms/:id/drive/link provisions a dedicated Google Shared Drive
//     via POST /drive/v3/drives?requestId=<uuid>.
//  2. Existing dataroom documents (including ones placed in nested folderPaths) are mirrored
//     up to Drive preserving their folder structure.
//  3. GET /v1/dataroom/datarooms/:id/drive reports the Shared Drive URL & sync counters.
func TestDataroomDriveProvisionSharedDriveAndMirror(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := newFakeGoogleDriveAPI()
		app, _ := mountDriveApp(t, fake)
		const org = "acme"

		// Create room + upload two local documents (one in a folder, one at root).
		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", org, map[string]any{"name": "Series A Room"})
		if code != http.StatusOK {
			t.Fatalf("create room: %d %v", code, m)
		}
		roomID := str(m, "dataroom", "id")

		deckBytes := []byte("%PDF-1.7\nEXECUTIVE DECK\n%%EOF")
		doc1 := upload(t, app, org, "00_Deck.pdf", "application/pdf", deckBytes)
		if code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/documents", org, map[string]any{
			"documentId": doc1,
			"folderPath": "00_Executive_Deck/00_Deck.pdf",
		}); code != http.StatusOK {
			t.Fatalf("attach doc1: %d %v", code, m)
		}

		memoBytes := []byte("%PDF-1.7\nINVESTOR MEMO\n%%EOF")
		doc2 := upload(t, app, org, "Memo.pdf", "application/pdf", memoBytes)
		if code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/documents", org, map[string]any{
			"documentId": doc2,
		}); code != http.StatusOK {
			t.Fatalf("attach doc2: %d %v", code, m)
		}

		// Link the room -> provisions Shared Drive and mirrors both local files up.
		code, linked := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/link", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("drive link want 200, got %d (%v)", code, linked)
		}
		if linked["isSharedDrive"] != true {
			t.Fatalf("expected isSharedDrive=true, got %v", linked)
		}
		driveID, _ := linked["driveId"].(string)
		folderID, _ := linked["folderId"].(string)
		webLink, _ := linked["webViewLink"].(string)
		if driveID == "" || folderID != driveID || !strings.Contains(webLink, driveID) {
			t.Fatalf("unexpected Shared Drive metadata: %v", linked)
		}
		if len(fake.sharedDriveReqs) != 1 || len(fake.sharedDriveReqs[0]) != 36 {
			t.Fatalf("expected 1 POST /drive/v3/drives with UUID requestId, got %v", fake.sharedDriveReqs)
		}
		if mf, _ := linked["mirroredFiles"].(float64); mf != 2 {
			t.Fatalf("want mirroredFiles=2, got %v", linked["mirroredFiles"])
		}

		// Verify the subfolder 00_Executive_Deck and mirrored files exist on Drive.
		fake.mu.Lock()
		var subFolderID string
		var sawDeck, sawMemo bool
		for _, it := range fake.items {
			if it.MimeType == "application/vnd.google-apps.folder" && it.Name == "00_Executive_Deck" && len(it.Parents) == 1 && it.Parents[0] == folderID {
				subFolderID = it.ID
			}
		}
		for _, it := range fake.items {
			if it.Name == "00_Deck.pdf" && len(it.Parents) == 1 && it.Parents[0] == subFolderID && bytes.Equal(fake.contents[it.ID], deckBytes) {
				sawDeck = true
			}
			if it.Name == "Memo.pdf" && len(it.Parents) == 1 && it.Parents[0] == folderID && bytes.Equal(fake.contents[it.ID], memoBytes) {
				sawMemo = true
			}
		}
		fake.mu.Unlock()
		if subFolderID == "" || !sawDeck || !sawMemo {
			t.Fatalf("mirror check failed: subFolderID=%q sawDeck=%v sawMemo=%v", subFolderID, sawDeck, sawMemo)
		}

		// GET /v1/dataroom/datarooms/:id/drive reports linked status & counts.
		code, status := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID+"/drive", org, nil)
		if code != http.StatusOK {
			t.Fatalf("get drive status want 200, got %d (%v)", code, status)
		}
		if status["linked"] != true || status["isSharedDrive"] != true || status["driveId"] != driveID {
			t.Fatalf("unexpected drive status: %v", status)
		}
		if synced, _ := status["syncedDocs"].(float64); synced != 2 {
			t.Fatalf("want syncedDocs=2, got %v", status["syncedDocs"])
		}
		if total, _ := status["totalDocs"].(float64); total != 2 {
			t.Fatalf("want totalDocs=2, got %v", status["totalDocs"])
		}
	})
}

// TestDataroomDriveFallbackFolderOn403 proves that when POST /drive/v3/drives returns
// 403 (account lacks Workspace Shared Drive permission), linking cleanly falls back to
// a named Drive folder with isSharedDrive=false.
func TestDataroomDriveFallbackFolderOn403(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := newFakeGoogleDriveAPI()
		fake.forbidSharedDrive = true
		app, _ := mountDriveApp(t, fake)
		const org = "acme"

		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", org, map[string]any{"name": "Fallback Room"})
		if code != http.StatusOK {
			t.Fatalf("create room: %d %v", code, m)
		}
		roomID := str(m, "dataroom", "id")

		code, linked := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/link", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("fallback link want 200, got %d (%v)", code, linked)
		}
		if linked["isSharedDrive"] != false {
			t.Fatalf("expected isSharedDrive=false on 403 fallback, got %v", linked)
		}
		if driveID, _ := linked["driveId"].(string); driveID != "" {
			t.Fatalf("expected empty driveId on folder fallback, got %q", driveID)
		}
		folderID, _ := linked["folderId"].(string)
		webLink, _ := linked["webViewLink"].(string)
		if folderID == "" || !strings.Contains(webLink, folderID) {
			t.Fatalf("expected valid folderId and webViewLink, got %v", linked)
		}

		code, status := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID+"/drive", org, nil)
		if code != http.StatusOK {
			t.Fatalf("get drive status: %d %v", code, status)
		}
		if status["linked"] != true || status["isSharedDrive"] != false || status["folderId"] != folderID {
			t.Fatalf("unexpected fallback drive status: %v", status)
		}
	})
}

// TestDataroomDriveBidirectionalFolderSyncAndPublicBrowsing proves the complete
// bidirectional sync workflow:
//   - Links an existing Shared Drive populated with nested folders, Google Slides,
//     Google Sheets, and binary PDFs.
//   - Pulls all remote files with preserved folderPaths (auto-exporting Slides & Sheets
//     to PDF via /export?mimeType=application/pdf) and pushes local-only dataroom files up.
//   - Proves idempotent re-sync (0 pulled, 0 pushed, all skipped) and modified-file update.
//   - Proves admin room detail (GET /datarooms/:id) and public viewer (GET /view/:linkId
//     and POST /view/:linkId/authenticate + file download) expose folderPath and nested
//     folder tree metadata natively.
func TestDataroomDriveBidirectionalFolderSyncAndPublicBrowsing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := newFakeGoogleDriveAPI()

		// Pre-populate an existing Shared Drive with nested folders & Workspace docs.
		const sharedDriveID = "sdrv_existing"
		fake.addFolder(sharedDriveID, "Investor Data Room", "", sharedDriveID)
		fake.addFolder("f_exec", "00_Executive_Deck", sharedDriveID, sharedDriveID)
		fake.addFolder("f_fin", "01_Financials", sharedDriveID, sharedDriveID)
		fake.addFolder("f_fin_2026", "2026", "f_fin", sharedDriveID)

		slidesPDFv1 := []byte("%PDF-1.7\nSLIDES DECK V1\n%%EOF")
		onePagerPDF := []byte("%PDF-1.7\nONE PAGER PDF\n%%EOF")
		sheetPDF := []byte("%PDF-1.7\nFINANCIAL MODEL SHEET PDF\n%%EOF")
		readmePDF := []byte("%PDF-1.7\nROOT README PDF\n%%EOF")

		fake.addFile("g_slides_1", "00_Deck", "application/vnd.google-apps.presentation", "f_exec", sharedDriveID, "2026-12-10T10:00:00Z", slidesPDFv1)
		fake.addFile("g_pdf_1", "01_One_Pager.pdf", "application/pdf", "f_exec", sharedDriveID, "2026-12-10T11:00:00Z", onePagerPDF)
		fake.addFile("g_sheet_1", "Model", "application/vnd.google-apps.spreadsheet", "f_fin_2026", sharedDriveID, "2026-12-10T12:00:00Z", sheetPDF)
		fake.addFile("g_root_1", "README.pdf", "application/pdf", sharedDriveID, sharedDriveID, "2026-12-10T13:00:00Z", readmePDF)

		app, _ := mountDriveApp(t, fake)
		const org = "acme"

		// Create room & link to existing Shared Drive.
		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", org, map[string]any{"name": "Diligence Room"})
		if code != http.StatusOK {
			t.Fatalf("create room: %d %v", code, m)
		}
		roomID := str(m, "dataroom", "id")

		code, linked := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/link", org, map[string]any{
			"driveId": sharedDriveID,
		})
		if code != http.StatusOK || linked["isSharedDrive"] != true || linked["driveId"] != sharedDriveID {
			t.Fatalf("link existing shared drive failed: %d %v", code, linked)
		}

		// Upload a local-only file in a subfolder before syncing.
		charterPDF := []byte("%PDF-1.7\nLOCAL CHARTER\n%%EOF")
		localDocID := upload(t, app, org, "Charter.pdf", "application/pdf", charterPDF)
		if code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/documents", org, map[string]any{
			"documentId": localDocID,
			"folderPath": "02_Legal/Charter.pdf",
		}); code != http.StatusOK {
			t.Fatalf("attach local doc: %d %v", code, m)
		}

		// 1. First bidirectional sync: pulls 4 remote files, pushes 1 local-only file.
		code, syncRes := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/sync", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("sync want 200, got %d (%v)", code, syncRes)
		}
		if syncRes["pulled"] != float64(4) || syncRes["pushed"] != float64(1) || syncRes["skipped"] != float64(0) || syncRes["updated"] != float64(0) {
			t.Fatalf("first sync counters wrong: %v", syncRes)
		}
		if !fake.listAllDrivesSeen {
			t.Fatalf("expected supportsAllDrives=true & includeItemsFromAllDrives=true during folder-tree listing")
		}
		if fake.exportCalls["g_slides_1"] != "application/pdf" || fake.exportCalls["g_sheet_1"] != "application/pdf" {
			t.Fatalf("expected Slides & Sheets exported as application/pdf, got %v", fake.exportCalls)
		}
		if fake.downloadCalls["g_pdf_1"] != 1 || fake.downloadCalls["g_root_1"] != 1 {
			t.Fatalf("expected binary PDFs downloaded via alt=media once, got %v", fake.downloadCalls)
		}

		// 2. Idempotent re-sync: 0 pulled, 0 pushed, 0 updated, 5 skipped.
		code, syncRes2 := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/sync", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("second sync want 200, got %d (%v)", code, syncRes2)
		}
		if syncRes2["pulled"] != float64(0) || syncRes2["pushed"] != float64(0) || syncRes2["updated"] != float64(0) || syncRes2["skipped"] != float64(5) {
			t.Fatalf("idempotent re-sync counters wrong: %v", syncRes2)
		}

		// 3. Remote update on Google Slides triggers updated=1 and refreshes VFS bytes.
		slidesPDFv2 := []byte("%PDF-1.7\nSLIDES DECK V2 UPDATED\n%%EOF")
		fake.addFile("g_slides_1", "00_Deck", "application/vnd.google-apps.presentation", "f_exec", sharedDriveID, "2026-12-11T15:00:00Z", slidesPDFv2)

		code, syncRes3 := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+roomID+"/drive/sync", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("third sync want 200, got %d (%v)", code, syncRes3)
		}
		if syncRes3["updated"] != float64(1) || syncRes3["pulled"] != float64(0) || syncRes3["pushed"] != float64(0) || syncRes3["skipped"] != float64(4) {
			t.Fatalf("update sync counters wrong: %v", syncRes3)
		}

		// 4. Admin room detail returns folderPath on every document + nested folders tree + drive info.
		code, roomDetail := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms/"+roomID, org, nil)
		if code != http.StatusOK {
			t.Fatalf("get dataroom: %d %v", code, roomDetail)
		}
		drObj := roomDetail["dataroom"].(map[string]any)
		adminDocs := drObj["documents"].([]any)
		if len(adminDocs) != 5 {
			t.Fatalf("want 5 documents in room, got %d", len(adminDocs))
		}
		pathsByName := map[string]string{}
		var slidesDocID string
		for _, raw := range adminDocs {
			d := raw.(map[string]any)
			name := d["name"].(string)
			fp, _ := d["folderPath"].(string)
			pathsByName[name] = fp
			if name == "00_Deck.pdf" {
				slidesDocID = d["id"].(string)
			}
		}
		wantPaths := map[string]string{
			"00_Deck.pdf":      "00_Executive_Deck/00_Deck.pdf",
			"01_One_Pager.pdf": "00_Executive_Deck/01_One_Pager.pdf",
			"Model.pdf":        "01_Financials/2026/Model.pdf",
			"README.pdf":       "README.pdf",
			"Charter.pdf":      "02_Legal/Charter.pdf",
		}
		for name, wantFP := range wantPaths {
			if pathsByName[name] != wantFP {
				t.Errorf("admin doc %q folderPath = %q, want %q", name, pathsByName[name], wantFP)
			}
		}
		adminFolders, _ := drObj["folders"].([]any)
		if len(adminFolders) != 3 {
			t.Fatalf("want 3 top-level folders (00_Executive_Deck, 01_Financials, 02_Legal), got %v", adminFolders)
		}
		// Verify nested 01_Financials/2026 subfolder.
		finFolder := adminFolders[1].(map[string]any)
		if finFolder["name"] != "01_Financials" {
			t.Fatalf("expected 01_Financials folder, got %v", finFolder)
		}
		finChildren, _ := finFolder["children"].([]any)
		if len(finChildren) != 1 || finChildren[0].(map[string]any)["path"] != "01_Financials/2026" {
			t.Fatalf("expected nested 01_Financials/2026 folder, got %v", finChildren)
		}

		// 5. Public viewer on an open link sees documents with folderPath and nested folder tree
		//    directly on GET /v1/dataroom/view/:linkId AND after POST /authenticate!
		code, linkResp := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, map[string]any{
			"dataroomId":     roomID,
			"name":           "Public Investor Link",
			"emailProtected": false,
			"allowDownload":  true,
		})
		if code != http.StatusOK {
			t.Fatalf("create link: %d %v", code, linkResp)
		}
		linkID := str(linkResp, "link", "id")

		code, viewMeta := jsonReq(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /view/%s: %d %v", linkID, code, viewMeta)
		}
		viewDR := viewMeta["link"].(map[string]any)["dataroom"].(map[string]any)
		viewDocs, _ := viewDR["documents"].([]any)
		viewFolders, _ := viewDR["folders"].([]any)
		if len(viewDocs) != 5 || len(viewFolders) != 3 {
			t.Fatalf("public GET /view/%s missing synced docs/folders: docs=%d folders=%d (%v)", linkID, len(viewDocs), len(viewFolders), viewDR)
		}
		sawSlidesFolderPath := false
		for _, raw := range viewDocs {
			d := raw.(map[string]any)
			if d["name"] == "00_Deck.pdf" && d["folderPath"] == "00_Executive_Deck/00_Deck.pdf" {
				sawSlidesFolderPath = true
			}
		}
		if !sawSlidesFolderPath {
			t.Fatalf("public viewer did not carry folderPath for synced Slides PDF: %v", viewDocs)
		}

		// Authenticate and download the updated Google Slides PDF natively through the link!
		code, authResp := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("authenticate: %d %v", code, authResp)
		}
		viewID := str(authResp, "viewId")
		if authFolders, _ := authResp["folders"].([]any); len(authFolders) != 3 {
			t.Fatalf("authenticate missing folder tree: %v", authResp)
		}
		code, dlBytes := req(t, app, http.MethodGet,
			"/v1/dataroom/view/"+linkID+"/document/"+slidesDocID+"/file?viewId="+viewID+"&download=1", "", "", nil)
		if code != http.StatusOK || !bytes.Equal(dlBytes, slidesPDFv2) {
			t.Fatalf("viewer download of updated Slides PDF: code=%d got=%q want=%q", code, dlBytes, slidesPDFv2)
		}
	})
}

// TestDataroomDriveRoutesAuthCSRFAndTenancy verifies that the new Drive routes obey
// the exact same Admin gate, CSRF guard, cross-tenant isolation, and MCP tool schema
// rules as the rest of /v1/dataroom.
func TestDataroomDriveRoutesAuthCSRFAndTenancy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := newFakeGoogleDriveAPI()
		srv := httptest.NewServer(http.HandlerFunc(fake.serve))
		t.Cleanup(srv.Close)

		app, _ := mountMCPApp(t)
		mounted.State.driveFactory = func(_ context.Context, _, _ string) driveClient {
			return provider.NewGoogleDriveClient(srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3", "test-drive-token", srv.Client())
		}

		// Verify all 3 new Drive ops are published as MCP tools with descriptions & schemas.
		byName := map[string]map[string]any{}
		for _, tool := range app.MCPTools() {
			if n, _ := tool["name"].(string); n != "" {
				byName[n] = tool
			}
		}
		for _, name := range []string{
			"post_dataroom_datarooms_by_id_drive_link",
			"post_dataroom_datarooms_by_id_drive_sync",
			"get_dataroom_datarooms_by_id_drive",
		} {
			tool, ok := byName[name]
			if !ok {
				t.Fatalf("missing MCP tool %q", name)
			}
			if desc, _ := tool["description"].(string); strings.TrimSpace(desc) == "" {
				t.Errorf("MCP tool %q missing description", name)
			}
			if tool["inputSchema"] == nil {
				t.Errorf("MCP tool %q missing inputSchema", name)
			}
		}

		// Create a room in org "acme".
		code, m := sendJSON(t, app, orgAdmin, http.MethodPost, "/v1/dataroom/datarooms", map[string]any{"name": "Board"})
		if code != http.StatusOK {
			t.Fatalf("create room: %d %v", code, m)
		}
		roomID := str(m, "dataroom", "id")

		for _, rt := range []struct {
			method, path string
			body         []byte
			write        bool
		}{
			{http.MethodPost, "/v1/dataroom/datarooms/" + roomID + "/drive/link", []byte(`{}`), true},
			{http.MethodPost, "/v1/dataroom/datarooms/" + roomID + "/drive/sync", []byte(`{}`), true},
			{http.MethodGet, "/v1/dataroom/datarooms/" + roomID + "/drive", nil, false},
		} {
			if c, _ := send(t, app, anonymous, rt.method, rt.path, "application/json", rt.body); c != http.StatusUnauthorized {
				t.Errorf("%s %s anonymous: got %d, want 401", rt.method, rt.path, c)
			}
			if c, _ := send(t, app, member, rt.method, rt.path, "application/json", rt.body); c != http.StatusForbidden {
				t.Errorf("%s %s non-admin member: got %d, want 403", rt.method, rt.path, c)
			}
			if rt.write {
				if c, b := send(t, app, forged, rt.method, rt.path, "application/json", rt.body); c != http.StatusForbidden || !strings.Contains(string(b), cloud.Unasked) {
					t.Errorf("%s %s forged CSRF: got %d %s, want 403 anti-forgery", rt.method, rt.path, c, b)
				}
			}
			// Another org's admin gets 404 (tenant isolation).
			otherAdmin := role{name: "other org admin", org: "other", orgAdmin: true}
			if c, _ := send(t, app, otherAdmin, rt.method, rt.path, "application/json", rt.body); c != http.StatusNotFound {
				t.Errorf("%s %s foreign org admin: got %d, want 404", rt.method, rt.path, c)
			}
		}
	})
}
