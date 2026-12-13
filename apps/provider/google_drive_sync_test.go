package provider

import (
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
)

type driveItemPayload struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         string   `json:"size"`
	ModifiedTime string   `json:"modifiedTime"`
	WebViewLink  string   `json:"webViewLink"`
	Parents      []string `json:"parents"`
	DriveID      string   `json:"driveId"`
}

type fakeDriveSyncServer struct {
	mu             sync.Mutex
	forbidShared   bool
	lastRequestID  string
	seenAllDrives  bool
	seenIncludeAll bool
	exportMimeSeen map[string]string
	altMediaSeen   map[string]bool
	drives         map[string]string
	files          map[string]driveItemPayload
	contents       map[string][]byte
	nextID         int
}

func newFakeDriveSyncServer() *fakeDriveSyncServer {
	return &fakeDriveSyncServer{
		exportMimeSeen: map[string]string{},
		altMediaSeen:   map[string]bool{},
		drives:         map[string]string{},
		files:          map[string]driveItemPayload{},
		contents:       map[string][]byte{},
	}
}

func (f *fakeDriveSyncServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	p := r.URL.Path
	switch {
	case p == "/drive/v3/drives" && r.Method == http.MethodPost:
		f.lastRequestID = r.URL.Query().Get("requestId")
		if f.forbidShared {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": 403, "message": "Shared Drives not permitted"},
			})
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextID++
		id := fmt.Sprintf("drv_%d", f.nextID)
		f.drives[id] = body.Name
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "name": body.Name})

	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		if r.URL.Query().Get("supportsAllDrives") == "true" {
			f.seenAllDrives = true
		}
		if r.URL.Query().Get("includeItemsFromAllDrives") == "true" {
			f.seenIncludeAll = true
		}
		q := r.URL.Query().Get("q")
		var out []driveItemPayload
		for _, item := range f.files {
			if len(item.Parents) > 0 && strings.Contains(q, "'"+item.Parents[0]+"' in parents") {
				if strings.Contains(q, "mimeType = '"+googleFolderMimeType+"'") && item.MimeType != googleFolderMimeType {
					continue
				}
				out = append(out, item)
			}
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
		item := driveItemPayload{
			ID:          id,
			Name:        body.Name,
			MimeType:    body.MimeType,
			Parents:     body.Parents,
			WebViewLink: "https://drive.google.com/drive/folders/" + id,
		}
		f.files[id] = item
		_ = json.NewEncoder(w).Encode(item)

	case strings.HasPrefix(p, "/upload/drive/v3/files") && r.Method == http.MethodPost:
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		p1, _ := mr.NextPart()
		var meta struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		_ = json.NewDecoder(p1).Decode(&meta)
		p2, _ := mr.NextPart()
		data, _ := io.ReadAll(p2)
		f.nextID++
		id := fmt.Sprintf("fil_%d", f.nextID)
		item := driveItemPayload{
			ID:           id,
			Name:         meta.Name,
			MimeType:     meta.MimeType,
			Parents:      meta.Parents,
			Size:         fmt.Sprintf("%d", len(data)),
			ModifiedTime: "2026-12-13T10:00:00Z",
			WebViewLink:  "https://drive.google.com/file/d/" + id + "/view",
		}
		f.files[id] = item
		f.contents[id] = data
		_ = json.NewEncoder(w).Encode(item)

	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/export") && r.Method == http.MethodGet:
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/export")
		f.exportMimeSeen[id] = r.URL.Query().Get("mimeType")
		data, ok := f.contents[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)

	case strings.HasPrefix(p, "/drive/v3/files/") && r.Method == http.MethodGet:
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		if r.URL.Query().Get("alt") == "media" {
			f.altMediaSeen[id] = true
			data, ok := f.contents[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
			return
		}
		item, ok := f.files[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(item)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestGoogleDriveClientProvisionSharedDriveAndFallback(t *testing.T) {
	fake := newFakeDriveSyncServer()
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(srv.Close)

	client := NewGoogleDriveClient(srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3", "test-tok", srv.Client())
	ctx := context.Background()

	// 1. Shared Drive creation succeeds with UUID requestId.
	res, err := client.ProvisionSharedDrive(ctx, "Series A Data Room")
	if err != nil {
		t.Fatalf("ProvisionSharedDrive: %v", err)
	}
	if !res.IsSharedDrive || res.DriveID == "" || res.FolderID != res.DriveID {
		t.Fatalf("unexpected Shared Drive result: %+v", res)
	}
	if len(fake.lastRequestID) != 36 {
		t.Fatalf("expected UUID requestId, got %q", fake.lastRequestID)
	}

	// 2. On 403, falls back cleanly to creating a named Drive folder.
	fake.forbidShared = true
	fb, err := client.ProvisionSharedDrive(ctx, "Personal Fallback Room")
	if err != nil {
		t.Fatalf("ProvisionSharedDrive fallback: %v", err)
	}
	if fb.IsSharedDrive || fb.DriveID != "" || fb.FolderID == "" || !strings.Contains(fb.WebViewLink, fb.FolderID) {
		t.Fatalf("unexpected fallback result: %+v", fb)
	}
}

func TestGoogleDriveClientListTreeAndDownloadOrExport(t *testing.T) {
	fake := newFakeDriveSyncServer()
	fake.files["sub1"] = driveItemPayload{
		ID: "sub1", Name: "00_Executive_Deck", MimeType: googleFolderMimeType, Parents: []string{"rootdrv"},
	}
	fake.files["slides1"] = driveItemPayload{
		ID: "slides1", Name: "00_Deck", MimeType: googlePresentationMimeType, Parents: []string{"sub1"},
		ModifiedTime: "2026-12-13T10:00:00Z",
	}
	fake.files["pdf1"] = driveItemPayload{
		ID: "pdf1", Name: "TermSheet.pdf", MimeType: "application/pdf", Parents: []string{"rootdrv"},
		ModifiedTime: "2026-12-13T11:00:00Z",
	}
	fake.contents["slides1"] = []byte("%PDF-1.7 EXPORTED SLIDES")
	fake.contents["pdf1"] = []byte("%PDF-1.7 BINARY TERM SHEET")

	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(srv.Close)

	client := NewGoogleDriveClient(srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3", "test-tok", srv.Client())
	ctx := context.Background()

	items, err := client.ListFolderTree(ctx, "rootdrv", "rootdrv")
	if err != nil {
		t.Fatalf("ListFolderTree: %v", err)
	}
	if !fake.seenAllDrives || !fake.seenIncludeAll {
		t.Fatalf("expected supportsAllDrives=true & includeItemsFromAllDrives=true")
	}
	if len(items) != 2 {
		t.Fatalf("want 2 items, got %d (%+v)", len(items), items)
	}

	byID := map[string]GoogleDriveItem{}
	for _, it := range items {
		byID[it.ID] = it
	}
	if byID["slides1"].FolderPath != "00_Executive_Deck/00_Deck" {
		t.Fatalf("slides1 FolderPath = %q, want 00_Executive_Deck/00_Deck", byID["slides1"].FolderPath)
	}

	// Native Slides -> PDF export.
	data, ct, fname, err := client.DownloadOrExportPDF(ctx, byID["slides1"], 1<<20)
	if err != nil {
		t.Fatalf("DownloadOrExportPDF slides: %v", err)
	}
	if ct != "application/pdf" || fname != "00_Deck.pdf" || string(data) != "%PDF-1.7 EXPORTED SLIDES" {
		t.Fatalf("unexpected slides export: ct=%q fname=%q data=%q", ct, fname, data)
	}
	if fake.exportMimeSeen["slides1"] != "application/pdf" {
		t.Fatalf("expected export mimeType=application/pdf, got %q", fake.exportMimeSeen["slides1"])
	}

	// Binary PDF -> alt=media.
	data, ct, fname, err = client.DownloadOrExportPDF(ctx, byID["pdf1"], 1<<20)
	if err != nil {
		t.Fatalf("DownloadOrExportPDF pdf: %v", err)
	}
	if ct != "application/pdf" || fname != "TermSheet.pdf" || string(data) != "%PDF-1.7 BINARY TERM SHEET" {
		t.Fatalf("unexpected pdf download: ct=%q fname=%q data=%q", ct, fname, data)
	}
	if !fake.altMediaSeen["pdf1"] {
		t.Fatalf("expected alt=media download for binary PDF")
	}

	// EnsureFolderPath + UploadFile.
	dirID, err := client.EnsureFolderPath(ctx, "rootdrv", "rootdrv", "01_Legal/Corporate")
	if err != nil {
		t.Fatalf("EnsureFolderPath: %v", err)
	}
	up, err := client.UploadFile(ctx, dirID, "", "Bylaws.pdf", "application/pdf", []byte("%PDF-1.7 BYLAWS"))
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if up.ID == "" || len(up.Parents) != 1 || up.Parents[0] != dirID {
		t.Fatalf("unexpected uploaded item: %+v", up)
	}
}
