package dataroom

// drive.go implements native Google Shared Drive provisioning, linking, and
// bidirectional folder-preserving file sync for Hanzo data rooms.
//
// Each dataroom may be linked to a dedicated Google Shared Drive (with automatic
// fallback to a named Drive folder when the caller's Google account lacks Workspace
// Shared Drive creation permission) or to an existing Drive folder/Shared Drive.
// Sync pulls remote folders and files into object storage + dataroom memberships (auto-exporting
// Google Docs/Slides/Sheets to PDF) and pushes local-only dataroom files up to Drive,
// preserving folder hierarchies in both directions.
//
// All database reads/writes run in short transactions and never hold a tenant SQLite
// connection open across Google Drive HTTP calls or object-storage I/O.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"strings"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk/gdrive"
	"zap-proto.io/zip"
)

// driveClient is the Google Drive v3 client surface used by dataroom sync.
// *gdrive.Client satisfies it directly.
type driveClient interface {
	ProvisionSharedDrive(ctx context.Context, name string) (*gdrive.ProvisionResult, error)
	GetFolderMeta(ctx context.Context, folderID string) (*gdrive.Item, error)
	ListFolderTree(ctx context.Context, rootFolderID, driveID string) ([]gdrive.Item, error)
	DownloadOrExportPDF(ctx context.Context, item gdrive.Item, maxBytes int64) (data []byte, contentType string, filename string, err error)
	EnsureFolderPath(ctx context.Context, rootFolderID, driveID, relDir string) (string, error)
	UploadFile(ctx context.Context, parentID, fileID, name, mimeType string, data []byte) (*gdrive.Item, error)
}

type driveFactoryFunc func(ctx context.Context, org, user string) driveClient

func defaultDriveFactory(_ context.Context, org, user string) driveClient {
	return gdrive.NewClientForUser(org, user)
}

func (o ops) driveFor(ctx context.Context, org string) driveClient {
	if o.s.State.driveFactory != nil {
		return o.s.State.driveFactory(ctx, org, actor(ctx))
	}
	return defaultDriveFactory(ctx, org, actor(ctx))
}

// ── wire types ────────────────────────────────────────────────────────────────

// dataroomDriveLinkIn links a data room to a new Google Shared Drive or an existing
// Google Drive folder / Shared Drive.
type dataroomDriveLinkIn struct {
	goja.SizedIn
	// DriveId optionally links an existing Google Shared Drive ID instead of provisioning a new one.
	DriveId string `json:"driveId,omitempty" url:"-"`
	// FolderId optionally links an existing Google Drive folder ID instead of provisioning a new Shared Drive.
	FolderId string `json:"folderId,omitempty" url:"-"`
	// ID is the data room ID from the URL path.
	ID string `json:"id"`
	// Name optionally overrides the name of a newly provisioned Shared Drive or folder (defaults to the data room's name).
	Name string `json:"name,omitempty" url:"-"`
	// SyncMode controls sync direction: "bidirectional" (default), "pull", or "push".
	SyncMode string `json:"syncMode,omitempty" url:"-"`
}

// UnmarshalJSON records the raw body size for 413 checks before decoding fields.
func (in *dataroomDriveLinkIn) UnmarshalJSON(b []byte) error {
	type body dataroomDriveLinkIn
	var v body
	in.Fill(maxBody, b, &v)
	v.SizedIn = in.SizedIn
	*in = dataroomDriveLinkIn(v)
	return nil
}

// dataroomDriveLinkOut describes the Google Shared Drive or folder linked to a data room.
type dataroomDriveLinkOut struct {
	// DriveId is the Google Shared Drive ID when backed by a Shared Drive, empty for a My Drive folder fallback.
	DriveId string `json:"driveId"`
	// FolderId is the root Google Drive folder ID mirrored with the data room.
	FolderId string `json:"folderId"`
	// IsSharedDrive is true when a dedicated Workspace Shared Drive backs this room, false when backed by a Drive folder.
	IsSharedDrive bool `json:"isSharedDrive"`
	// MirroredFiles is how many existing data room files were pushed up to Drive during linking.
	MirroredFiles int `json:"mirroredFiles,omitempty"`
	// SyncMode is the active sync direction ("bidirectional", "pull", or "push").
	SyncMode string `json:"syncMode"`
	// WebViewLink is the Google Drive browser URL to view or manage the linked Shared Drive or folder.
	WebViewLink string `json:"webViewLink"`
}

// dataroomDriveSyncIn triggers a bidirectional (or one-way) folder/file sync for a linked data room.
type dataroomDriveSyncIn struct {
	goja.SizedIn
	// Direction optionally overrides the room's sync mode for this run ("bidirectional", "pull", or "push").
	Direction string `json:"direction,omitempty" url:"-"`
	// ID is the data room ID from the URL path.
	ID string `json:"id"`
}

// UnmarshalJSON records the raw body size for 413 checks before decoding fields.
func (in *dataroomDriveSyncIn) UnmarshalJSON(b []byte) error {
	type body dataroomDriveSyncIn
	var v body
	in.Fill(maxBody, b, &v)
	v.SizedIn = in.SizedIn
	*in = dataroomDriveSyncIn(v)
	return nil
}

// dataroomDriveSyncOut summarizes the files pulled from Drive, updated, pushed to Drive, and skipped.
type dataroomDriveSyncOut struct {
	// DataroomId is the synced data room ID.
	DataroomId string `json:"dataroomId"`
	// DriveId is the linked Google Shared Drive ID (empty when backed by a Drive folder).
	DriveId string `json:"driveId"`
	// FolderId is the linked root Google Drive folder ID.
	FolderId string `json:"folderId"`
	// LastSyncedAt is when the sync completed, in unix milliseconds.
	LastSyncedAt int64 `json:"lastSyncedAt"`
	// Pulled is how many new files were imported from Google Drive into the data room.
	Pulled int `json:"pulled"`
	// Pushed is how many local-only data room files were uploaded to Google Drive.
	Pushed int `json:"pushed"`
	// Skipped is how many unchanged Drive files were skipped idempotently.
	Skipped int `json:"skipped"`
	// Updated is how many previously synced Drive files were refreshed after remote modification.
	Updated int `json:"updated"`
	// WebViewLink is the Google Drive browser URL for the linked Shared Drive or folder.
	WebViewLink string `json:"webViewLink"`
}

// dataroomDriveStatusOut reports a data room's current Google Drive link and sync status.
type dataroomDriveStatusOut struct {
	// DataroomId is the data room ID.
	DataroomId string `json:"dataroomId"`
	// DriveId is the linked Google Shared Drive ID, when present.
	DriveId string `json:"driveId,omitempty"`
	// FolderId is the linked root Google Drive folder ID, when linked.
	FolderId string `json:"folderId,omitempty"`
	// IsSharedDrive is true when backed by a Workspace Shared Drive.
	IsSharedDrive bool `json:"isSharedDrive"`
	// LastSyncedAt is the last successful sync timestamp in unix milliseconds, null if never synced.
	LastSyncedAt *int64 `json:"lastSyncedAt,omitempty"`
	// Linked is true when the data room is linked to a Google Shared Drive or folder.
	Linked bool `json:"linked"`
	// SyncMode is the configured sync direction ("bidirectional", "pull", or "push").
	SyncMode string `json:"syncMode,omitempty"`
	// SyncedDocs is how many documents in this data room carry a linked Google Drive file ID.
	SyncedDocs int `json:"syncedDocs"`
	// TotalDocs is the total number of documents attached to this data room.
	TotalDocs int `json:"totalDocs"`
	// WebViewLink is the Google Drive URL for the linked Shared Drive or folder.
	WebViewLink string `json:"webViewLink,omitempty"`
}

// ── internal records ──────────────────────────────────────────────────────────

type roomDriveMeta struct {
	id          string
	name        string
	driveID     string
	folderID    string
	webViewLink string
	syncMode    string
	lastSynced  *int64
}

type localRoomDoc struct {
	docID       string
	name        string
	fileKey     string
	contentType string
	folderPath  string
	driveFileID string
}

func loadRoomDriveMeta(ctx context.Context, tx *sql.Tx, roomID string) (roomDriveMeta, bool, error) {
	var r roomDriveMeta
	var driveID, folderID, webLink, syncMode sql.NullString
	var lastSynced sql.NullInt64
	err := tx.QueryRowContext(ctx, `
SELECT id, name, drive_id, drive_folder_id, drive_web_view_link, drive_sync_mode, last_synced_at
  FROM dataroom
 WHERE id = $1`, roomID).Scan(&r.id, &r.name, &driveID, &folderID, &webLink, &syncMode, &lastSynced)
	if errors.Is(err, sql.ErrNoRows) {
		return roomDriveMeta{}, false, nil
	}
	if err != nil {
		return roomDriveMeta{}, false, err
	}
	r.driveID = driveID.String
	r.folderID = folderID.String
	r.webViewLink = webLink.String
	r.syncMode = syncMode.String
	r.lastSynced = ptrFromNullInt64(lastSynced)
	return r, true, nil
}

func normalizeSyncMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return "bidirectional", nil
	}
	switch m {
	case "bidirectional", "pull", "push":
		return m, nil
	default:
		return "", zip.ErrBadRequest("syncMode must be bidirectional, pull, or push")
	}
}

// ── typed ops ─────────────────────────────────────────────────────────────────

// LinkDataroomDrive provisions a dedicated Google Shared Drive for the data room
// (falling back cleanly to a named Drive folder if the account cannot create Shared
// Drives) or links an existing Drive folder/Shared Drive, mirrors any existing
// dataroom folders and files up to Drive, and returns the Drive link metadata.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) linkDataroomDrive(ctx context.Context, in *dataroomDriveLinkIn) (*dataroomDriveLinkOut, error) {
	org, err := change(ctx)
	if err != nil {
		return nil, err
	}
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if err := clean(in.ID, in.DriveId, in.FolderId, in.Name, in.SyncMode); err != nil {
		return nil, err
	}
	syncMode, err := normalizeSyncMode(in.SyncMode)
	if err != nil {
		return nil, err
	}

	var room roomDriveMeta
	var found bool
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) (e error) {
		room, found, e = loadRoomDriveMeta(ctx, tx, in.ID)
		return e
	}); err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("dataroom not found")
	}

	drv := o.driveFor(ctx, org)

	var driveID, folderID, webViewLink string
	var isSharedDrive bool

	reqDriveID := strings.TrimSpace(in.DriveId)
	reqFolderID := strings.TrimSpace(in.FolderId)
	if reqDriveID == "" && reqFolderID == "" {
		driveName := strings.TrimSpace(in.Name)
		if driveName == "" {
			driveName = room.name
		}
		res, err := drv.ProvisionSharedDrive(ctx, driveName)
		if err != nil {
			return nil, err
		}
		driveID = res.DriveID
		folderID = res.FolderID
		webViewLink = res.WebViewLink
		isSharedDrive = res.IsSharedDrive
	} else {
		driveID = reqDriveID
		folderID = reqFolderID
		if folderID == "" {
			folderID = driveID
		}
		meta, err := drv.GetFolderMeta(ctx, folderID)
		if err != nil {
			return nil, err
		}
		if driveID == "" && meta.DriveID != "" {
			driveID = meta.DriveID
		}
		webViewLink = meta.WebViewLink
		if webViewLink == "" {
			webViewLink = "https://drive.google.com/drive/folders/" + folderID
		}
		isSharedDrive = driveID != ""
	}

	now := millis()
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `
UPDATE dataroom
   SET drive_id = $1, drive_folder_id = $2, drive_web_view_link = $3,
       drive_sync_mode = $4, updated_at = $5
 WHERE id = $6`,
			nul(driveID), nul(folderID), nul(webViewLink), syncMode, now, room.id)
		if e != nil {
			return e
		}
		return record(ctx, tx, event{action: "drive.link", subject: room.id, detail: syncMode})
	}); err != nil {
		return nil, err
	}

	// Mirror existing local-only dataroom files up to Drive preserving folder paths.
	mirrored, err := o.pushLocalDocsToDrive(ctx, org, room.id, folderID, driveID, drv)
	if err != nil {
		return nil, err
	}
	if mirrored > 0 {
		syncedAt := millis()
		if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE dataroom SET last_synced_at = $1, updated_at = $2 WHERE id = $3`,
				syncedAt, syncedAt, room.id)
			return e
		}); err != nil {
			return nil, err
		}
	}

	return &dataroomDriveLinkOut{
		DriveId:       driveID,
		FolderId:      folderID,
		IsSharedDrive: isSharedDrive,
		MirroredFiles: mirrored,
		SyncMode:      syncMode,
		WebViewLink:   webViewLink,
	}, nil
}

// SyncDataroomDrive runs bidirectional folder-preserving sync between a data room
// and its linked Google Shared Drive or folder.
//
// Pulling lists the full remote Drive folder tree, auto-exports Google Docs, Slides,
// and Sheets to PDF, stores bytes in object storage, and records dataroom memberships
// with preserved folder paths (skipping unchanged files idempotently). Pushing uploads
// local-only dataroom files up to Drive inside their matching subfolders.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) syncDataroomDrive(ctx context.Context, in *dataroomDriveSyncIn) (*dataroomDriveSyncOut, error) {
	org, err := change(ctx)
	if err != nil {
		return nil, err
	}
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if err := clean(in.ID, in.Direction); err != nil {
		return nil, err
	}

	var room roomDriveMeta
	var found bool
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) (e error) {
		room, found, e = loadRoomDriveMeta(ctx, tx, in.ID)
		return e
	}); err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("dataroom not found")
	}
	if room.folderID == "" {
		return nil, zip.ErrBadRequest("dataroom is not linked to Google Drive")
	}

	dirRaw := strings.TrimSpace(in.Direction)
	if dirRaw == "" {
		dirRaw = room.syncMode
	}
	direction, err := normalizeSyncMode(dirRaw)
	if err != nil {
		return nil, err
	}

	drv := o.driveFor(ctx, org)
	out := &dataroomDriveSyncOut{
		DataroomId:  room.id,
		DriveId:     room.driveID,
		FolderId:    room.folderID,
		WebViewLink: room.webViewLink,
	}

	// Pull phase: Drive -> Dataroom.
	if direction == "bidirectional" || direction == "pull" {
		items, err := drv.ListFolderTree(ctx, room.folderID, room.driveID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			pulled, updated, skipped, err := o.syncOneDriveItem(ctx, org, room.id, item, drv)
			if err != nil {
				return nil, err
			}
			out.Pulled += pulled
			out.Updated += updated
			out.Skipped += skipped
		}
	}

	// Push phase: Dataroom -> Drive (local-only documents without drive_file_id).
	if direction == "bidirectional" || direction == "push" {
		pushed, err := o.pushLocalDocsToDrive(ctx, org, room.id, room.folderID, room.driveID, drv)
		if err != nil {
			return nil, err
		}
		out.Pushed += pushed
	}

	syncedAt := millis()
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE dataroom SET last_synced_at = $1, updated_at = $2 WHERE id = $3`,
			syncedAt, syncedAt, room.id); e != nil {
			return e
		}
		return record(ctx, tx, event{action: "drive.sync", subject: room.id, detail: direction})
	}); err != nil {
		return nil, err
	}
	out.LastSyncedAt = syncedAt
	return out, nil
}

// GetDataroomDrive returns the Google Drive link metadata, Shared Drive URL, and
// sync status for one data room.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) getDataroomDrive(ctx context.Context, in *dataroomRef) (*dataroomDriveStatusOut, error) {
	org, err := manage(ctx)
	if err != nil {
		return nil, err
	}
	var room roomDriveMeta
	var found bool
	var totalDocs, syncedDocs int
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		var e error
		room, found, e = loadRoomDriveMeta(ctx, tx, in.ID)
		if e != nil || !found {
			return e
		}
		if e = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dataroom_document WHERE dataroom_id = $1`, room.id).Scan(&totalDocs); e != nil {
			return e
		}
		return tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM dataroom_document dd
  JOIN document d ON d.id = dd.document_id
 WHERE dd.dataroom_id = $1 AND d.drive_file_id IS NOT NULL AND d.drive_file_id <> ''`, room.id).Scan(&syncedDocs)
	}); err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("dataroom not found")
	}
	return &dataroomDriveStatusOut{
		DataroomId:    room.id,
		DriveId:       room.driveID,
		FolderId:      room.folderID,
		IsSharedDrive: room.driveID != "",
		LastSyncedAt:  room.lastSynced,
		Linked:        room.folderID != "",
		SyncMode:      room.syncMode,
		SyncedDocs:    syncedDocs,
		TotalDocs:     totalDocs,
		WebViewLink:   room.webViewLink,
	}, nil
}

// ── sync helpers ──────────────────────────────────────────────────────────────

func (o ops) syncOneDriveItem(ctx context.Context, org, roomID string, item gdrive.Item, drv driveClient) (pulled, updated, skipped int, err error) {
	// Resolve existing synced document by Google Drive file ID.
	var existingDocID, existingModTime string
	var exists bool
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		var mod sql.NullString
		e := tx.QueryRowContext(ctx, `SELECT id, drive_modified_time FROM document WHERE drive_file_id = $1`, item.ID).
			Scan(&existingDocID, &mod)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		exists = true
		existingModTime = mod.String
		return nil
	}); err != nil {
		return 0, 0, 0, err
	}

	targetFolderPath := syncedFolderPath(item)

	// Unchanged file: skip download/export, ensure membership & folder_path stay current.
	if exists && item.ModifiedTime != "" && existingModTime == item.ModifiedTime {
		if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
			return upsertRoomMembership(ctx, tx, roomID, existingDocID, targetFolderPath)
		}); err != nil {
			return 0, 0, 0, err
		}
		return 0, 0, 1, nil
	}

	// Download binary or auto-export Google Docs/Slides/Sheets to PDF.
	data, contentType, filename, err := drv.DownloadOrExportPDF(ctx, item, maxUpload)
	if err != nil {
		return 0, 0, 0, err
	}
	if len(data) == 0 {
		// Skip empty remote files rather than storing zero-byte blobs.
		return 0, 0, 1, nil
	}
	if filename == "" {
		filename = "document"
	}
	if targetFolderPath == "" {
		targetFolderPath = cleanFolderPath(filename)
	} else {
		dir := path.Dir(targetFolderPath)
		if dir == "." || dir == "/" || dir == "" {
			targetFolderPath = cleanFolderPath(filename)
		} else {
			targetFolderPath = cleanFolderPath(dir + "/" + filename)
		}
	}

	fileKey, err := blobKey(org)
	if err != nil {
		return 0, 0, 0, zip.Errorf(http.StatusInternalServerError, "storage key generation failed")
	}
	if err := o.s.State.blob.Put(ctx, fileKey, data); err != nil {
		return 0, 0, 0, zip.Errorf(http.StatusBadGateway, "document storage unavailable")
	}

	now := millis()
	if exists {
		if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, `
UPDATE document
   SET name = $1, file_key = $2, content_type = $3, file_size = $4,
       drive_modified_time = $5, updated_at = $6
 WHERE id = $7`,
				filename, fileKey, contentType, int64(len(data)), nul(item.ModifiedTime), now, existingDocID); e != nil {
				return e
			}
			return upsertRoomMembership(ctx, tx, roomID, existingDocID, targetFolderPath)
		}); err != nil {
			return 0, 0, 0, err
		}
		return 0, 1, 0, nil
	}

	docID, err := mintID("doc_")
	if err != nil {
		return 0, 0, 0, err
	}
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `
INSERT INTO document (
  id, name, file_key, content_type, file_size,
  drive_file_id, drive_modified_time, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			docID, filename, fileKey, contentType, int64(len(data)),
			item.ID, nul(item.ModifiedTime), now, now); e != nil {
			return e
		}
		return upsertRoomMembership(ctx, tx, roomID, docID, targetFolderPath)
	}); err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, 0, nil
}

func upsertRoomMembership(ctx context.Context, tx *sql.Tx, roomID, docID, folderPath string) error {
	var existingID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom_document WHERE dataroom_id = $1 AND document_id = $2`, roomID, docID).
		Scan(&existingID)
	if err == nil {
		_, e := tx.ExecContext(ctx, `UPDATE dataroom_document SET folder_path = $1 WHERE id = $2`, nul(folderPath), existingID)
		return e
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	ddID, err := mintID("dd_")
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO dataroom_document (id, dataroom_id, document_id, folder_path, created_at)
VALUES ($1, $2, $3, $4, $5)`,
		ddID, roomID, docID, nul(folderPath), millis())
	return err
}

func (o ops) pushLocalDocsToDrive(ctx context.Context, org, roomID, rootFolderID, driveID string, drv driveClient) (int, error) {
	var docs []localRoomDoc
	if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
SELECT d.id, d.name, d.file_key, d.content_type, dd.folder_path, d.drive_file_id
  FROM dataroom_document dd
  JOIN document d ON d.id = dd.document_id
 WHERE dd.dataroom_id = $1 AND (d.drive_file_id IS NULL OR d.drive_file_id = '')
 ORDER BY CASE WHEN dd.order_index IS NULL THEN 1 ELSE 0 END, dd.order_index ASC, dd.created_at ASC`, roomID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var d localRoomDoc
			var ct, fp, dfid sql.NullString
			if err := rows.Scan(&d.docID, &d.name, &d.fileKey, &ct, &fp, &dfid); err != nil {
				return err
			}
			d.contentType = ct.String
			d.folderPath = cleanFolderPath(fp.String)
			d.driveFileID = dfid.String
			docs = append(docs, d)
		}
		return rows.Err()
	}); err != nil {
		return 0, err
	}

	pushed := 0
	for _, d := range docs {
		raw, err := o.s.State.blob.Get(ctx, d.fileKey)
		if err != nil {
			return pushed, zip.Errorf(http.StatusBadGateway, "document storage unavailable")
		}
		relDir := ""
		uploadName := d.name
		if d.folderPath != "" {
			dir := path.Dir(d.folderPath)
			if dir != "." && dir != "/" && dir != "" {
				relDir = dir
			}
			if base := path.Base(d.folderPath); base != "" && base != "." && base != "/" {
				uploadName = base
			}
		}
		targetFolderID, err := drv.EnsureFolderPath(ctx, rootFolderID, driveID, relDir)
		if err != nil {
			return pushed, err
		}
		uploaded, err := drv.UploadFile(ctx, targetFolderID, "", uploadName, d.contentType, raw)
		if err != nil {
			return pushed, err
		}
		now := millis()
		if err := o.s.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `
UPDATE document
   SET drive_file_id = $1, drive_modified_time = $2, updated_at = $3
 WHERE id = $4`,
				uploaded.ID, nul(uploaded.ModifiedTime), now, d.docID)
			return e
		}); err != nil {
			return pushed, err
		}
		pushed++
	}
	return pushed, nil
}

func syncedFolderPath(item gdrive.Item) string {
	fp := cleanFolderPath(item.FolderPath)
	if fp == "" {
		fp = cleanFolderPath(item.Name)
	}
	if gdrive.IsWorkspaceDoc(item.MimeType) && fp != "" {
		if !strings.HasSuffix(strings.ToLower(fp), ".pdf") {
			fp += ".pdf"
		}
	}
	return fp
}
