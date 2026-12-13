package provider

// google_drive.go exposes per-user Google Drive operations backed by the
// signed-in caller's own KMS-sealed Google OAuth credential (google_user.go).
// Every read and write checks Drive scope before calling Google, automatically
// rotates expiring/refused tokens via withGoogleUserToken, and records mutating
// actions in the audit trail.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"

	"zap-proto.io/zip"
)

// Package vars (not consts) so tests can point Drive calls at an httptest server.
var (
	googleUserDriveAPIBase       = "https://www.googleapis.com/drive/v3"
	googleUserDriveUploadAPIBase = "https://www.googleapis.com/upload/drive/v3"
)

const (
	googleDriveDefaultPageSize = 25
	googleDriveMaxPageSize     = 100
	googleDriveMaxReadBytes    = 256 << 10 // 256 KiB cap for file text/export reads
	googleDriveMaxUploadBytes  = 10 << 20  // 10 MiB cap for file uploads

	googleDocMimeType          = "application/vnd.google-apps.document"
	googleSheetMimeType        = "application/vnd.google-apps.spreadsheet"
	googlePresentationMimeType = "application/vnd.google-apps.presentation"
	googleDrawingMimeType      = "application/vnd.google-apps.drawing"
	googleFolderMimeType       = "application/vnd.google-apps.folder"
	googleDriveSyncMaxBytes    = 64 << 20 // 64 MiB cap for binary Drive downloads/exports
	googleDriveMaxTreeDepth    = 32
)

// ── wire types ───────────────────────────────────────────────────────────────

// googleDriveFile describes one file or folder in the caller's Google Drive.
type googleDriveFile struct {
	// ID is Google Drive's unique file or folder identifier.
	ID string `json:"id"`
	// Name is the file or folder display name in Drive.
	Name string `json:"name"`
	// MimeType is the MIME type recorded by Drive (Google Docs/Sheets/Slides/Folders use application/vnd.google-apps.*).
	MimeType string `json:"mimeType"`
	// Size is the file size in bytes when reported by Drive (0 for folders and native Google Docs).
	Size int64 `json:"size,omitempty"`
	// ModifiedTime is when the file was last modified, RFC 3339 UTC.
	ModifiedTime string `json:"modifiedTime,omitempty"`
	// WebViewLink is the Google Drive browser URL to view or edit the file.
	WebViewLink string `json:"webViewLink,omitempty"`
	// Parents are the parent folder IDs containing this file.
	Parents []string `json:"parents,omitempty"`
	// Owners are the email addresses of the file's Drive owners.
	Owners []string `json:"owners,omitempty"`
}

// googleDriveListFilesIn filters and paginates files in the caller's Google Drive.
type googleDriveListFilesIn struct {
	// Q is an optional Google Drive query expression, e.g. "name contains 'proposal'".
	Q string `json:"q"`
	// FolderID restricts results to direct children of the given Drive folder ID.
	FolderID string `json:"folderId"`
	// PageSize caps how many files are returned per page (1-100, default 25).
	PageSize int `json:"pageSize"`
	// PageToken continues listing from the previous response's nextPageToken.
	PageToken string `json:"pageToken"`
	// IncludeSharedDrives includes items from Shared Drives in addition to My Drive when true.
	IncludeSharedDrives bool `json:"includeSharedDrives"`
}

// googleDriveListFilesOut is one page of files from the caller's Google Drive.
type googleDriveListFilesOut struct {
	// Files are the matching Drive files and folders. Never null.
	Files []googleDriveFile `json:"files"`
	// NextPageToken continues this listing; empty when there are no more pages.
	NextPageToken string `json:"nextPageToken,omitempty"`
}

// googleDriveGetFileIn addresses one Google Drive file by ID.
type googleDriveGetFileIn struct {
	// ID is the Google Drive file ID from the :id path parameter.
	ID string `json:"id"`
	// IncludeContent exports or downloads readable text content alongside metadata
	// when true (Google Docs as text/plain, Sheets as text/csv, Slides as text/plain,
	// and plain text/JSON/Markdown/XML files capped at 256 KiB).
	IncludeContent bool `json:"includeContent"`
}

// googleDriveFileDetailOut returns metadata and optionally text content for one Drive file.
type googleDriveFileDetailOut struct {
	// File is the Drive file's metadata.
	File googleDriveFile `json:"file"`
	// Content is the exported or downloaded UTF-8 text content when includeContent is true.
	Content string `json:"content,omitempty"`
	// ContentMimeType is the MIME type of the returned content (e.g. text/plain or text/csv).
	ContentMimeType string `json:"contentMimeType,omitempty"`
	// Truncated is true when content exceeded the 256 KiB read limit and was capped.
	Truncated bool `json:"truncated,omitempty"`
}

// googleDriveUploadFileIn creates or updates a file in the caller's Google Drive.
type googleDriveUploadFileIn struct {
	// FileID optionally names an existing Drive file ID to update in place; when empty, creates a new file.
	FileID string `json:"fileId,omitempty" url:"-"`
	// Name is the file name in Google Drive (required when creating a new file).
	Name string `json:"name" url:"-"`
	// MimeType is the file's MIME type (defaults to text/plain for text content or application/octet-stream for base64).
	MimeType string `json:"mimeType,omitempty" url:"-"`
	// ParentID is an optional destination folder ID when creating a new file.
	ParentID string `json:"parentId,omitempty" url:"-"`
	// Content is plain UTF-8 file content (used when contentBase64 is omitted).
	Content string `json:"content,omitempty" url:"-"`
	// ContentBase64 is base64-encoded binary file content (takes precedence over content; max 10 MiB decoded).
	ContentBase64 string `json:"contentBase64,omitempty" url:"-"`
}

// googleDriveCreateFolderIn creates a new folder in the caller's Google Drive.
type googleDriveCreateFolderIn struct {
	// Name is the folder name to create (required).
	Name string `json:"name" url:"-"`
	// ParentID is an optional parent folder ID.
	ParentID string `json:"parentId,omitempty" url:"-"`
}

// googleDriveShareFileIn grants a Drive permission on a file or folder.
type googleDriveShareFileIn struct {
	// ID is the Google Drive file or folder ID from the :id path parameter.
	ID string `json:"id"`
	// Email is the recipient email address (required when type is "user" or "group").
	Email string `json:"email,omitempty" url:"-"`
	// Domain is the workspace domain name (required when type is "domain").
	Domain string `json:"domain,omitempty" url:"-"`
	// Role is the Drive permission role: "reader" (default), "commenter", or "writer".
	Role string `json:"role,omitempty" url:"-"`
	// Type is the grantee type: "user" (default when email is given), "group", "domain", or "anyone".
	Type string `json:"type,omitempty" url:"-"`
}

// googleDriveShareOut confirms the permission created on a Drive file or folder.
type googleDriveShareOut struct {
	// FileID is the Drive file or folder ID that was shared.
	FileID string `json:"fileId"`
	// PermissionID is Google Drive's identifier for the created permission.
	PermissionID string `json:"permissionId"`
	// Type is the permission grantee type ("user", "group", "domain", or "anyone").
	Type string `json:"type"`
	// Role is the granted permission role ("reader", "commenter", or "writer").
	Role string `json:"role"`
	// Email is the granted email address when type is "user" or "group".
	Email string `json:"email,omitempty"`
	// Domain is the granted domain when type is "domain".
	Domain string `json:"domain,omitempty"`
}

// ── Drive API decode shapes ──────────────────────────────────────────────────

type driveFilePayload struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         string   `json:"size"`
	ModifiedTime string   `json:"modifiedTime"`
	WebViewLink  string   `json:"webViewLink"`
	Parents      []string `json:"parents"`
	Owners       []struct {
		EmailAddress string `json:"emailAddress"`
	} `json:"owners"`
}

func (p driveFilePayload) toFile() googleDriveFile {
	size, _ := strconv.ParseInt(strings.TrimSpace(p.Size), 10, 64)
	var owners []string
	for _, o := range p.Owners {
		if e := strings.TrimSpace(o.EmailAddress); e != "" {
			owners = append(owners, e)
		}
	}
	return googleDriveFile{
		ID:           p.ID,
		Name:         p.Name,
		MimeType:     p.MimeType,
		Size:         size,
		ModifiedTime: p.ModifiedTime,
		WebViewLink:  p.WebViewLink,
		Parents:      p.Parents,
		Owners:       owners,
	}
}

// ── handlers ─────────────────────────────────────────────────────────────────

// googleDriveListFiles lists or searches files in the signed-in caller's own
// Google Drive. Supports optional Drive query expressions, parent folder scoping,
// pagination, and Shared Drives.
//
// Example: {"q":"name contains 'Q4'","pageSize":20,"includeSharedDrives":true}
// Response: {"files":[{"id":"1a2b3c","name":"Q4 Plan","mimeType":"application/vnd.google-apps.document","modifiedTime":"2026-12-01T12:00:00Z","webViewLink":"https://docs.google.com/document/d/1a2b3c/edit"}],"nextPageToken":""}
func (o ops) googleDriveListFiles(ctx context.Context, in *googleDriveListFilesIn) (*googleDriveListFilesOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = googleDriveDefaultPageSize
	}
	if pageSize > googleDriveMaxPageSize {
		pageSize = googleDriveMaxPageSize
	}
	folderID := strings.TrimSpace(in.FolderID)
	if folderID != "" && !validGoogleID(folderID) {
		return nil, zip.ErrBadRequest("google drive: invalid folderId")
	}
	q := strings.TrimSpace(in.Q)
	var clauses []string
	if folderID != "" {
		clauses = append(clauses, fmt.Sprintf("'%s' in parents", folderID))
	}
	if q != "" {
		clauses = append(clauses, fmt.Sprintf("(%s)", q))
	}
	if !strings.Contains(strings.ToLower(q), "trashed") {
		clauses = append(clauses, "trashed = false")
	}

	params := url.Values{
		"fields":            {"nextPageToken,files(id,name,mimeType,size,modifiedTime,webViewLink,parents,owners(emailAddress))"},
		"pageSize":          {strconv.Itoa(pageSize)},
		"supportsAllDrives": {"true"},
		"q":                 {strings.Join(clauses, " and ")},
	}
	if in.IncludeSharedDrives {
		params.Set("includeItemsFromAllDrives", "true")
	}
	if pt := strings.TrimSpace(in.PageToken); pt != "" {
		params.Set("pageToken", pt)
	}

	endpoint := strings.TrimRight(googleUserDriveAPIBase, "/") + "/files?" + params.Encode()
	var out googleDriveListFilesOut
	out.Files = []googleDriveFile{}
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleDriveRead, "Google Drive read", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodGet, endpoint, tok, "", nil, 4<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("google drive", "list files", status, raw)
		}
		var resp struct {
			Files         []driveFilePayload `json:"files"`
			NextPageToken string             `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive list files: decode failed")
		}
		files := make([]googleDriveFile, 0, len(resp.Files))
		for _, f := range resp.Files {
			files = append(files, f.toFile())
		}
		out.Files = files
		out.NextPageToken = resp.NextPageToken
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// googleDriveGetFile retrieves metadata for one file in the caller's Google Drive
// and optionally exports or downloads its text content (Google Docs as text/plain,
// Sheets as text/csv, Slides as text/plain, and text-based files capped at 256 KiB).
//
// Example: {"id":"1a2b3c","includeContent":true}
// Response: {"file":{"id":"1a2b3c","name":"Q4 Plan","mimeType":"application/vnd.google-apps.document","modifiedTime":"2026-12-01T12:00:00Z"},"content":"Q4 objectives...","contentMimeType":"text/plain"}
func (o ops) googleDriveGetFile(ctx context.Context, in *googleDriveGetFileIn) (*googleDriveFileDetailOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	fileID := strings.TrimSpace(in.ID)
	if !validGoogleID(fileID) {
		return nil, zip.ErrBadRequest("google drive: valid file id is required")
	}

	base := strings.TrimRight(googleUserDriveAPIBase, "/")
	metaURL := fmt.Sprintf("%s/files/%s?fields=id,name,mimeType,size,modifiedTime,webViewLink,parents,owners(emailAddress)&supportsAllDrives=true",
		base, url.PathEscape(fileID))

	var out googleDriveFileDetailOut
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleDriveRead, "Google Drive read", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodGet, metaURL, tok, "", nil, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("google drive", "get file", status, raw)
		}
		var meta driveFilePayload
		if err := json.Unmarshal(raw, &meta); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive get file: decode failed")
		}
		out.File = meta.toFile()
		if !in.IncludeContent {
			return status, nil
		}

		var contentURL, contentMime string
		switch out.File.MimeType {
		case googleDocMimeType:
			contentMime = "text/plain"
			contentURL = fmt.Sprintf("%s/files/%s/export?mimeType=%s", base, url.PathEscape(fileID), url.QueryEscape(contentMime))
		case googleSheetMimeType:
			contentMime = "text/csv"
			contentURL = fmt.Sprintf("%s/files/%s/export?mimeType=%s", base, url.PathEscape(fileID), url.QueryEscape(contentMime))
		case googlePresentationMimeType:
			contentMime = "text/plain"
			contentURL = fmt.Sprintf("%s/files/%s/export?mimeType=%s", base, url.PathEscape(fileID), url.QueryEscape(contentMime))
		default:
			if isReadableDriveTextMime(out.File.MimeType) {
				contentMime = out.File.MimeType
				contentURL = fmt.Sprintf("%s/files/%s?alt=media&supportsAllDrives=true", base, url.PathEscape(fileID))
			}
		}
		if contentURL == "" {
			return status, nil
		}
		cStatus, cRaw, cErr := googleWorkspaceDo(ctx, http.MethodGet, contentURL, tok, "", nil, googleDriveMaxReadBytes+1)
		if cErr != nil {
			return cStatus, cErr
		}
		if cStatus != http.StatusOK {
			return cStatus, mapGoogleAPIError("google drive", "read file content", cStatus, cRaw)
		}
		if len(cRaw) > googleDriveMaxReadBytes {
			cRaw = cRaw[:googleDriveMaxReadBytes]
			out.Truncated = true
		}
		out.Content = string(cRaw)
		out.ContentMimeType = contentMime
		return cStatus, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func isReadableDriveTextMime(mt string) bool {
	mt = strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0]))
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript",
		"application/x-javascript", "application/yaml", "application/x-yaml",
		"application/markdown", "application/csv", "application/sql":
		return true
	}
	return strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml")
}

// googleDriveUploadFile uploads a new file or updates an existing file (when
// fileId is provided) in the signed-in caller's Google Drive using multipart
// upload. Accepts either plain UTF-8 text (`content`) or base64 binary
// (`contentBase64`).
//
// Example: {"name":"notes.md","mimeType":"text/markdown","content":"# Meeting Notes\nAction items..."}
// Response: {"id":"1a2b3c","name":"notes.md","mimeType":"text/markdown","size":33,"webViewLink":"https://drive.google.com/file/d/1a2b3c/view"}
func (o ops) googleDriveUploadFile(ctx context.Context, in *googleDriveUploadFileIn) (*googleDriveFile, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	fileID := strings.TrimSpace(in.FileID)
	name := strings.TrimSpace(in.Name)
	parentID := strings.TrimSpace(in.ParentID)
	if fileID != "" && !validGoogleID(fileID) {
		return nil, zip.ErrBadRequest("google drive: invalid fileId")
	}
	if fileID == "" && name == "" {
		return nil, zip.ErrBadRequest("google drive: name is required when creating a file")
	}
	if parentID != "" && !validGoogleID(parentID) {
		return nil, zip.ErrBadRequest("google drive: invalid parentId")
	}

	var data []byte
	mimeType := strings.TrimSpace(in.MimeType)
	switch {
	case in.ContentBase64 != "":
		decoded, decErr := base64.StdEncoding.DecodeString(in.ContentBase64)
		if decErr != nil {
			decoded, decErr = base64.RawStdEncoding.DecodeString(in.ContentBase64)
			if decErr != nil {
				return nil, zip.ErrBadRequest("google drive: invalid contentBase64")
			}
		}
		data = decoded
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
	case in.Content != "":
		data = []byte(in.Content)
		if mimeType == "" {
			mimeType = "text/plain"
		}
	default:
		return nil, zip.ErrBadRequest("google drive: content or contentBase64 is required")
	}
	if len(data) > googleDriveMaxUploadBytes {
		return nil, zip.ErrBadRequest("google drive: file content exceeds 10 MiB limit")
	}

	meta := map[string]any{}
	if name != "" {
		meta["name"] = name
	}
	if mimeType != "" {
		meta["mimeType"] = mimeType
	}
	if fileID == "" && parentID != "" {
		meta["parents"] = []string{parentID}
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode metadata: %v", err)
	}

	uploadBase := strings.TrimRight(googleUserDriveUploadAPIBase, "/")
	method := http.MethodPost
	endpoint := uploadBase + "/files?uploadType=multipart&fields=id,name,mimeType,size,modifiedTime,webViewLink,parents&supportsAllDrives=true"
	if fileID != "" {
		method = http.MethodPatch
		endpoint = fmt.Sprintf("%s/files/%s?uploadType=multipart&fields=id,name,mimeType,size,modifiedTime,webViewLink,parents&supportsAllDrives=true",
			uploadBase, url.PathEscape(fileID))
	}

	var out googleDriveFile
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleDriveWrite, "Google Drive write", func(tok, _ string) (int, error) {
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

		status, raw, reqErr := googleWorkspaceDo(ctx, method, endpoint, tok, "multipart/related; boundary="+mw.Boundary(), &buf, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("google drive", "upload file", status, raw)
		}
		var resp driveFilePayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive upload file: decode failed")
		}
		out = resp.toFile()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_drive.upload", "google_drive_file", out.ID, map[string]any{
		"name":     out.Name,
		"mimeType": out.MimeType,
		"update":   fileID != "",
	})
	return &out, nil
}

// googleDriveCreateFolder creates a folder in the signed-in caller's Google
// Drive, optionally inside a parent folder.
//
// Example: {"name":"Board Materials","parentId":"root"}
// Response: {"id":"1f2o3l","name":"Board Materials","mimeType":"application/vnd.google-apps.folder","webViewLink":"https://drive.google.com/drive/folders/1f2o3l"}
func (o ops) googleDriveCreateFolder(ctx context.Context, in *googleDriveCreateFolderIn) (*googleDriveFile, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("google drive: folder name is required")
	}
	parentID := strings.TrimSpace(in.ParentID)
	if parentID != "" && !validGoogleID(parentID) {
		return nil, zip.ErrBadRequest("google drive: invalid parentId")
	}
	meta := map[string]any{
		"name":     name,
		"mimeType": googleFolderMimeType,
	}
	if parentID != "" {
		meta["parents"] = []string{parentID}
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode folder: %v", err)
	}
	endpoint := strings.TrimRight(googleUserDriveAPIBase, "/") + "/files?fields=id,name,mimeType,modifiedTime,webViewLink,parents&supportsAllDrives=true"

	var out googleDriveFile
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleDriveWrite, "Google Drive write", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("google drive", "create folder", status, raw)
		}
		var resp driveFilePayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive create folder: decode failed")
		}
		out = resp.toFile()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_drive.create_folder", "google_drive_folder", out.ID, map[string]any{
		"name": out.Name,
	})
	return &out, nil
}

// googleDriveShareFile grants access to a file or folder in the signed-in
// caller's Google Drive by email, domain, or anyone-with-link.
//
// Example: {"id":"1a2b3c","email":"partner@example.com","role":"reader","type":"user"}
// Response: {"fileId":"1a2b3c","permissionId":"perm-1","type":"user","role":"reader","email":"partner@example.com"}
func (o ops) googleDriveShareFile(ctx context.Context, in *googleDriveShareFileIn) (*googleDriveShareOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	fileID := strings.TrimSpace(in.ID)
	if !validGoogleID(fileID) {
		return nil, zip.ErrBadRequest("google drive: valid file id is required")
	}
	role := strings.ToLower(strings.TrimSpace(in.Role))
	if role == "" {
		role = "reader"
	}
	switch role {
	case "reader", "commenter", "writer":
	default:
		return nil, zip.ErrBadRequest("google drive: role must be reader, commenter, or writer")
	}
	email := strings.TrimSpace(in.Email)
	domain := strings.TrimSpace(in.Domain)
	permType := strings.ToLower(strings.TrimSpace(in.Type))
	if permType == "" {
		switch {
		case email != "":
			permType = "user"
		case domain != "":
			permType = "domain"
		default:
			permType = "anyone"
		}
	}
	perm := map[string]any{"role": role, "type": permType}
	switch permType {
	case "user", "group":
		a, parseErr := mail.ParseAddress(email)
		if parseErr != nil || strings.Count(a.Address, "@") != 1 {
			return nil, zip.ErrBadRequest("google drive: a valid email is required for user or group sharing")
		}
		perm["emailAddress"] = a.Address
		email = a.Address
	case "domain":
		if domain == "" || strings.ContainsAny(domain, " \t\r\n/") {
			return nil, zip.ErrBadRequest("google drive: a valid domain is required for domain sharing")
		}
		perm["domain"] = domain
	case "anyone":
	default:
		return nil, zip.ErrBadRequest("google drive: type must be user, group, domain, or anyone")
	}
	payload, err := json.Marshal(perm)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode permission: %v", err)
	}
	endpoint := fmt.Sprintf("%s/files/%s/permissions?supportsAllDrives=true&fields=id,type,role,emailAddress,domain",
		strings.TrimRight(googleUserDriveAPIBase, "/"), url.PathEscape(fileID))

	var out googleDriveShareOut
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleDriveWrite, "Google Drive share", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("google drive", "share file", status, raw)
		}
		var resp struct {
			ID           string `json:"id"`
			Type         string `json:"type"`
			Role         string `json:"role"`
			EmailAddress string `json:"emailAddress"`
			Domain       string `json:"domain"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive share file: decode failed")
		}
		out = googleDriveShareOut{
			FileID:       fileID,
			PermissionID: resp.ID,
			Type:         resp.Type,
			Role:         resp.Role,
			Email:        resp.EmailAddress,
			Domain:       resp.Domain,
		}
		if out.Type == "" {
			out.Type = permType
		}
		if out.Role == "" {
			out.Role = role
		}
		if out.Email == "" && (permType == "user" || permType == "group") {
			out.Email = email
		}
		if out.Domain == "" && permType == "domain" {
			out.Domain = domain
		}
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_drive.share", "google_drive_file", fileID, map[string]any{
		"permissionId": out.PermissionID,
		"type":         out.Type,
		"role":         out.Role,
		"email":        out.Email,
		"domain":       out.Domain,
	})
	return &out, nil
}

// ── Shared Drive provisioning & folder-tree sync client (exported for sibling apps) ──

// GoogleDriveItem describes a file or folder in Google Drive, optionally carrying
// its relative FolderPath within a synced root folder (e.g. "00_Executive_Deck/00_Deck.pdf").
type GoogleDriveItem struct {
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

// GoogleDriveProvisionResult is the result of provisioning a Shared Drive (or its
// fallback named Drive folder when Workspace Shared Drive creation is unavailable).
type GoogleDriveProvisionResult struct {
	DriveID       string `json:"driveId,omitempty"`
	FolderID      string `json:"folderId"`
	WebViewLink   string `json:"webViewLink"`
	IsSharedDrive bool   `json:"isSharedDrive"`
}

// GoogleDriveClient performs authenticated Google Drive v3 operations including
// Shared Drive provisioning, recursive folder-tree traversal, binary download /
// Google Workspace PDF export, and folder-preserving file upload.
type GoogleDriveClient struct {
	apiBase       string
	uploadAPIBase string
	httpClient    *http.Client
	runWithToken  func(ctx context.Context, write bool, capability string, fn func(tok string) (int, error)) error
}

// NewGoogleDriveClient creates a GoogleDriveClient with explicit endpoints and bearer
// token (useful for direct API callers and httptest.Server tests).
func NewGoogleDriveClient(apiBase, uploadAPIBase, token string, httpClient *http.Client) *GoogleDriveClient {
	if apiBase == "" {
		apiBase = googleUserDriveAPIBase
	}
	if uploadAPIBase == "" {
		uploadAPIBase = googleUserDriveUploadAPIBase
	}
	if httpClient == nil {
		httpClient = googleHTTP
	}
	return &GoogleDriveClient{
		apiBase:       strings.TrimRight(apiBase, "/"),
		uploadAPIBase: strings.TrimRight(uploadAPIBase, "/"),
		httpClient:    httpClient,
		runWithToken: func(_ context.Context, _ bool, _ string, fn func(tok string) (int, error)) error {
			_, err := fn(token)
			return err
		},
	}
}

// NewGoogleDriveClientForUser creates a GoogleDriveClient backed by the caller's
// KMS-sealed personal Google Workspace OAuth connection (rotating expiring tokens
// automatically), falling back to the org's "google" connector token if no personal
// connection is present.
func NewGoogleDriveClientForUser(org, user string) *GoogleDriveClient {
	return &GoogleDriveClient{
		apiBase:       strings.TrimRight(googleUserDriveAPIBase, "/"),
		uploadAPIBase: strings.TrimRight(googleUserDriveUploadAPIBase, "/"),
		httpClient:    googleHTTP,
		runWithToken: func(ctx context.Context, write bool, capability string, fn func(tok string) (int, error)) error {
			s := mounted
			if s == nil {
				return zip.Errorf(http.StatusServiceUnavailable, "google drive: provider subsystem is not mounted")
			}
			scopeCheck := hasGoogleDriveRead
			if write {
				scopeCheck = hasGoogleDriveWrite
			}
			// Prefer the signed-in user's personal Google Workspace OAuth connection.
			if validUser(user) {
				if _, found, err := s.State.store.Get(ctx, org, user, googleUserID, defaultLabel); err == nil && found {
					return withGoogleUserToken(ctx, s, org, user, scopeCheck, capability, func(tok, _ string) (int, error) {
						return fn(tok)
					})
				}
			}
			// Fallback to org-level Google connector token when present.
			if tok, err := tokenFor(s, ctx, org, "google", accessSecret); err == nil && len(tok) > 0 {
				_, callErr := fn(string(tok))
				return callErr
			}
			return zip.Errorf(http.StatusForbidden,
				"Google account is not connected; connect Google via POST /v1/provider/google/user/connect")
		},
	}
}

func (c *GoogleDriveClient) do(ctx context.Context, method, endpoint, tok, contentType string, body io.Reader, maxRead int64) (int, []byte, error) {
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
		hc = googleHTTP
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

func newDriveRequestUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ProvisionSharedDrive creates a dedicated Google Shared Drive via
// POST /drive/v3/drives?requestId=<uuid>. If the caller's Google account lacks
// Workspace Shared Drive creation permission (HTTP 403), it falls back cleanly to
// creating a named Drive folder in My Drive.
func (c *GoogleDriveClient) ProvisionSharedDrive(ctx context.Context, name string) (*GoogleDriveProvisionResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, zip.ErrBadRequest("google drive: drive name is required")
	}
	reqID, err := newDriveRequestUUID()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: generate requestId: %v", err)
	}
	payload, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode drive request: %v", err)
	}
	endpoint := c.apiBase + "/drives?requestId=" + url.QueryEscape(reqID)

	var out GoogleDriveProvisionResult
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
			return status, mapGoogleAPIError("google drive", "create shared drive", status, raw)
		}
		var resp struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || resp.ID == "" {
			return status, zip.Errorf(http.StatusBadGateway, "google drive create shared drive: decode failed")
		}
		out = GoogleDriveProvisionResult{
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
	return &GoogleDriveProvisionResult{
		DriveID:       "",
		FolderID:      folder.ID,
		WebViewLink:   link,
		IsSharedDrive: false,
	}, nil
}

// CreateFolder creates a folder in Google Drive (My Drive or inside a Shared Drive).
func (c *GoogleDriveClient) CreateFolder(ctx context.Context, name, parentID string) (*GoogleDriveItem, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, zip.ErrBadRequest("google drive: folder name is required")
	}
	parentID = strings.TrimSpace(parentID)
	if parentID != "" && !validGoogleID(parentID) {
		return nil, zip.ErrBadRequest("google drive: invalid parentId")
	}
	meta := map[string]any{
		"name":     name,
		"mimeType": googleFolderMimeType,
	}
	if parentID != "" {
		meta["parents"] = []string{parentID}
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google drive: encode folder: %v", err)
	}
	endpoint := c.apiBase + "/files?fields=id,name,mimeType,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true"
	var out GoogleDriveItem
	err = c.runWithToken(ctx, true, "Google Drive write", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("google drive", "create folder", status, raw)
		}
		var resp driveItemPayload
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

func (p driveItemPayload) toItem() GoogleDriveItem {
	size, _ := strconv.ParseInt(strings.TrimSpace(p.Size), 10, 64)
	return GoogleDriveItem{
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
func (c *GoogleDriveClient) GetFolderMeta(ctx context.Context, folderID string) (*GoogleDriveItem, error) {
	folderID = strings.TrimSpace(folderID)
	if !validGoogleID(folderID) {
		return nil, zip.ErrBadRequest("google drive: valid folder id is required")
	}
	endpoint := fmt.Sprintf("%s/files/%s?fields=id,name,mimeType,size,modifiedTime,webViewLink,parents,driveId&supportsAllDrives=true",
		c.apiBase, url.PathEscape(folderID))
	var out GoogleDriveItem
	err := c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
		status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("google drive", "get folder", status, raw)
		}
		var resp driveItemPayload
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

// ListFolderTree recursively lists all non-folder files under rootFolderID (including
// Shared Drives via supportsAllDrives=true&includeItemsFromAllDrives=true), populating
// each item's FolderPath relative to rootFolderID (e.g. "00_Executive_Deck/00_Deck.pdf").
func (c *GoogleDriveClient) ListFolderTree(ctx context.Context, rootFolderID, driveID string) ([]GoogleDriveItem, error) {
	rootFolderID = strings.TrimSpace(rootFolderID)
	if !validGoogleID(rootFolderID) {
		return nil, zip.ErrBadRequest("google drive: valid root folder id is required")
	}
	driveID = strings.TrimSpace(driveID)
	if driveID != "" && !validGoogleID(driveID) {
		return nil, zip.ErrBadRequest("google drive: invalid driveId")
	}

	var result []GoogleDriveItem
	visited := map[string]bool{}

	var walk func(folderID, prefix string, depth int) error
	walk = func(folderID, prefix string, depth int) error {
		if depth > googleDriveMaxTreeDepth || visited[folderID] {
			return nil
		}
		visited[folderID] = true

		children, err := c.listChildren(ctx, folderID, driveID)
		if err != nil {
			return err
		}
		for _, item := range children {
			cleanName := sanitizeDriveSegment(item.Name)
			relPath := cleanName
			if prefix != "" {
				relPath = prefix + "/" + cleanName
			}
			if item.MimeType == googleFolderMimeType {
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

func (c *GoogleDriveClient) listChildren(ctx context.Context, folderID, driveID string) ([]GoogleDriveItem, error) {
	var all []GoogleDriveItem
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
		var page []GoogleDriveItem
		var next string
		err := c.runWithToken(ctx, false, "Google Drive read", func(tok string) (int, error) {
			status, raw, reqErr := c.do(ctx, http.MethodGet, endpoint, tok, "", nil, 4<<20)
			if reqErr != nil {
				return status, reqErr
			}
			if status != http.StatusOK {
				return status, mapGoogleAPIError("google drive", "list folder tree", status, raw)
			}
			var resp struct {
				Files         []driveItemPayload `json:"files"`
				NextPageToken string             `json:"nextPageToken"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return status, zip.Errorf(http.StatusBadGateway, "google drive list folder tree: decode failed")
			}
			page = make([]GoogleDriveItem, 0, len(resp.Files))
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

// IsGoogleWorkspaceDoc reports whether mimeType is a native Google Workspace file
// (Docs, Slides, Sheets, Drawing) that must be exported rather than downloaded raw.
func IsGoogleWorkspaceDoc(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case googleDocMimeType, googleSheetMimeType, googlePresentationMimeType, googleDrawingMimeType:
		return true
	default:
		return false
	}
}

// DownloadOrExportPDF downloads a binary Drive file via alt=media or exports a native
// Google Docs/Slides/Sheets/Drawing document as application/pdf.
func (c *GoogleDriveClient) DownloadOrExportPDF(ctx context.Context, item GoogleDriveItem, maxBytes int64) (data []byte, contentType string, filename string, err error) {
	if !validGoogleID(item.ID) {
		return nil, "", "", zip.ErrBadRequest("google drive: valid file id is required")
	}
	if maxBytes <= 0 || maxBytes > googleDriveSyncMaxBytes {
		maxBytes = googleDriveSyncMaxBytes
	}

	var endpoint string
	if IsGoogleWorkspaceDoc(item.MimeType) {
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
			return status, mapGoogleAPIError("google drive", "download file", status, raw)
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

// EnsureFolderPath ensures a slash-separated relative directory path exists under
// rootFolderID, reusing existing matching child folders and creating missing ones.
func (c *GoogleDriveClient) EnsureFolderPath(ctx context.Context, rootFolderID, driveID, relDir string) (string, error) {
	cur := strings.TrimSpace(rootFolderID)
	if !validGoogleID(cur) {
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

func (c *GoogleDriveClient) findChildFolder(ctx context.Context, parentID, driveID, name string) (string, error) {
	escaped := strings.ReplaceAll(name, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	params := url.Values{
		"fields":                    {"files(id,name,mimeType)"},
		"pageSize":                  {"10"},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
		"q":                         {fmt.Sprintf("'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false", parentID, escaped, googleFolderMimeType)},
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
			return status, mapGoogleAPIError("google drive", "find folder", status, raw)
		}
		var resp struct {
			Files []driveItemPayload `json:"files"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google drive find folder: decode failed")
		}
		for _, f := range resp.Files {
			if f.Name == name && f.MimeType == googleFolderMimeType {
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

// UploadFile uploads a new file (fileID == "") or updates an existing file in Google
// Drive via multipart upload with supportsAllDrives=true.
func (c *GoogleDriveClient) UploadFile(ctx context.Context, parentID, fileID, name, mimeType string, data []byte) (*GoogleDriveItem, error) {
	fileID = strings.TrimSpace(fileID)
	name = strings.TrimSpace(name)
	parentID = strings.TrimSpace(parentID)
	if fileID != "" && !validGoogleID(fileID) {
		return nil, zip.ErrBadRequest("google drive: invalid fileId")
	}
	if fileID == "" && name == "" {
		return nil, zip.ErrBadRequest("google drive: name is required when uploading a file")
	}
	if parentID != "" && !validGoogleID(parentID) {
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

	var out GoogleDriveItem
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
			return status, mapGoogleAPIError("google drive", "upload file", status, raw)
		}
		var resp driveItemPayload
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

func sanitizeDriveSegment(name string) string {
	s := strings.TrimSpace(name)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	if s == "" || s == "." || s == ".." {
		return "untitled"
	}
	return s
}
