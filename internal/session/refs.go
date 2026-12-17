package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Caller is the tenant and user a request acts for, as the host verified them.
type Caller struct {
	Org  string
	User string
}

// Ref is a reference to one verified request, issued by the host when it hands the
// request to a child. The child carries it on every stream it opens while serving that
// request (WithRef puts it on a context; Open reads it from there) and can read nothing
// from it: it is unguessable, bound to the app it was issued to, and expires. The host
// resolves it to the Caller itself, so a tenant or user is never a field a child fills in.
type Ref string

// Refs resolves a reference for the app that presents it. The second result is false for
// a reference the host never issued, one issued to another app, or one that has expired.
type Refs interface {
	Resolve(app string, r Ref) (Caller, bool)
}

type refCtx struct{}

// WithRef returns ctx carrying r; a stream opened on it names the request it serves.
func WithRef(ctx context.Context, r Ref) context.Context { return context.WithValue(ctx, refCtx{}, r) }

// RefOf is the reference ctx carries, or "".
func RefOf(ctx context.Context) Ref {
	r, _ := ctx.Value(refCtx{}).(Ref)
	return r
}

// RefTable is the host's record of the requests it has handed to children.
type RefTable struct {
	mu sync.Mutex
	m  map[Ref]refEntry
}

type refEntry struct {
	app     string
	who     Caller
	expires time.Time
}

// NewRefTable returns an empty table.
func NewRefTable() *RefTable { return &RefTable{m: map[Ref]refEntry{}} }

// Issue records that app serves a request for who, for ttl, and returns its reference.
func (t *RefTable) Issue(app string, who Caller, ttl time.Duration) Ref {
	var b [16]byte
	_, _ = rand.Read(b[:])
	r := Ref(hex.EncodeToString(b[:]))
	now := time.Now()
	t.mu.Lock()
	for k, e := range t.m {
		if now.After(e.expires) {
			delete(t.m, k)
		}
	}
	t.m[r] = refEntry{app: app, who: who, expires: now.Add(ttl)}
	t.mu.Unlock()
	return r
}

// Revoke ends a reference when its request ends.
func (t *RefTable) Revoke(r Ref) {
	t.mu.Lock()
	delete(t.m, r)
	t.mu.Unlock()
}

// Resolve implements Refs.
func (t *RefTable) Resolve(app string, r Ref) (Caller, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[r]
	if !ok || e.app != app || time.Now().After(e.expires) {
		return Caller{}, false
	}
	return e.who, true
}
