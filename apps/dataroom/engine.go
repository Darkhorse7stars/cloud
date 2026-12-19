package dataroom

// engine.go is the clean-room native Go domain engine for Hanzo Dataroom.
//
// It implements documents, data rooms, room document memberships (with optional
// hierarchical folder paths), shareable links with email/allow-deny/password/expiry
// gates, viewer sessions, per-page view analytics, and file authorization directly
// in Go over the per-tenant SQLite / PostgreSQL store managed by goja.NewBase
// (store-only mode, no JavaScript runtime).
//
// Every Dispatch runs inside a single per-tenant write transaction: it commits if
// and only if the handler answers with a 2xx/3xx status, and rolls back on any
// 4xx/5xx or error so every request is atomic. A handler writes its audit row
// (audit.go) in that same transaction, so an action cannot commit without its
// record; the refusals it queued are written after the rollback.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk/dialect"
)

// errRollback signals base.Tx to roll back a transaction after a 4xx/5xx response
// has already been constructed for the caller.
var errRollback = errors.New("dataroom: rollback non-success response")

// engine owns the per-tenant store pool (SQLite per org or PostgreSQL schema via
// CLOUD_SQL_DSN) and dispatches dataroom operations natively in Go.
type engine struct {
	base *goja.BaseHost
}

func newEngine(dataDir string) (*engine, error) {
	base, err := goja.NewBase(goja.BaseConfig{
		Name:    "dataroom",
		Migrate: migrate,
		DataDir: dataDir,
	})
	if err != nil {
		return nil, err
	}
	return &engine{base: base}, nil
}

// Tx runs fn inside one transaction on org's isolated tenant store.
func (e *engine) Tx(ctx context.Context, org string, fn func(*sql.Tx) error) error {
	return e.base.Tx(ctx, org, fn)
}

// Close closes every open tenant store handle.
func (e *engine) Close() error {
	return e.base.Close()
}

// Dispatch executes one dataroom route natively in Go inside a single per-tenant
// transaction, committing on status < 400 and rolling back otherwise.
func (e *engine) Dispatch(ctx context.Context, org string, req goja.BaseRequest) (*goja.Response, error) {
	if err := validateRequestText(req); err != nil {
		return jsonResp(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	ctx, queued := withDenials(ctx)
	var resp *goja.Response
	err := e.base.Tx(ctx, org, func(tx *sql.Tx) error {
		r, dErr := dispatchTx(ctx, tx, req)
		if dErr != nil {
			return dErr
		}
		resp = r
		if r.Status >= http.StatusBadRequest {
			return errRollback
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRollback) {
		return nil, err
	}
	if resp.Status >= http.StatusBadRequest {
		e.flush(ctx, org, queued)
	}
	return resp, nil
}

func dispatchTx(ctx context.Context, tx *sql.Tx, req goja.BaseRequest) (*goja.Response, error) {
	switch req.Route {
	case "documents.create":
		return handleDocumentCreate(ctx, tx, req)
	case "documents.list":
		return handleDocumentList(ctx, tx)
	case "documents.get":
		return handleDocumentGet(ctx, tx, req.Params["id"])
	case "documents.file":
		return handleDocumentFile(ctx, tx, req.Params["id"])
	case "datarooms.list":
		return handleDataroomList(ctx, tx)
	case "datarooms.create":
		return handleDataroomCreate(ctx, tx, req)
	case "datarooms.get":
		return handleDataroomGet(ctx, tx, req.Params["id"])
	case "datarooms.addDocument":
		return handleDataroomAddDocument(ctx, tx, req.Params["id"], req)
	case "links.list":
		return handleLinkList(ctx, tx)
	case "links.create":
		return handleLinkCreate(ctx, tx, req)
	case "links.archive":
		return handleLinkArchive(ctx, tx, req.Params["linkId"])
	case "audit.list":
		return handleAuditList(ctx, tx, req.Params)
	case "view.link":
		return handleViewLink(ctx, tx, req.Params["linkId"])
	case "view.authenticate":
		return handleViewAuthenticate(ctx, tx, req.Params["linkId"], req)
	case "view.recordPage":
		return handleViewRecordPage(ctx, tx, req.Params["linkId"], req)
	case "view.file":
		return handleViewFile(ctx, tx, req.Params["linkId"], req.Params["documentId"], req.Query)
	case "analytics.link":
		return handleAnalyticsLink(ctx, tx, req.Params["linkId"])
	case "analytics.dataroom":
		return handleAnalyticsDataroom(ctx, tx, req.Params["dataroomId"])
	default:
		return errResp(http.StatusNotFound, "unknown dataroom route")
	}
}

// ── documents ─────────────────────────────────────────────────────────────────

func handleDocumentCreate(ctx context.Context, tx *sql.Tx, req goja.BaseRequest) (*goja.Response, error) {
	m := bodyMap(req.Body)
	name := strings.TrimSpace(scalarStr(m["name"]))
	if name == "" {
		return errResp(http.StatusBadRequest, "name is required")
	}
	fileKey := strings.TrimSpace(scalarStr(m["fileKey"]))
	if fileKey == "" {
		return errResp(http.StatusBadRequest, "fileKey is required")
	}
	contentType := optStr(m["contentType"])
	docType := optStr(m["type"])
	numPages := optInt64(m["numPages"])
	fileSize := optInt64(m["fileSize"])

	id, err := mintID("doc_")
	if err != nil {
		return nil, err
	}
	now := millis()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO document (id, name, file_key, content_type, type, num_pages, file_size, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, name, fileKey, nullStrPtr(contentType), nullStrPtr(docType),
		nullInt64Ptr(numPages), nullInt64Ptr(fileSize), now, now); err != nil {
		return nil, err
	}
	if err := record(ctx, tx, event{action: "document.create", subject: id, detail: name}); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomDocumentOne{
		Document: dataroomDocument{
			ContentType: contentType,
			CreatedAt:   now,
			FileKey:     fileKey,
			FileSize:    fileSize,
			ID:          id,
			Name:        name,
			NumPages:    numPages,
			Type:        docType,
			UpdatedAt:   now,
		},
	})
}

func handleDocumentList(ctx context.Context, tx *sql.Tx) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, name, file_key, content_type, type, num_pages, file_size, created_at, updated_at
  FROM document
 ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	docs := make([]dataroomDocument, 0)
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomDocuments{Documents: docs})
}

func handleDocumentGet(ctx context.Context, tx *sql.Tx, id string) (*goja.Response, error) {
	if strings.TrimSpace(id) == "" {
		return errResp(http.StatusNotFound, "document not found")
	}
	row := tx.QueryRowContext(ctx, `
SELECT id, name, file_key, content_type, type, num_pages, file_size, created_at, updated_at
  FROM document
 WHERE id = $1`, id)
	d, err := scanDocument(row)
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "document not found")
	}
	if err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomDocumentOne{Document: d})
}

func handleDocumentFile(ctx context.Context, tx *sql.Tx, id string) (*goja.Response, error) {
	if strings.TrimSpace(id) == "" {
		return errResp(http.StatusNotFound, "document not found")
	}
	var fileKey, name string
	err := tx.QueryRowContext(ctx, `SELECT file_key, name FROM document WHERE id = $1`, id).Scan(&fileKey, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "document not found")
	}
	if err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, map[string]string{
		"fileKey": fileKey,
		"name":    name,
	})
}

// ── data rooms ────────────────────────────────────────────────────────────────

func handleDataroomList(ctx context.Context, tx *sql.Tx) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, p_id, name, description, created_at, updated_at
  FROM dataroom
 ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	rooms := make([]dataroomRoom, 0)
	for rows.Next() {
		var r dataroomRoom
		var desc sql.NullString
		if err := rows.Scan(&r.ID, &r.PId, &r.Name, &desc, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Description = ptrFromNullString(desc)
		rooms = append(rooms, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomRooms{Datarooms: rooms})
}

func handleDataroomCreate(ctx context.Context, tx *sql.Tx, req goja.BaseRequest) (*goja.Response, error) {
	m := bodyMap(req.Body)
	name := strings.TrimSpace(scalarStr(m["name"]))
	if name == "" {
		return errResp(http.StatusBadRequest, "name is required")
	}
	desc := optStr(m["description"])

	id, err := mintID("dr_")
	if err != nil {
		return nil, err
	}
	pk, err := randKey()
	if err != nil {
		return nil, err
	}
	pID := "dr_" + pk[:12]
	now := millis()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO dataroom (id, p_id, name, description, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6)`,
		id, pID, name, nullStrPtr(desc), now, now); err != nil {
		return nil, err
	}
	if err := record(ctx, tx, event{action: "dataroom.create", subject: id, detail: name}); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomRoomOne{
		Dataroom: dataroomRoom{
			CreatedAt:   now,
			Description: desc,
			ID:          id,
			Name:        name,
			PId:         pID,
			UpdatedAt:   now,
		},
	})
}

func handleDataroomGet(ctx context.Context, tx *sql.Tx, id string) (*goja.Response, error) {
	if strings.TrimSpace(id) == "" {
		return errResp(http.StatusNotFound, "dataroom not found")
	}
	var detail dataroomRoomDetail
	var desc, driveID, driveFolderID, driveWebView, driveSyncMode sql.NullString
	var lastSynced sql.NullInt64
	err := tx.QueryRowContext(ctx, `
SELECT id, p_id, name, description, created_at, updated_at,
       drive_id, drive_folder_id, drive_web_view_link, drive_sync_mode, last_synced_at
  FROM dataroom
 WHERE id = $1`, id).Scan(
		&detail.ID, &detail.PId, &detail.Name, &desc, &detail.CreatedAt, &detail.UpdatedAt,
		&driveID, &driveFolderID, &driveWebView, &driveSyncMode, &lastSynced,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "dataroom not found")
	}
	if err != nil {
		return nil, err
	}
	detail.Description = ptrFromNullString(desc)

	members, err := loadRoomMembers(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	detail.Documents = members
	detail.Folders = buildFolderTree(members)
	if driveFolderID.Valid && driveFolderID.String != "" {
		detail.Drive = &dataroomDriveInfo{
			DriveId:       driveID.String,
			FolderId:      driveFolderID.String,
			IsSharedDrive: driveID.Valid && driveID.String != "",
			LastSyncedAt:  ptrFromNullInt64(lastSynced),
			SyncMode:      driveSyncMode.String,
			WebViewLink:   driveWebView.String,
		}
	}
	return jsonResp(http.StatusOK, dataroomRoomDetailOne{Dataroom: detail})
}

func loadRoomMembers(ctx context.Context, tx *sql.Tx, roomID string) ([]dataroomMember, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT d.id, d.name, d.file_key, d.content_type, d.type, d.num_pages, d.file_size,
       d.created_at, d.updated_at, dd.id, dd.order_index, dd.folder_path
  FROM dataroom_document dd
  JOIN document d ON d.id = dd.document_id
 WHERE dd.dataroom_id = $1
 ORDER BY CASE WHEN dd.order_index IS NULL THEN 1 ELSE 0 END, dd.order_index ASC, dd.created_at ASC`, roomID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	members := make([]dataroomMember, 0)
	for rows.Next() {
		var m dataroomMember
		var ct, typ, folderPath sql.NullString
		var numPages, fileSize, orderIdx sql.NullInt64
		if err := rows.Scan(
			&m.ID, &m.Name, &m.FileKey, &ct, &typ, &numPages, &fileSize,
			&m.CreatedAt, &m.UpdatedAt, &m.DataroomDocumentId, &orderIdx, &folderPath,
		); err != nil {
			return nil, err
		}
		m.ContentType = ptrFromNullString(ct)
		m.Type = ptrFromNullString(typ)
		m.NumPages = ptrFromNullInt64(numPages)
		m.FileSize = ptrFromNullInt64(fileSize)
		m.OrderIndex = ptrFromNullInt64(orderIdx)
		if fp := cleanFolderPath(folderPath.String); fp != "" {
			m.FolderPath = &fp
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}

func handleDataroomAddDocument(ctx context.Context, tx *sql.Tx, roomID string, req goja.BaseRequest) (*goja.Response, error) {
	if strings.TrimSpace(roomID) == "" {
		return errResp(http.StatusNotFound, "dataroom not found")
	}
	m := bodyMap(req.Body)
	docID := strings.TrimSpace(scalarStr(m["documentId"]))
	if docID == "" {
		return errResp(http.StatusBadRequest, "documentId is required")
	}
	orderIdx := optInt64(m["orderIndex"])
	folderPath := cleanFolderPath(scalarStr(m["folderPath"]))

	var exists string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom WHERE id = $1`, roomID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "dataroom not found")
	} else if err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM document WHERE id = $1`, docID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "document not found")
	} else if err != nil {
		return nil, err
	}

	// Check for duplicate membership before inserting (avoids aborting PG tx on unique violation).
	var existingMember string
	err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom_document WHERE dataroom_id = $1 AND document_id = $2`, roomID, docID).Scan(&existingMember)
	if err == nil {
		return errResp(http.StatusConflict, "document already in dataroom")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	ddID, err := mintID("dd_")
	if err != nil {
		return nil, err
	}
	now := millis()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO dataroom_document (id, dataroom_id, document_id, order_index, folder_path, created_at)
VALUES ($1, $2, $3, $4, $5, $6)`,
		ddID, roomID, docID, nullInt64Ptr(orderIdx), nul(folderPath), now); err != nil {
		if dialect.Unique(err) {
			return errResp(http.StatusConflict, "document already in dataroom")
		}
		return nil, err
	}
	if err := record(ctx, tx, event{action: "dataroom.add", subject: roomID, detail: "document " + docID}); err != nil {
		return nil, err
	}

	out := dataroomMembership{
		DataroomDocumentId: ddID,
		DataroomId:         roomID,
		DocumentId:         docID,
	}
	if folderPath != "" {
		out.FolderPath = &folderPath
	}
	return jsonResp(http.StatusOK, out)
}

// ── share links ───────────────────────────────────────────────────────────────

type linkRow struct {
	id              string
	linkType        string
	dataroomID      sql.NullString
	documentID      sql.NullString
	name            sql.NullString
	passwordHash    sql.NullString
	emailProtected  int64
	enableWatermark int64
	allowListJSON   string
	denyListJSON    string
	allowDownload   int64
	expiresAt       sql.NullInt64
	isArchived      int64
	createdAt       int64
	updatedAt       int64
}

// expired reports whether the link's closing time has passed at now (unix ms).
func (r linkRow) expired(now int64) bool {
	return r.expiresAt.Valid && r.expiresAt.Int64 > 0 && r.expiresAt.Int64 <= now
}

func (r linkRow) toPublic() dataroomLink {
	return dataroomLink{
		AllowDownload:   r.allowDownload != 0,
		AllowList:       decodeStringList(r.allowListJSON),
		CreatedAt:       r.createdAt,
		DataroomId:      ptrFromNullString(r.dataroomID),
		DenyList:        decodeStringList(r.denyListJSON),
		DocumentId:      ptrFromNullString(r.documentID),
		EmailProtected:  emailGate(r),
		EnableWatermark: r.enableWatermark != 0,
		ExpiresAt:       ptrFromNullInt64(r.expiresAt),
		HasPassword:     r.passwordHash.Valid && r.passwordHash.String != "",
		ID:              r.id,
		IsArchived:      r.isArchived != 0,
		LinkType:        r.linkType,
		Name:            ptrFromNullString(r.name),
		UpdatedAt:       r.updatedAt,
	}
}

const linkCols = `id, link_type, dataroom_id, document_id, name, password_hash, email_protected, enable_watermark, allow_list, deny_list, allow_download, expires_at, is_archived, created_at, updated_at`

func scanLink(s rowScanner) (linkRow, error) {
	var r linkRow
	err := s.Scan(
		&r.id, &r.linkType, &r.dataroomID, &r.documentID, &r.name, &r.passwordHash,
		&r.emailProtected, &r.enableWatermark, &r.allowListJSON, &r.denyListJSON, &r.allowDownload,
		&r.expiresAt, &r.isArchived, &r.createdAt, &r.updatedAt,
	)
	return r, err
}

func handleLinkList(ctx context.Context, tx *sql.Tx) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+linkCols+` FROM link WHERE is_archived = 0 ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	links := make([]dataroomLink, 0)
	for rows.Next() {
		r, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		links = append(links, r.toPublic())
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, dataroomLinks{Links: links})
}

func handleLinkCreate(ctx context.Context, tx *sql.Tx, req goja.BaseRequest) (*goja.Response, error) {
	m := bodyMap(req.Body)
	dataroomID := strings.TrimSpace(scalarStr(m["dataroomId"]))
	documentID := strings.TrimSpace(scalarStr(m["documentId"]))
	if dataroomID == "" && documentID == "" {
		return errResp(http.StatusBadRequest, "dataroomId or documentId is required")
	}
	// The lists are the access control: one that is silently dropped admits
	// everyone, so a value that is not an array of strings is refused.
	allowList, err := listField(m, "allowList")
	if err != nil {
		return errResp(http.StatusBadRequest, err.Error())
	}
	denyList, err := listField(m, "denyList")
	if err != nil {
		return errResp(http.StatusBadRequest, err.Error())
	}

	linkType := "DATAROOM_LINK"
	var drPtr, docPtr *string
	if dataroomID != "" {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom WHERE id = $1`, dataroomID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return errResp(http.StatusNotFound, "dataroom not found")
		} else if err != nil {
			return nil, err
		}
		drPtr = &dataroomID
	} else {
		linkType = "DOCUMENT_LINK"
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM document WHERE id = $1`, documentID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return errResp(http.StatusNotFound, "document not found")
		} else if err != nil {
			return nil, err
		}
		docPtr = &documentID
	}

	name := optStr(m["name"])

	// emailProtected defaults to true; disabled ONLY by JSON literal false. Naming an
	// address in either list is itself an email gate: the lists judge the address a
	// visitor states, so a link that lists addresses and asks for none would not
	// enforce what it says.
	emailProtected := true
	if v, present := m["emailProtected"]; present {
		if b, ok := v.(bool); ok && !b {
			emailProtected = false
		}
	}
	if len(allowList)+len(denyList) > 0 {
		emailProtected = true
	}

	allowDownload := isTruthy(m["allowDownload"])
	enableWatermark := isTruthy(m["enableWatermark"])
	expiresAt := optInt64(m["expiresAt"])

	var passwordHash *string
	if pw := scalarStr(m["password"]); pw != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
		if err != nil {
			return nil, fmt.Errorf("dataroom: bcrypt hash: %w", err)
		}
		hs := string(h)
		passwordHash = &hs
	}

	allowJSON, _ := json.Marshal(allowList)
	denyJSON, _ := json.Marshal(denyList)

	id, err := mintID("lnk_")
	if err != nil {
		return nil, err
	}
	now := millis()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO link (
  id, link_type, dataroom_id, document_id, name, password_hash,
  email_protected, enable_watermark, allow_list, deny_list, allow_download,
  expires_at, is_archived, created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,0,$13,$14)`,
		id, linkType, nullStrPtr(drPtr), nullStrPtr(docPtr), nullStrPtr(name), nullStrPtr(passwordHash),
		flag(emailProtected), flag(enableWatermark), string(allowJSON), string(denyJSON), flag(allowDownload),
		nullInt64Ptr(expiresAt), now, now); err != nil {
		return nil, err
	}
	if err := record(ctx, tx, event{action: "link.create", subject: id, link: id, detail: linkType}); err != nil {
		return nil, err
	}

	return jsonResp(http.StatusOK, dataroomLinkOne{
		Link: dataroomLink{
			AllowDownload:   allowDownload,
			AllowList:       allowList,
			CreatedAt:       now,
			DataroomId:      drPtr,
			DenyList:        denyList,
			DocumentId:      docPtr,
			EmailProtected:  emailProtected,
			EnableWatermark: enableWatermark,
			ExpiresAt:       expiresAt,
			HasPassword:     passwordHash != nil,
			ID:              id,
			IsArchived:      false,
			LinkType:        linkType,
			Name:            name,
			UpdatedAt:       now,
		},
	})
}

// handleLinkArchive retires a link: it stops opening, and stops listing, at once.
// The row stays, so the views it collected and the trail that names it still read.
// Archiving an archived link is not an error and writes nothing a second time.
func handleLinkArchive(ctx context.Context, tx *sql.Tx, linkID string) (*goja.Response, error) {
	r, err := scanLink(tx.QueryRowContext(ctx, `SELECT `+linkCols+` FROM link WHERE id = $1`, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "link not found")
	}
	if err != nil {
		return nil, err
	}
	if r.isArchived == 0 {
		now := millis()
		if _, err := tx.ExecContext(ctx, `UPDATE link SET is_archived = 1, updated_at = $1 WHERE id = $2`, now, r.id); err != nil {
			return nil, err
		}
		r.isArchived, r.updatedAt = 1, now
		if err := record(ctx, tx, event{action: "link.archive", subject: r.id, link: r.id}); err != nil {
			return nil, err
		}
	}
	return jsonResp(http.StatusOK, dataroomLinkOne{Link: r.toPublic()})
}

// listField reads an address list off a request body: absent or null is empty, an
// array of strings is that array without its blanks, and anything else is refused.
func listField(m map[string]any, key string) ([]string, error) {
	var items []any
	switch v := m[key].(type) {
	case nil:
		return []string{}, nil
	case []string: // a caller inside the process hands the list over as it holds it
		for _, s := range v {
			items = append(items, s)
		}
	case []any:
		items = v
	default:
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be an array of strings", key)
		}
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out, nil
}

// emailGate reports whether a link asks the visitor for an address: its own flag,
// or any address named in either list, which a row from before the lists implied
// the gate may still carry unset.
func emailGate(r linkRow) bool {
	return r.emailProtected != 0 || len(decodeStringList(r.allowListJSON)) > 0 || len(decodeStringList(r.denyListJSON)) > 0
}

// ── public viewer surface ─────────────────────────────────────────────────────

type viewerDoc struct {
	ContentType *string `json:"contentType"`
	FileSize    *int64  `json:"fileSize"`
	FolderPath  *string `json:"folderPath,omitempty"`
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	NumPages    *int64  `json:"numPages"`
	OrderIndex  *int64  `json:"orderIndex,omitempty"`
	Type        *string `json:"type"`
}

func handleViewLink(ctx context.Context, tx *sql.Tx, linkID string) (*goja.Response, error) {
	r, err := scanLink(tx.QueryRowContext(ctx, `SELECT `+linkCols+` FROM link WHERE id = $1 AND is_archived = 0`, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "link not found")
	}
	if err != nil {
		return nil, err
	}

	expired := r.expired(millis())
	hasPassword := r.passwordHash.Valid && r.passwordHash.String != ""
	emailProtected := emailGate(r)

	linkObj := map[string]any{
		"allowDownload":   r.allowDownload != 0,
		"emailProtected":  emailProtected,
		"enableWatermark": r.enableWatermark != 0,
		"expired":         expired,
		"hasPassword":     hasPassword,
		"id":              r.id,
		"linkType":        r.linkType,
		"name":            ptrFromNullString(r.name),
	}

	if r.linkType == "DOCUMENT_LINK" && r.documentID.Valid {
		var docID, docName string
		var numPages sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT id, name, num_pages FROM document WHERE id = $1`, r.documentID.String).
			Scan(&docID, &docName, &numPages); err == nil {
			linkObj["document"] = map[string]any{
				"id":       docID,
				"name":     docName,
				"numPages": ptrFromNullInt64(numPages),
			}
		}
	} else if r.dataroomID.Valid {
		var drID, pID, drName string
		var desc sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT id, p_id, name, description FROM dataroom WHERE id = $1`, r.dataroomID.String).
			Scan(&drID, &pID, &drName, &desc); err == nil {
			drObj := map[string]any{
				"description": ptrFromNullString(desc),
				"id":          drID,
				"name":        drName,
				"pId":         pID,
			}
			// For open (non-gated, unexpired) data room links, expose the room's
			// document list (with folderPath) and folder tree directly so public
			// viewers can browse synced folders natively.
			if !emailProtected && !hasPassword && !expired {
				members, mErr := loadRoomMembers(ctx, tx, drID)
				if mErr != nil {
					return nil, mErr
				}
				vdocs := membersToViewerDocs(members)
				drObj["documents"] = vdocs
				if tree := buildFolderTree(members); len(tree) > 0 {
					drObj["folders"] = tree
				}
			}
			linkObj["dataroom"] = drObj
		}
	}

	return jsonResp(http.StatusOK, map[string]any{"link": linkObj})
}

// visitorEvent is an event of someone passing through a link: the address they
// stated is the actor, and the link is the thing they went through.
func visitorEvent(action, email, linkID, subject, detail string) event {
	return event{actor: email, kind: byVisitor, action: action, link: linkID, subject: subject, detail: detail}
}

func handleViewAuthenticate(ctx context.Context, tx *sql.Tx, linkID string, req goja.BaseRequest) (*goja.Response, error) {
	r, err := scanLink(tx.QueryRowContext(ctx, `SELECT `+linkCols+` FROM link WHERE id = $1`, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "link not found")
	}
	if err != nil {
		return nil, err
	}

	m := bodyMap(req.Body)
	email := strings.ToLower(strings.TrimSpace(scalarStr(m["email"])))
	password := scalarStr(m["password"])
	// What is stated here is stored verbatim as the visitor's actor in the trail, refusals
	// included, so it is bounded before anything is recorded.
	if len(email) > maxAddress || len(password) > maxPassword {
		return deny(ctx, http.StatusBadRequest, "a valid email address is required",
			visitorEvent("view.authenticate", "", linkID, "", "address or password too long"))
	}
	refuse := func(status int, msg, why string) (*goja.Response, error) {
		return deny(ctx, status, msg, visitorEvent("view.authenticate", email, linkID, "", why))
	}

	// The gates, in the order the route documents: an archived link is closed, an
	// expired one refuses, then the address (missing, then deny list, then allow
	// list), then the password.
	if r.isArchived != 0 {
		return refuse(http.StatusNotFound, "link not found", "link archived")
	}
	now := millis()
	if r.expired(now) {
		return refuse(http.StatusForbidden, "link has expired", "link expired")
	}
	if email != "" && !mailRe.MatchString(email) {
		return refuse(http.StatusBadRequest, "a valid email address is required", "address malformed")
	}
	if emailGate(r) {
		if email == "" {
			return refuse(http.StatusUnauthorized, "email is required", "address missing")
		}
		for _, rule := range decodeStringList(r.denyListJSON) {
			if emailMatchesRule(email, rule) {
				return refuse(http.StatusForbidden, "email is not allowed", "address on the deny list")
			}
		}
		if allowList := decodeStringList(r.allowListJSON); len(allowList) > 0 {
			admitted := false
			for _, rule := range allowList {
				if emailMatchesRule(email, rule) {
					admitted = true
					break
				}
			}
			if !admitted {
				return refuse(http.StatusForbidden, "email is not allowed", "address not on the allow list")
			}
		}
	}

	if r.passwordHash.Valid && r.passwordHash.String != "" {
		if password == "" || bcrypt.CompareHashAndPassword([]byte(r.passwordHash.String), []byte(password)) != nil {
			return refuse(http.StatusUnauthorized, "invalid password", "wrong password")
		}
	}

	var viewerID string
	if email != "" {
		err := tx.QueryRowContext(ctx, `SELECT id FROM viewer WHERE email = $1`, email).Scan(&viewerID)
		if errors.Is(err, sql.ErrNoRows) {
			viewerID, err = mintID("vwr_")
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO viewer (id, email, verified, created_at, updated_at)
VALUES ($1, $2, 0, $3, $4)`, viewerID, email, now, now); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
	}

	viewID, err := mintID("vw_")
	if err != nil {
		return nil, err
	}
	viewType := "DATAROOM_VIEW"
	if r.linkType == "DOCUMENT_LINK" {
		viewType = "DOCUMENT_VIEW"
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO view (id, link_id, dataroom_id, document_id, viewer_id, viewer_email, view_type, verified, viewed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8)`,
		viewID, r.id, r.dataroomID, r.documentID, nul(viewerID), nul(email), viewType, now); err != nil {
		return nil, err
	}
	if err := record(ctx, tx, visitorEvent("view.authenticate", email, linkID, viewID, "")); err != nil {
		return nil, err
	}

	docs := make([]viewerDoc, 0)
	var folders []dataroomFolderNode
	if r.linkType == "DOCUMENT_LINK" && r.documentID.Valid {
		row := tx.QueryRowContext(ctx, `
SELECT id, name, file_key, content_type, type, num_pages, file_size, created_at, updated_at
  FROM document
 WHERE id = $1`, r.documentID.String)
		d, err := scanDocument(row)
		if err == nil {
			docs = append(docs, viewerDoc{
				ContentType: d.ContentType,
				FileSize:    d.FileSize,
				ID:          d.ID,
				Name:        d.Name,
				NumPages:    d.NumPages,
				Type:        d.Type,
			})
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	} else if r.dataroomID.Valid {
		members, err := loadRoomMembers(ctx, tx, r.dataroomID.String)
		if err != nil {
			return nil, err
		}
		docs = membersToViewerDocs(members)
		folders = buildFolderTree(members)
	}

	out := map[string]any{
		"allowDownload":   r.allowDownload != 0,
		"documents":       docs,
		"enableWatermark": r.enableWatermark != 0,
		"viewId":          viewID,
	}
	if len(folders) > 0 {
		out["folders"] = folders
	}
	return jsonResp(http.StatusOK, out)
}

func membersToViewerDocs(members []dataroomMember) []viewerDoc {
	out := make([]viewerDoc, 0, len(members))
	for _, m := range members {
		out = append(out, viewerDoc{
			ContentType: m.ContentType,
			FileSize:    m.FileSize,
			FolderPath:  m.FolderPath,
			ID:          m.ID,
			Name:        m.Name,
			NumPages:    m.NumPages,
			OrderIndex:  m.OrderIndex,
			Type:        m.Type,
		})
	}
	return out
}

// openLink loads the link a visitor is acting on (subject is the document the act
// names, for the trail) and refuses one that is archived or expired. It is what makes a viewing session only as live as the link that
// opened it: the session outlives neither.
func openLink(ctx context.Context, tx *sql.Tx, linkID, action, subject string) (link linkRow, refusal *goja.Response, err error) {
	link, err = scanLink(tx.QueryRowContext(ctx, `SELECT `+linkCols+` FROM link WHERE id = $1`, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		refusal, err = errResp(http.StatusNotFound, "link not found")
		return
	}
	if err != nil {
		return
	}
	if link.isArchived != 0 {
		refusal, err = deny(ctx, http.StatusNotFound, "link not found", visitorEvent(action, "", linkID, subject, "link archived"))
	} else if link.expired(millis()) {
		refusal, err = deny(ctx, http.StatusForbidden, "link has expired", visitorEvent(action, "", linkID, subject, "link expired"))
	}
	return
}

// viewerOf finds a viewing session on this link and answers the address its
// visitor stated, for the audit row. A session of another link is not found.
func viewerOf(ctx context.Context, tx *sql.Tx, linkID, viewID string) (email string, found bool, err error) {
	var viewer sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT viewer_email FROM view WHERE id = $1 AND link_id = $2`, viewID, linkID).Scan(&viewer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return viewer.String, err == nil, err
}

func handleViewRecordPage(ctx context.Context, tx *sql.Tx, linkID string, req goja.BaseRequest) (*goja.Response, error) {
	m := bodyMap(req.Body)
	viewID := strings.TrimSpace(scalarStr(m["viewId"]))
	if viewID == "" {
		return errResp(http.StatusBadRequest, "viewId is required")
	}
	pageNum := optInt64(m["pageNumber"])
	if pageNum == nil {
		return errResp(http.StatusBadRequest, "pageNumber is required")
	}
	if *pageNum < 1 {
		return errResp(http.StatusBadRequest, "pageNumber counts from 1")
	}

	link, refusal, err := openLink(ctx, tx, linkID, "view.page", strings.TrimSpace(scalarStr(m["documentId"])))
	if refusal != nil || err != nil {
		return refusal, err
	}
	email, found, err := viewerOf(ctx, tx, linkID, viewID)
	if err != nil {
		return nil, err
	}
	if !found {
		return deny(ctx, http.StatusNotFound, "view not found", visitorEvent("view.page", "", linkID, strings.TrimSpace(scalarStr(m["documentId"])), "no such session"))
	}

	docID := strings.TrimSpace(scalarStr(m["documentId"]))
	if docID == "" && link.documentID.Valid {
		docID = link.documentID.String
	}
	versionNum := optInt64(m["versionNumber"])
	duration := int64(0)
	if d := optInt64(m["duration"]); d != nil && *d > 0 {
		duration = *d
	}

	pvID, err := mintID("pv_")
	if err != nil {
		return nil, err
	}
	now := millis()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO page_view (id, view_id, link_id, document_id, dataroom_id, page_number, version_number, duration, viewed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		pvID, viewID, linkID, nul(docID), link.dataroomID, *pageNum, nullInt64Ptr(versionNum), duration, now); err != nil {
		return nil, err
	}
	if err := record(ctx, tx, visitorEvent("view.page", email, linkID, docID, "page "+strconv.FormatInt(*pageNum, 10))); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, map[string]string{"id": pvID})
}

// firstRead reports whether this session has not yet been served a byte of the
// document: no ok view.file row of the link's document has been written since the
// session opened. A session is the span from its authenticate, so the same visitor
// coming back is a new read. Viewing and downloading are different reads of the same
// document, so each leaves its own first row: detail is "view" or "download".
func firstRead(ctx context.Context, tx *sql.Tx, viewID, linkID, documentID, email, detail string) (bool, error) {
	var opened int64
	if err := tx.QueryRowContext(ctx, `SELECT viewed_at FROM view WHERE id = $1`, viewID).Scan(&opened); err != nil {
		return false, err
	}
	if email == "" {
		email = "anonymous" // how record files a visitor who stated no address
	}
	var n int
	err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM audit
 WHERE action = 'view.file' AND outcome = 'ok' AND link_id = $1 AND subject = $2 AND actor = $3 AND detail = $4 AND created_at >= $5`,
		linkID, documentID, email, detail, opened).Scan(&n)
	return n == 0, err
}

// wantsDownload reads the ?download= flag: the visitor's intent to save the file
// rather than view it.
func wantsDownload(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "1" || v == "true"
}

func handleViewFile(ctx context.Context, tx *sql.Tx, linkID, documentID string, query map[string]string) (*goja.Response, error) {
	viewID := strings.TrimSpace(query["viewId"])
	r, refusal, err := openLink(ctx, tx, linkID, "view.file", documentID)
	if refusal != nil || err != nil {
		return refusal, err
	}
	if viewID == "" {
		return deny(ctx, http.StatusForbidden, "viewId is required", visitorEvent("view.file", "", linkID, documentID, "no session"))
	}
	email, found, err := viewerOf(ctx, tx, linkID, viewID)
	if err != nil {
		return nil, err
	}
	if !found {
		return deny(ctx, http.StatusForbidden, "invalid viewing session", visitorEvent("view.file", "", linkID, documentID, "no such session"))
	}

	download := wantsDownload(query["download"])
	if download && r.allowDownload == 0 {
		return deny(ctx, http.StatusForbidden, "downloads are not permitted for this link",
			visitorEvent("view.file", email, linkID, documentID, "download not permitted"))
	}

	// Ensure documentId is reachable through this link.
	reachable := false
	if r.linkType == "DOCUMENT_LINK" {
		reachable = r.documentID.Valid && r.documentID.String == documentID
	} else if r.dataroomID.Valid {
		var memberID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom_document WHERE dataroom_id = $1 AND document_id = $2`,
			r.dataroomID.String, documentID).Scan(&memberID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		reachable = err == nil
	}
	if !reachable {
		return deny(ctx, http.StatusNotFound, "document not found",
			visitorEvent("view.file", email, linkID, documentID, "document not in this link"))
	}

	resp, err := handleDocumentFile(ctx, tx, documentID)
	if err != nil || resp.Status != http.StatusOK {
		return resp, err
	}
	// The link's own terms travel with the file reference to the thing that streams it, so
	// they decide what bytes leave rather than what a page shows: a link that does not
	// allow downloads serves nothing that can only be downloaded, and a watermarked link
	// serves each reader their own stamped copy.
	var ref map[string]any
	if err := json.Unmarshal(resp.Body, &ref); err != nil {
		return nil, err
	}
	ref["noDownload"] = r.allowDownload == 0
	// The stamp names the day the session opened, so every read of it, whenever it comes,
	// asks for the same copy: a reader across midnight is not handed a second file mid-way.
	var opened int64
	if err := tx.QueryRowContext(ctx, `SELECT viewed_at FROM view WHERE id = $1`, viewID).Scan(&opened); err != nil {
		return nil, err
	}
	if r.enableWatermark != 0 {
		ref["watermark"] = stampWords(email, linkID, time.UnixMilli(opened))
	}
	// The read is recorded by what serves the bytes, once it knows it will, so a read the
	// stream then refuses leaves no row saying it was served.
	detail := "view"
	if download {
		detail = "download"
	}
	ref["read"] = reading{ViewID: viewID, LinkID: linkID, DocumentID: documentID, Email: email, Detail: detail}
	return jsonResp(http.StatusOK, ref)
}

// reading is what the stream needs to record a read it serves: which session, link and
// document, who asked, and whether it was a view or a download.
type reading struct {
	ViewID     string `json:"viewId"`
	LinkID     string `json:"linkId"`
	DocumentID string `json:"documentId"`
	Email      string `json:"email"`
	Detail     string `json:"detail"`
}

// recordRead files the read at its first served byte in this session, whatever range it
// asked for, so a viewer that fetches a PDF in ranges leaves one row for the document, not
// one per chunk, and a visitor who starts past byte 0 leaves the same row as one who
// starts at it.
func recordRead(ctx context.Context, tx *sql.Tx, r reading) error {
	first, err := firstRead(ctx, tx, r.ViewID, r.LinkID, r.DocumentID, r.Email, r.Detail)
	if err != nil || !first {
		return err
	}
	return record(ctx, tx, visitorEvent("view.file", r.Email, r.LinkID, r.DocumentID, r.Detail))
}

// ── analytics ─────────────────────────────────────────────────────────────────

func handleAnalyticsLink(ctx context.Context, tx *sql.Tx, linkID string) (*goja.Response, error) {
	if strings.TrimSpace(linkID) == "" {
		return errResp(http.StatusNotFound, "link not found")
	}
	var exists string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM link WHERE id = $1`, linkID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "link not found")
	} else if err != nil {
		return nil, err
	}
	stats, err := computeLinkStats(ctx, tx, linkID)
	if err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, stats)
}

func handleAnalyticsDataroom(ctx context.Context, tx *sql.Tx, dataroomID string) (*goja.Response, error) {
	if strings.TrimSpace(dataroomID) == "" {
		return errResp(http.StatusNotFound, "dataroom not found")
	}
	var exists string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM dataroom WHERE id = $1`, dataroomID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return errResp(http.StatusNotFound, "dataroom not found")
	} else if err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT id FROM link WHERE dataroom_id = $1 ORDER BY created_at DESC`, dataroomID)
	if err != nil {
		return nil, err
	}
	var linkIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		linkIDs = append(linkIDs, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := dataroomStats{
		DataroomId: dataroomID,
		Links:      make([]dataroomLinkStats, 0, len(linkIDs)),
	}
	for _, lid := range linkIDs {
		st, err := computeLinkStats(ctx, tx, lid)
		if err != nil {
			return nil, err
		}
		out.Links = append(out.Links, st)
		out.TotalViews += st.TotalViews
		out.TotalPageViews += st.TotalPageViews
	}
	return jsonResp(http.StatusOK, out)
}

func computeLinkStats(ctx context.Context, tx *sql.Tx, linkID string) (dataroomLinkStats, error) {
	stats := dataroomLinkStats{
		LinkId: linkID,
		Pages:  make([]dataroomPageStat, 0),
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM view WHERE link_id = $1`, linkID).Scan(&stats.TotalViews); err != nil {
		return stats, err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT page_number, COUNT(*) AS views, COALESCE(SUM(duration), 0) AS total_duration
  FROM page_view
 WHERE link_id = $1
 GROUP BY page_number
 ORDER BY page_number ASC`, linkID)
	if err != nil {
		return stats, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var p dataroomPageStat
		if err := rows.Scan(&p.PageNumber, &p.Views, &p.TotalDuration); err != nil {
			return stats, err
		}
		if p.Views > 0 {
			p.AvgDuration = int64(math.Round(float64(p.TotalDuration) / float64(p.Views)))
		}
		stats.TotalPageViews += p.Views
		stats.Pages = append(stats.Pages, p)
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	return stats, nil
}

// ── folder tree builder ───────────────────────────────────────────────────────

// cleanFolderPath normalizes a relative dataroom folder/file path (e.g.
// "00_Executive_Deck/00_Deck.pdf"), stripping leading slashes and traversal segments.
func cleanFolderPath(raw string) string {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if raw == "" {
		return ""
	}
	cleaned := strings.Trim(path.Clean("/"+raw), "/")
	if cleaned == "" || cleaned == "." {
		return ""
	}
	return cleaned
}

// buildFolderTree builds a deterministic nested folder tree from member folderPaths.
// Returns nil when no member carries a directory component.
func buildFolderTree(members []dataroomMember) []dataroomFolderNode {
	type node struct {
		name     string
		fullPath string
		docIDs   []string
		children map[string]*node
	}
	root := &node{children: map[string]*node{}}
	hasFolders := false

	for _, m := range members {
		if m.FolderPath == nil || *m.FolderPath == "" {
			continue
		}
		dir := path.Dir(*m.FolderPath)
		if dir == "." || dir == "/" || dir == "" {
			continue
		}
		hasFolders = true
		cur := root
		var parts []string
		for _, seg := range strings.Split(dir, "/") {
			seg = strings.TrimSpace(seg)
			if seg == "" || seg == "." || seg == ".." {
				continue
			}
			parts = append(parts, seg)
			child, ok := cur.children[seg]
			if !ok {
				child = &node{
					name:     seg,
					fullPath: strings.Join(parts, "/"),
					children: map[string]*node{},
				}
				cur.children[seg] = child
			}
			cur = child
		}
		cur.docIDs = append(cur.docIDs, m.ID)
	}
	if !hasFolders {
		return nil
	}

	var freeze func(n *node) []dataroomFolderNode
	freeze = func(n *node) []dataroomFolderNode {
		if len(n.children) == 0 {
			return nil
		}
		names := make([]string, 0, len(n.children))
		for k := range n.children {
			names = append(names, k)
		}
		sort.Strings(names)
		out := make([]dataroomFolderNode, 0, len(names))
		for _, k := range names {
			ch := n.children[k]
			out = append(out, dataroomFolderNode{
				Children:    freeze(ch),
				DocumentIds: ch.docIDs,
				Name:        ch.name,
				Path:        ch.fullPath,
			})
		}
		return out
	}
	return freeze(root)
}

// ── helpers ───────────────────────────────────────────────────────────────────

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDocument(s rowScanner) (dataroomDocument, error) {
	var d dataroomDocument
	var ct, typ sql.NullString
	var numPages, fileSize sql.NullInt64
	if err := s.Scan(&d.ID, &d.Name, &d.FileKey, &ct, &typ, &numPages, &fileSize, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return dataroomDocument{}, err
	}
	d.ContentType = ptrFromNullString(ct)
	d.Type = ptrFromNullString(typ)
	d.NumPages = ptrFromNullInt64(numPages)
	d.FileSize = ptrFromNullInt64(fileSize)
	return d, nil
}

func emailMatchesRule(email, rule string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	rule = strings.ToLower(strings.TrimSpace(rule))
	if email == "" || rule == "" {
		return false
	}
	if strings.HasPrefix(rule, "@") {
		return strings.HasSuffix(email, rule)
	}
	if strings.Contains(rule, "@") {
		return email == rule
	}
	return strings.HasSuffix(email, "@"+rule)
}

func validateRequestText(req goja.BaseRequest) error {
	for _, v := range req.Params {
		if err := dialect.Text(v); err != nil {
			return err
		}
	}
	for _, v := range req.Query {
		if err := dialect.Text(v); err != nil {
			return err
		}
	}
	return validateAnyText(req.Body)
}

func validateAnyText(v any) error {
	switch x := v.(type) {
	case string:
		return dialect.Text(x)
	case []string:
		for _, s := range x {
			if err := dialect.Text(s); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := validateAnyText(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, val := range x {
			if err := dialect.Text(k); err != nil {
				return err
			}
			if err := validateAnyText(val); err != nil {
				return err
			}
		}
	}
	return nil
}

func bodyMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func scalarStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func optStr(v any) *string {
	if v == nil {
		return nil
	}
	s := scalarStr(v)
	if s == "" {
		return nil
	}
	return &s
}

func optInt64(v any) *int64 {
	switch x := v.(type) {
	case nil:
		return nil
	case int:
		n := int64(x)
		return &n
	case int64:
		n := x
		return &n
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		n := int64(x)
		return &n
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return &n
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			n := int64(f)
			return &n
		}
		return nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return &n
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			n := int64(f)
			return &n
		}
		return nil
	default:
		return nil
	}
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		return x != ""
	default:
		return true
	}
}

func decodeStringList(raw string) []string {
	out := make([]string, 0)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	if out == nil {
		out = make([]string, 0)
	}
	return out
}

func ptrFromNullString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}

func ptrFromNullInt64(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	n := ni.Int64
	return &n
}

func nullStrPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func jsonResp(status int, v any) (*goja.Response, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &goja.Response{Status: status, Body: b}, nil
}

func errResp(status int, msg string) (*goja.Response, error) {
	return jsonResp(status, map[string]string{"error": msg})
}

// refusal is errResp for a caller that answers with an error rather than a
// response: the data room's own {"error": …} bytes, carried by the kit the typed
// ops share, which the group's envelope writes back verbatim.
func refusal(status int, msg string) *goja.BundleErr {
	body, _ := json.Marshal(map[string]string{"error": msg})
	return &goja.BundleErr{Status: status, Body: body, Msg: msg}
}
