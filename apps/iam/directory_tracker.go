// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	sdkiam "hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/iam/pkg/model"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
)

const (
	dirChangeKind    = "iam_dir_change"
	dirMetaKind      = "iam_dir_meta"
	dirRetentionKey  = "dirmeta:retention"
	dirCursorPrefix  = "dirchg:"
	dirClockLookback = 2 * time.Second
	dirDefaultLimit  = 500
	dirMaxLimit      = 2000
	dirMaxRetained   = 50000
	dirRetainAge     = 7 * 24 * time.Hour
)

var (
	orgKindName    = orm.New[model.Organization](nil).Kind()
	userKindName   = orm.New[model.User](nil).Kind()
	memberKindName = orm.New[iamschema.Membership](nil).Kind()

	lastCursorNanos atomic.Int64
)

// dirChangeDoc is one durable, credential-free mutation event stored in IAM's
// own orm.DB under kind "iam_dir_change". Its primary-key ID is a globally
// sortable monotonic cursor ("dirchg:<19-digit-unix-nano>-<6-hex>"), so reading
// deltas since a checkpoint uses an indexed PK range scan (orm.After).
type dirChangeDoc struct {
	Cursor string                  `json:"cursor"`
	Kind   string                  `json:"kind"` // "org", "user", "member"
	Op     string                  `json:"op"`   // "upsert", "delete"
	Key    string                  `json:"key"`
	Org    *client.DirectoryOrg    `json:"org,omitempty"`
	User   *client.DirectoryUser   `json:"user,omitempty"`
	Member *client.DirectoryMember `json:"member,omitempty"`
}

// dirRetentionDoc records the oldest cursor still guaranteed to be present in
// iam_dir_change after compaction, allowing gap detection when a consumer's
// checkpoint has fallen behind retained history.
type dirRetentionDoc struct {
	MinCursor string `json:"minCursor"`
	UpdatedAt string `json:"updatedAt"`
}

// nextDirectoryCursor produces a strictly monotonic, fixed-width lexicographically
// sortable cursor safe for concurrent multi-replica writes with zero lock contention.
func nextDirectoryCursor() string {
	return cursorAt(time.Now().UTC().UnixNano(), true)
}

func cursorAt(nanos int64, advance bool) string {
	if advance {
		for {
			prev := lastCursorNanos.Load()
			next := nanos
			if next <= prev {
				next = prev + 1
			}
			if lastCursorNanos.CompareAndSwap(prev, next) {
				nanos = next
				break
			}
		}
	}
	var rnd [3]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s%019d-%s", dirCursorPrefix, nanos, hex.EncodeToString(rnd[:]))
}

// snapshotCursorFloor returns a cursor at the current timestamp with a zero suffix
// so any write occurring at or after snapshot start sorts strictly after it.
func snapshotCursorFloor(now time.Time) string {
	return fmt.Sprintf("%s%019d-000000", dirCursorPrefix, now.UTC().UnixNano())
}

// rewindCursor subtracts delta from the nanosecond prefix of a cursor so
// incremental polling tolerates bounded NTP clock skew across sibling replicas.
// Upserts and deletes are idempotent, so replaying <=2s of overlap is safe.
func rewindCursor(cursor string, delta time.Duration) string {
	if !strings.HasPrefix(cursor, dirCursorPrefix) {
		return ""
	}
	rest := strings.TrimPrefix(cursor, dirCursorPrefix)
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return ""
	}
	nanos, err := strconv.ParseInt(rest[:dash], 10, 64)
	if err != nil {
		return ""
	}
	rewound := nanos - delta.Nanoseconds()
	if rewound < 0 {
		rewound = 0
	}
	return fmt.Sprintf("%s%019d-000000", dirCursorPrefix, rewound)
}

func isValidDirectoryCursor(cursor string) bool {
	if !strings.HasPrefix(cursor, dirCursorPrefix) {
		return false
	}
	rest := strings.TrimPrefix(cursor, dirCursorPrefix)
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 || dash >= len(rest)-1 {
		return false
	}
	_, err := strconv.ParseInt(rest[:dash], 10, 64)
	return err == nil
}

// WrapDirectoryTracker wraps an IAM orm.DB so every Create/Update/Delete of an
// Organization, User, or Membership durably appends a credential-free change
// event and wakes any in-process directory subscriber.
func WrapDirectoryTracker(db orm.DB) orm.DB {
	if db == nil {
		return nil
	}
	if _, already := db.(*dirTrackedDB); already {
		return db
	}
	return &dirTrackedDB{DB: db}
}

type dirTrackedDB struct {
	orm.DB
}

func (d *dirTrackedDB) Put(ctx context.Context, key orm.Key, src any) (orm.Key, error) {
	k, err := d.DB.Put(ctx, key, src)
	if err != nil {
		return k, err
	}
	if ch, ok := buildUpsertChange(k, src); ok {
		d.appendChange(ctx, d.DB, ch)
		sdkiam.NotifyDirectoryChange()
	}
	return k, nil
}

func (d *dirTrackedDB) CreateIfAbsent(ctx context.Context, key orm.Key, src any) (bool, error) {
	created, err := d.DB.CreateIfAbsent(ctx, key, src)
	if err != nil || !created {
		return created, err
	}
	if ch, ok := buildUpsertChange(key, src); ok {
		d.appendChange(ctx, d.DB, ch)
		sdkiam.NotifyDirectoryChange()
	}
	return true, nil
}

func (d *dirTrackedDB) Delete(ctx context.Context, key orm.Key) error {
	pre := captureBeforeDelete(ctx, d.DB, key)
	if err := d.DB.Delete(ctx, key); err != nil {
		return err
	}
	if ch, ok := buildDeleteChange(key, pre); ok {
		d.appendChange(ctx, d.DB, ch)
		sdkiam.NotifyDirectoryChange()
	}
	return nil
}

func (d *dirTrackedDB) RunInTransaction(ctx context.Context, fn func(tx orm.DB) error) error {
	var emitted bool
	err := d.DB.RunInTransaction(ctx, func(tx orm.DB) error {
		tt := &dirTrackedTx{DB: tx}
		if err := fn(tt); err != nil {
			return err
		}
		if err := tt.flush(ctx); err != nil {
			return err
		}
		emitted = len(tt.pending) > 0
		return nil
	})
	if err == nil && emitted {
		sdkiam.NotifyDirectoryChange()
	}
	return err
}

func (d *dirTrackedDB) RunInTransactionWith(ctx context.Context, opts *orm.TxOptions, fn func(tx orm.DB) error) error {
	var emitted bool
	err := d.DB.RunInTransactionWith(ctx, opts, func(tx orm.DB) error {
		tt := &dirTrackedTx{DB: tx}
		if err := fn(tt); err != nil {
			return err
		}
		if err := tt.flush(ctx); err != nil {
			return err
		}
		emitted = len(tt.pending) > 0
		return nil
	})
	if err == nil && emitted {
		sdkiam.NotifyDirectoryChange()
	}
	return err
}

func (d *dirTrackedDB) appendChange(ctx context.Context, target orm.DB, ch dirChangeDoc) {
	if ch.Cursor == "" {
		ch.Cursor = nextDirectoryCursor()
	}
	ckey := target.NewKey(dirChangeKind, ch.Cursor, 0, nil)
	_, _ = target.Put(ctx, ckey, &ch)
}

type dirTrackedTx struct {
	orm.DB
	pending []dirChangeDoc
}

func (t *dirTrackedTx) Put(ctx context.Context, key orm.Key, src any) (orm.Key, error) {
	k, err := t.DB.Put(ctx, key, src)
	if err != nil {
		return k, err
	}
	if ch, ok := buildUpsertChange(k, src); ok {
		t.pending = append(t.pending, ch)
	}
	return k, nil
}

func (t *dirTrackedTx) CreateIfAbsent(ctx context.Context, key orm.Key, src any) (bool, error) {
	created, err := t.DB.CreateIfAbsent(ctx, key, src)
	if err != nil || !created {
		return created, err
	}
	if ch, ok := buildUpsertChange(key, src); ok {
		t.pending = append(t.pending, ch)
	}
	return true, nil
}

func (t *dirTrackedTx) Delete(ctx context.Context, key orm.Key) error {
	pre := captureBeforeDelete(ctx, t.DB, key)
	if err := t.DB.Delete(ctx, key); err != nil {
		return err
	}
	if ch, ok := buildDeleteChange(key, pre); ok {
		t.pending = append(t.pending, ch)
	}
	return nil
}

func (t *dirTrackedTx) RunInTransaction(_ context.Context, fn func(tx orm.DB) error) error {
	return fn(t)
}

func (t *dirTrackedTx) RunInTransactionWith(_ context.Context, _ *orm.TxOptions, fn func(tx orm.DB) error) error {
	return fn(t)
}

func (t *dirTrackedTx) flush(ctx context.Context) error {
	for i := range t.pending {
		ch := t.pending[i]
		ch.Cursor = nextDirectoryCursor()
		ckey := t.DB.NewKey(dirChangeKind, ch.Cursor, 0, nil)
		if _, err := t.DB.Put(ctx, ckey, &ch); err != nil {
			return err
		}
	}
	return nil
}

func projectOrg(o *model.Organization) (dirChangeDoc, bool) {
	if o == nil || o.Name == "" || o.Owner != authz.AdminOrg {
		return dirChangeDoc{}, false
	}
	org := client.DirectoryOrg{
		Name:    o.Name,
		Display: o.DisplayName,
		Created: o.CreatedTime,
	}
	return dirChangeDoc{
		Kind: "org",
		Op:   "upsert",
		Key:  o.Name,
		Org:  &org,
	}, true
}

func projectUser(u *model.User) (dirChangeDoc, bool) {
	if u == nil || u.Name == "" || u.Owner == "" {
		return dirChangeDoc{}, false
	}
	key := u.Owner + "/" + u.Name
	if u.IsDeleted {
		return dirChangeDoc{
			Kind: "user",
			Op:   "delete",
			Key:  key,
		}, true
	}
	user := client.DirectoryUser{
		ID:         u.Id,
		Owner:      u.Owner,
		Name:       u.Name,
		Email:      u.Email,
		Verified:   u.EmailVerified,
		Display:    u.DisplayName,
		Type:       u.Type,
		Tag:        u.Tag,
		Created:    u.CreatedTime,
		LastSignin: u.LastSigninTime,
		Admin:      u.IsAdmin,
		Forbidden:  u.IsForbidden,
	}
	return dirChangeDoc{
		Kind: "user",
		Op:   "upsert",
		Key:  key,
		User: &user,
	}, true
}

func projectMember(g *iamschema.Membership) (dirChangeDoc, bool) {
	if g == nil || g.User == "" || g.Org == "" {
		return dirChangeDoc{}, false
	}
	m := client.DirectoryMember{User: g.User, Org: g.Org, Role: g.Role}
	return dirChangeDoc{
		Kind:   "member",
		Op:     "upsert",
		Key:    memberKey(m),
		Member: &m,
	}, true
}

func memberKey(m client.DirectoryMember) string {
	return m.User + "|" + m.Org + "|" + m.Role
}

func buildUpsertChange(key orm.Key, src any) (dirChangeDoc, bool) {
	if key == nil {
		return dirChangeDoc{}, false
	}
	switch key.Kind() {
	case orgKindName:
		switch v := src.(type) {
		case *model.Organization:
			return projectOrg(v)
		case model.Organization:
			return projectOrg(&v)
		}
	case userKindName:
		switch v := src.(type) {
		case *model.User:
			return projectUser(v)
		case model.User:
			return projectUser(&v)
		}
	case memberKindName:
		switch v := src.(type) {
		case *iamschema.Membership:
			return projectMember(v)
		case iamschema.Membership:
			return projectMember(&v)
		}
	}
	return dirChangeDoc{}, false
}

func captureBeforeDelete(ctx context.Context, db orm.DB, key orm.Key) any {
	if key == nil {
		return nil
	}
	switch key.Kind() {
	case orgKindName:
		o := orm.New[model.Organization](db)
		if err := db.Get(ctx, key, o); err == nil {
			return o
		}
	case userKindName:
		u := orm.New[model.User](db)
		if err := db.Get(ctx, key, u); err == nil {
			return u
		}
	case memberKindName:
		g := orm.New[iamschema.Membership](db)
		if err := db.Get(ctx, key, g); err == nil {
			return g
		}
	}
	return nil
}

func buildDeleteChange(key orm.Key, pre any) (dirChangeDoc, bool) {
	if key == nil {
		return dirChangeDoc{}, false
	}
	switch key.Kind() {
	case orgKindName:
		if o, ok := pre.(*model.Organization); ok && o != nil && o.Name != "" {
			if o.Owner != "" && o.Owner != authz.AdminOrg {
				return dirChangeDoc{}, false
			}
			return dirChangeDoc{Kind: "org", Op: "delete", Key: o.Name}, true
		}
		id := key.StringID()
		if owner, name, ok := strings.Cut(id, "/"); ok {
			if owner != authz.AdminOrg {
				return dirChangeDoc{}, false
			}
			return dirChangeDoc{Kind: "org", Op: "delete", Key: name}, true
		}
		if id != "" {
			return dirChangeDoc{Kind: "org", Op: "delete", Key: id}, true
		}
	case userKindName:
		if u, ok := pre.(*model.User); ok && u != nil && u.Owner != "" && u.Name != "" {
			return dirChangeDoc{Kind: "user", Op: "delete", Key: u.Owner + "/" + u.Name}, true
		}
		if id := key.StringID(); strings.Contains(id, "/") {
			return dirChangeDoc{Kind: "user", Op: "delete", Key: id}, true
		}
	case memberKindName:
		if g, ok := pre.(*iamschema.Membership); ok && g != nil && g.User != "" && g.Org != "" {
			m := client.DirectoryMember{User: g.User, Org: g.Org, Role: g.Role}
			return dirChangeDoc{Kind: "member", Op: "delete", Key: memberKey(m), Member: &m}, true
		}
	}
	return dirChangeDoc{}, false
}

// readRetentionMin returns the oldest cursor guaranteed to exist in iam_dir_change.
func readRetentionMin(ctx context.Context, db orm.DB) string {
	var meta dirRetentionDoc
	if err := db.Get(ctx, db.NewKey(dirMetaKind, dirRetentionKey, 0, nil), &meta); err != nil {
		return ""
	}
	return meta.MinCursor
}

// pruneDirectoryChanges compacts retained change events older than maxAge or
// exceeding maxKeep, advancing the retention floor so lagging consumers detect
// the gap and request a clean snapshot reset.
func pruneDirectoryChanges(ctx context.Context, db orm.DB, maxAge time.Duration, maxKeep int) (int, error) {
	if db == nil {
		return 0, nil
	}
	if maxAge <= 0 {
		maxAge = dirRetainAge
	}
	if maxKeep <= 0 {
		maxKeep = dirMaxRetained
	}
	cutoff := snapshotCursorFloor(time.Now().UTC().Add(-maxAge))
	q, err := orm.After(db.Query(dirChangeKind), "")
	if err != nil {
		return 0, err
	}
	var docs []*dirChangeDoc
	keys, err := q.Limit(maxKeep+1000).GetAll(ctx, &docs)
	if err != nil {
		return 0, err
	}
	excess := len(keys) - maxKeep
	var toDelete []orm.Key
	var lastDeleted string
	for i, k := range keys {
		id := k.StringID()
		if i < excess || id < cutoff {
			toDelete = append(toDelete, k)
			lastDeleted = id
		}
	}
	if len(toDelete) == 0 {
		return 0, nil
	}
	meta := dirRetentionDoc{
		MinCursor: lastDeleted,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if _, err := db.Put(ctx, db.NewKey(dirMetaKind, dirRetentionKey, 0, nil), &meta); err != nil {
		return 0, err
	}
	deleted := 0
	for _, k := range toDelete {
		if err := db.Delete(ctx, k); err == nil {
			deleted++
		}
	}
	return deleted, nil
}
