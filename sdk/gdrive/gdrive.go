// Package gdrive provides a shared Google Drive v3 client for Shared Drive
// provisioning, recursive folder-tree traversal, binary download / Google
// Workspace PDF export, and folder-preserving file upload.
//
// Sibling apps (such as apps/dataroom) import sdk/gdrive rather than
// apps/provider; apps/provider registers the KMS-backed per-user OAuth factory
// via RegisterUserFactory during init.
package gdrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"zap-proto.io/zip"
)

const (
	DefaultAPIBase       = "https://www.googleapis.com/drive/v3"
	DefaultUploadAPIBase = "https://www.googleapis.com/upload/drive/v3"

	docMimeType          = "application/vnd.google-apps.document"
	sheetMimeType        = "application/vnd.google-apps.spreadsheet"
	presentationMimeType = "application/vnd.google-apps.presentation"
	drawingMimeType      = "application/vnd.google-apps.drawing"
	folderMimeType       = "application/vnd.google-apps.folder"

	maxTreeDepth = 16
	syncMaxBytes = 50 << 20 // 50 MiB cap per synced file
)

var defaultHTTP = &http.Client{Timeout: 60 * time.Second}

// Item describes a file or folder in Google Drive, optionally carrying its
// relative FolderPath within a synced root folder (e.g. "00_Deck/00_Deck.pdf").
type Item struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         int64    `json:"size,omitempty"`
	ModifiedTime string   `json:"modifiedTime,omitempty"`
	WebViewLink  string   `json:"webViewLink,omitempty"`
	Parents      []string `json:"parents,omitempty"`
	DriveID      string   `json:"driveId,omitempty"`
	FolderPath   string   `json:"folderPath,omitempty"`
}

// ProvisionResult is the result of provisioning a Shared Drive (or its fallback
// named Drive folder when Workspace Shared Drive creation is unavailable).
type ProvisionResult struct {
	DriveID       string `json:"driveId,omitempty"`
	FolderID      string `json:"folderId"`
	WebViewLink   string `json:"webViewLink"`
	IsSharedDrive bool   `json:"isSharedDrive"`
}

// TokenRunner executes fn with an authorized Google Drive OAuth bearer token.
type TokenRunner func(ctx context.Context, write bool, capability string, fn func(tok string) (int, error)) error

// Client performs authenticated Google Drive v3 operations including Shared
// Drive provisioning, recursive folder-tree traversal, binary download / Google
// Workspace PDF export, and folder-preserving file upload.
type Client struct {
	apiBase       string
	uploadAPIBase string
	httpClient    *http.Client
	runWithToken  TokenRunner
}

// NewClient creates a Client with explicit endpoints and bearer token.
func NewClient(apiBase, uploadAPIBase, token string, httpClient *http.Client) *Client {
	return NewClientWithRunner(apiBase, uploadAPIBase, httpClient, func(_ context.Context, _ bool, _ string, fn func(tok string) (int, error)) error {
		_, err := fn(token)
		return err
	})
}

// NewClientWithRunner creates a Client backed by a custom OAuth token runner.
func NewClientWithRunner(apiBase, uploadAPIBase string, httpClient *http.Client, runner TokenRunner) *Client {
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	if uploadAPIBase == "" {
		uploadAPIBase = DefaultUploadAPIBase
	}
	if httpClient == nil {
		httpClient = defaultHTTP
	}
	return &Client{
		apiBase:       strings.TrimRight(apiBase, "/"),
		uploadAPIBase: strings.TrimRight(uploadAPIBase, "/"),
		httpClient:    httpClient,
		runWithToken:  runner,
	}
}

var (
	userFactoryMu sync.RWMutex
	userFactory   func(org, user string) *Client
)

// RegisterUserFactory registers the provider-backed per-user Google Drive
// client factory (called by apps/provider at init).
func RegisterUserFactory(fn func(org, user string) *Client) {
	userFactoryMu.Lock()
	userFactory = fn
	userFactoryMu.Unlock()
}

// NewClientForUser returns a Client backed by the registered KMS-sealed Google
// Workspace OAuth provider for (org, user).
func NewClientForUser(org, user string) *Client {
	userFactoryMu.RLock()
	fn := userFactory
	userFactoryMu.RUnlock()
	if fn != nil {
		return fn(org, user)
	}
	return NewClientWithRunner(DefaultAPIBase, DefaultUploadAPIBase, defaultHTTP, func(_ context.Context, _ bool, _ string, _ func(tok string) (int, error)) error {
		return zip.Errorf(http.StatusServiceUnavailable, "google drive: provider subsystem is not mounted")
	})
}

// IsWorkspaceDoc reports whether mimeType is a native Google Workspace file
// (Docs, Slides, Sheets, Drawing) that must be exported rather than downloaded raw.
func IsWorkspaceDoc(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case docMimeType, sheetMimeType, presentationMimeType, drawingMimeType:
		return true
	default:
		return false
	}
}

func validID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
			return false
		}
	}
	return true
}

func mapAPIError(action string, status int, raw []byte) error {
	var apiErr struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error.Message != "" {
		msg = apiErr.Error.Message
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		if msg != "" {
			return zip.Errorf(status, "google drive %s: %s", action, msg)
		}
		return zip.Errorf(status, "google drive %s: permission denied", action)
	}
	if status == http.StatusNotFound {
		return zip.Errorf(http.StatusNotFound, "google drive %s: not found", action)
	}
	if msg != "" {
		return zip.Errorf(http.StatusBadGateway, "google drive %s: HTTP %d: %s", action, status, msg)
	}
	return zip.Errorf(http.StatusBadGateway, "google drive %s: HTTP %d", action, status)
}

func (c *Client) do(ctx context.Context, method, endpoint, tok, contentType string, body io.Reader, maxRead int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, zip.Errorf(http.StatusInternalServerError, "google drive request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	hc := c.httpClient
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, zip.Errorf(http.StatusBadGateway, "google drive api request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if maxRead <= 0 {
		maxRead = 4 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRead))
	if err != nil {
		return resp.StatusCode, nil, zip.Errorf(http.StatusBadGateway, "google drive api read failed")
	}
	return resp.StatusCode, raw, nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ProvisionSharedDrive creates a dedicated Google Shared Drive via
// POST /drive/v3/drives?requestId=<uuid>. If the caller lacks Workspace Shared
// Drive creation permission (HTTP 403), it falls back to a named Drive folder.
func (c *Client) ProvisionSharedDrive(ctx context.Context, name string) (*ProvisionResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, zip.ErrBadRequest("google drive: drive name is required")
	}
	reqID, err := newUUID()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: generate requestId: %v", err)
	}
	payload, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode drive request: %v", err)
	}
	endpoint := c.apiBase + "/drives?requestId=" + url.QueryEscape(reqID)

	var out ProvisionResult
	var fallbackToFolder bool
	err = c.runWithToken(ctx, true, "Google Drive write", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status == http.StatusForbidden {
			fallbackToFolder = true
			return status, nil
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapAPIError("create shared drive", status, raw)
		}
		var resp struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || resp.ID == "" {
			return status, zip.Errorf(http.StatusBadGateway, "google drive create shared drive: decode failed")
		}
		out = ProvisionResult{
			DriveID:       resp.ID,
			FolderID:      resp.ID,
			WebViewLink:   "https://drive.google.com/drive/folders/" + resp.ID,
			IsSharedDrive: true,
		}
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	if !fallbackToFolder {
		return &out, nil
	}

	folder, err := c.CreateFolder(ctx, name, "")
	if err != nil {
		return nil, err
	}
	link := folder.WebViewLink
	if link == "" {
		link = "https://drive.google.com/drive/folders/" + folder.ID
	}
	return &ProvisionResult{
		DriveID:       "",
		FolderID:      folder.ID,
		WebViewLink:   link,
		IsSharedDrive: false,
	}, nil
}

// CreateFolder creates a folder in Google Drive (My Drive or inside a Shared Drive).
func (c *Client) CreateFolder(ctx context.Context, name, parentID string) (*Item, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, zip.ErrBadRequest("google drive: folder name is required")
	}
	parentID = strings.TrimSpace(parentID)
	if parentID != "" && !validID(parentID) {
		return nil, zip.ErrBadRequest("google drive: invalid parentId")
	}
	meta := map[string]any{
		"name":     name,
		"mimeType": folderMimeType,
	}
	if parentID != "" {
		meta["parents"] = []string{parentID}
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode folder: %v", err)
	}
	endpoint := c.apiBase + "/files?fields=id,name,mimeType,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true"
	var out Item
	err = c.runWithToken(ctx, true, "Google Drive write", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapAPIError("create folder", status, raw)
		}
		var resp itemPayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive create folder: decode failed")
		}
		out = resp.toItem()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

type itemPayload struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         string   `json:"size"`
	ModifiedTime string   `json:"modifiedTime"`
	WebViewLink  string   `json:"webViewLink"`
	Parents      []string `json:"parents"`
	DriveID      string   `json:"driveId"`
}

func (p itemPayload) toItem() Item {
	size, _ := strconv.ParseInt(strings.TrimSpace(p.Size), 10, 64)
	return Item{
		ID:           p.ID,
		Name:         p.Name,
		MimeType:     p.MimeType,
		Size:         size,
		ModifiedTime: p.ModifiedTime,
		WebViewLink:  p.WebViewLink,
		Parents:      p.Parents,
		DriveID:      p.DriveID,
	}
}

// GetFolderMeta retrieves metadata for a Google Drive folder or Shared Drive root.
func (c *Client) GetFolderMeta(ctx context.Context, folderID string) (*Item, error) {
	folderID = strings.TrimSpace(folderID)
	if !validID(folderID) {
		return nil, zip.ErrBadRequest("google drive: valid folder id is required")
	}
	endpoint := fmt.Sprintf("%s/files/%s?fields=id,name,mimeType,size,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true",
		c.apiBase, url.PathEscape(folderID))
	var out Item
	err := c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapAPIError("get folder", status, raw)
		}
		var resp itemPayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive get folder: decode failed")
		}
		out = resp.toItem()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListFolderTree recursively lists all non-folder files under rootFolderID
// (including Shared Drives), populating each item's FolderPath relative to
// rootFolderID.
func (c *Client) ListFolderTree(ctx context.Context, rootFolderID, driveID string) ([]Item, error) {
	rootFolderID = strings.TrimSpace(rootFolderID)
	if !validID(rootFolderID) {
		return nil, zip.ErrBadRequest("google drive: valid root folder id is required")
	}
	driveID = strings.TrimSpace(driveID)
	if driveID != "" && !validID(driveID) {
		return nil, zip.ErrBadRequest("google drive: invalid driveId")
	}

	var result []Item
	visited := map[string]bool{}

	var walk func(folderID, prefix string, depth int) error
	walk = func(folderID, prefix string, depth int) error {
		if depth > maxTreeDepth || visited[folderID] {
			return nil
		}
		visited[folderID] = true

		children, err := c.listChildren(ctx, folderID, driveID)
		if err != nil {
			return err
		}
		for _, item := range children {
			cleanName := sanitizeSegment(item.Name)
			relPath := cleanName
			if prefix != "" {
				relPath = prefix + "/" + cleanName
			}
			if item.MimeType == folderMimeType {
				if err := walk(item.ID, relPath, depth+1); err != nil {
					return err
				}
				continue
			}
			item.FolderPath = relPath
			result = append(result, item)
		}
		return nil
	}

	if err := walk(rootFolderID, "", 0); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) listChildren(ctx context.Context, folderID, driveID string) ([]Item, error) {
	var all []Item
	pageToken := ""
	for {
		params := url.Values{
			"fields":                    {"nextPageToken,files(id,name,mimeType,size,modifiedTime,webViewLink,parents,driveId)"},
			"pageSize":                  {"100"},
			"supportsAllDrives":         {"true"},
			"includeItemsFromAllDrives": {"true"},
			"q":                         {fmt.Sprintf("'%s' in parents and trashed = false", folderID)},
		}
		if driveID != "" {
			params.Set("corpora", "drive")
			params.Set("driveId", driveID)
		}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		endpoint := c.apiBase + "/files?" + params.Encode()
		var page []Item
		var next string
		err := c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
			status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, 4<<20)
			if reqErr != nil {
				return status, reqErr
			}
			if status != http.StatusOK {
				return status, mapAPIError("list folder tree", status, raw)
			}
			var resp struct {
				Files         []itemPayload `json:"files"`
				NextPageToken string        `json:"nextPageToken"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return status, zip.Errorf(http.StatusBadGateway, "google drive list folder tree: decode failed")
			}
			page = make([]Item, 0, len(resp.Files))
			for _, f := range resp.Files {
				page = append(page, f.toItem())
			}
			next = resp.NextPageToken
			return status, nil
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			break
		}
		pageToken = next
	}
	return all, nil
}

// DownloadOrExportPDF downloads a binary Drive file via alt=media or exports a
// native Google Docs/Slides/Sheets/Drawing document as application/pdf.
func (c *Client) DownloadOrExportPDF(ctx context.Context, item Item, maxBytes int64) (data []byte, contentType string, filename string, err error) {
	if !validID(item.ID) {
		return nil, "", "", zip.ErrBadRequest("google drive: valid file id is required")
	}
	if maxBytes <= 0 || maxBytes > syncMaxBytes {
		maxBytes = syncMaxBytes
	}

	var endpoint string
	if IsWorkspaceDoc(item.MimeType) {
		contentType = "application/pdf"
		filename = ensurePDFExt(item.Name)
		endpoint = fmt.Sprintf("%s/files/%s/export?mimeType=%s",
			c.apiBase, url.PathEscape(item.ID), url.QueryEscape(contentType))
	} else {
		contentType = item.MimeType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		filename = item.Name
		if filename == "" {
			filename = "document"
		}
		endpoint = fmt.Sprintf("%s/files/%s?alt=media&supportsAllDrives=true",
			c.apiBase, url.PathEscape(item.ID))
	}

	err = c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, maxBytes+1)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapAPIError("download file", status, raw)
		}
		if int64(len(raw)) > maxBytes {
			return status, zip.Errorf(http.StatusRequestEntityTooLarge, "google drive: file %q exceeds size limit", item.Name)
		}
		data = raw
		return status, nil
	})
	if err != nil {
		return nil, "", "", err
	}
	return data, contentType, filename, nil
}

// EnsureFolderPath ensures a slash-separated relative directory path exists
// under rootFolderID, reusing matching child folders and creating missing ones.
func (c *Client) EnsureFolderPath(ctx context.Context, rootFolderID, driveID, relDir string) (string, error) {
	cur := strings.TrimSpace(rootFolderID)
	if !validID(cur) {
		return "", zip.ErrBadRequest("google drive: valid root folder id is required")
	}
	cleaned := strings.Trim(path.Clean("/"+strings.TrimSpace(relDir)), "/")
	if cleaned == "" || cleaned == "." {
		return cur, nil
	}
	for _, seg := range strings.Split(cleaned, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		existing, err := c.findChildFolder(ctx, cur, driveID, seg)
		if err != nil {
			return "", err
		}
		if existing != "" {
			cur = existing
			continue
		}
		created, err := c.CreateFolder(ctx, seg, cur)
		if err != nil {
			return "", err
		}
		cur = created.ID
	}
	return cur, nil
}

func (c *Client) findChildFolder(ctx context.Context, parentID, driveID, name string) (string, error) {
	escaped := strings.ReplaceAll(name, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	params := url.Values{
		"fields":                    {"files(id,name,mimeType)"},
		"pageSize":                  {"10"},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
		"q":                         {fmt.Sprintf("'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false", parentID, escaped, folderMimeType)},
	}
	if driveID != "" {
		params.Set("corpora", "drive")
		params.Set("driveId", driveID)
	}
	endpoint := c.apiBase + "/files?" + params.Encode()
	var foundID string
	err := c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapAPIError("find folder", status, raw)
		}
		var resp struct {
			Files []itemPayload `json:"files"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive find folder: decode failed")
		}
		for _, f := range resp.Files {
			if f.Name == name && f.MimeType == folderMimeType {
				foundID = f.ID
				break
			}
		}
		return status, nil
	})
	if err != nil {
		return "", err
	}
	return foundID, nil
}

// UploadFile uploads a new file (fileID == "") or updates an existing file in
// Google Drive via multipart upload with supportsAllDrives=true.
func (c *Client) UploadFile(ctx context.Context, parentID, fileID, name, mimeType string, data []byte) (*Item, error) {
	fileID = strings.TrimSpace(fileID)
	name = strings.TrimSpace(name)
	parentID = strings.TrimSpace(parentID)
	if fileID != "" && !validID(fileID) {
		return nil, zip.ErrBadRequest("google drive: invalid fileId")
	}
	if fileID == "" && name == "" {
		return nil, zip.ErrBadRequest("google drive: name is required when uploading a file")
	}
	if parentID != "" && !validID(parentID) {
		return nil, zip.ErrBadRequest("google drive: invalid parentId")
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	meta := map[string]any{}
	if name != "" {
		meta["name"] = name
	}
	meta["mimeType"] = mimeType
	if fileID == "" && parentID != "" {
		meta["parents"] = []string{parentID}
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode metadata: %v", err)
	}

	method := http.MethodPost
	endpoint := c.uploadAPIBase + "/files?uploadType=multipart&fields=id,name,mimeType,size,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true"
	if fileID != "" {
		method = http.MethodPatch
		endpoint = fmt.Sprintf("%s/files/%s?uploadType=multipart&fields=id,name,mimeType,size,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true",
			c.uploadAPIBase, url.PathEscape(fileID))
	}

	var out Item
	err = c.runWithToken(ctx, true, "Google Drive write", func(tok string) (int, error) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		metaHeader := make(textproto.MIMEHeader)
		metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
		mp, mpErr := mw.CreatePart(metaHeader)
		if mpErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "google drive: multipart metadata: %v", mpErr)
		}
		if _, wErr := mp.Write(metaBytes); wErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "google drive: write metadata: %v", wErr)
		}
		fileHeader := make(textproto.MIMEHeader)
		fileHeader.Set("Content-Type", mimeType)
		fp, fpErr := mw.CreatePart(fileHeader)
		if fpErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "google drive: multipart body: %v", fpErr)
		}
		if _, wErr := fp.Write(data); wErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "google drive: write body: %v", wErr)
		}
		if cErr := mw.Close(); cErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "google drive: finalize multipart: %v", cErr)
		}

		status, raw, reqErr := c.do(ctx, method, endpoint, tok, "multipart/related; boundary="+mw.Boundary(), &buf, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapAPIError("upload file", status, raw)
		}
		var resp itemPayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive upload file: decode failed")
		}
		out = resp.toItem()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func ensurePDFExt(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "document.pdf"
	}
	if strings.HasSuffix(strings.ToLower(name), ".pdf") {
		return name
	}
	return name + ".pdf"
}

func sanitizeSegment(name string) string {
	s := strings.TrimSpace(name)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	if s == "" || s == "." || s == ".." {
		return "untitled"
	}
	return s
}
