package once

// The rule every Idempotency-Key surface keeps, held here on the claims table itself.
// These run on SQLite; apps/tel's suite runs the same code on both engines.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	_ "hanzo.ai/cloud/sdk/kit/master"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/tenure"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

const table = "test_keys"

var sending = Act{Kind: "message", Done: "sent"}

// open is a claims table in a store of its own, sealing what a key made or not.
func open(t *testing.T, sealed bool) *Keys {
	t.Helper()
	db, err := locus.Local(namespace.System(), "once", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c, err := tenure.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	fields, err := c.Fields(namespace.System(), "once")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, Schema(table))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return New(db, fields, table, sealed, nil)
}

// counter is an act that makes a numbered thing each time it runs, and the find
// that reads one back.
type counter struct{ n int }

func (c *counter) act(made string) func() (*string, string, error) {
	return func() (*string, string, error) {
		c.n++
		return &made, made, nil
	}
}

func find(made string) (*string, error) { return &made, nil }

func status(err error) int {
	var h *zip.HTTPError
	if errors.As(err, &h) {
		return h.Status
	}
	return 0
}

func TestTheSameRequestUnderOneKeyActsOnce(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		k := open(t, sealed)
		var c counter
		ctx := context.Background()
		first, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1"))
		if err != nil || *first != "m-1" {
			t.Fatalf("sealed=%v first: %v %v", sealed, first, err)
		}
		again, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-2"))
		if err != nil || *again != "m-1" {
			t.Fatalf("sealed=%v repeat answered %v %v, want the first's m-1", sealed, again, err)
		}
		if c.n != 1 {
			t.Fatalf("sealed=%v acted %d times, want 1", sealed, c.n)
		}
	}
}

// A sealed claim keeps no readable trace of what the key made.
func TestASealedClaimKeepsNoPlaintext(t *testing.T) {
	k := open(t, true)
	var c counter
	ctx := context.Background()
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("ana@acme.test")); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := k.db.QueryRow(`SELECT made_id FROM ` + table).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "seal:") || strings.Contains(stored, "ana") {
		t.Fatalf("made_id = %q, want a sealed value", stored)
	}
}

func TestAKeyUsedForAnotherRequestIs409(t *testing.T) {
	k := open(t, false)
	var c counter
	ctx := context.Background()
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("b"), find, c.act("m-2")); status(err) != http.StatusConflict {
		t.Fatalf("another request under the key: %v, want 409", err)
	}
	if c.n != 1 {
		t.Fatalf("acted %d times, want 1", c.n)
	}
}

// A key under which nothing was made is given back, and the next request under it acts.
func TestAKeyThatMadeNothingIsReleased(t *testing.T) {
	k := open(t, false)
	var c counter
	ctx := context.Background()
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("")); err != nil {
		t.Fatal(err)
	}
	again, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-2"))
	if err != nil || *again != "m-2" {
		t.Fatalf("retry after nothing was made: %v %v, want m-2", again, err)
	}
	if c.n != 2 {
		t.Fatalf("acted %d times, want 2", c.n)
	}
}

// A claim held by a request still at work is 409, and nothing is done.
func TestAKeyBeingUsedIs409(t *testing.T) {
	k := open(t, false)
	ctx := context.Background()
	hold(t, k, "acme", "k-1", Facts("a"), time.Now())
	var c counter
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1")); status(err) != http.StatusConflict {
		t.Fatalf("a key being used: %v, want 409", err)
	}
	if c.n != 0 {
		t.Fatalf("acted %d times under a held key, want 0", c.n)
	}
}

// hold writes the claim a request makes before it acts, made at the time given.
func hold(t *testing.T, k *Keys, org, key, facts string, at time.Time) {
	t.Helper()
	if _, err := k.db.Exec(`INSERT INTO `+table+` (org,kind,idem,facts,claimed) VALUES ($1,$2,$3,$4,$5)`,
		org, sending.Kind, key, k.fields.Blind(table, "facts", facts), at.Unix()); err != nil {
		t.Fatal(err)
	}
}

func TestAnotherOrgsKeyIsItsOwn(t *testing.T) {
	k := open(t, false)
	var c counter
	ctx := context.Background()
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1")); err != nil {
		t.Fatal(err)
	}
	got, err := Do(ctx, k, sending, "globex", "k-1", Facts("a"), find, c.act("m-2"))
	if err != nil || *got != "m-2" {
		t.Fatalf("globex under acme's key: %v %v, want its own m-2", got, err)
	}
}

func TestNoStoreRefusesAKeyedRequest(t *testing.T) {
	var c counter
	if _, err := Do(context.Background(), nil, sending, "acme", "k-1", Facts("a"), find, c.act("m-1")); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("no store: %v, want 503", err)
	}
	if _, err := Do(context.Background(), nil, sending, "acme", "", Facts("a"), find, c.act("m-1")); err != nil {
		t.Fatalf("no store, no key: %v, want it to act", err)
	}
	if c.n != 1 {
		t.Fatalf("acted %d times, want 1: the unkeyed request only", c.n)
	}
}

func TestCleanRefusesWhatCannotBeAKey(t *testing.T) {
	for _, v := range []string{strings.Repeat("k", Max+1), "k\x00", "k\n1"} {
		if _, err := Clean("Idempotency-Key", v); status(err) != http.StatusBadRequest {
			t.Fatalf("Clean(%q) = %v, want 400", v, err)
		}
	}
	if got, err := Clean("Idempotency-Key", "  k-1 "); err != nil || got != "k-1" {
		t.Fatalf("Clean trims: %q %v", got, err)
	}
}

// A key that is not UTF-8 cannot be stored on either engine, so no retry of it can
// ever succeed. It is the caller's to fix, and the answer says so: 400, never the
// 503 "try again" a store failure earns.
func TestAKeyThatIsNotUTF8Is400(t *testing.T) {
	if _, err := Clean("Idempotency-Key", "k-\xff"); status(err) != http.StatusBadRequest {
		t.Fatalf("Clean of a key that is not UTF-8: %v, want 400", err)
	}
}

// A request that claimed a key and stopped (a crash, a restart) before it recorded
// anything leaves a claim nobody will settle. Whether it acted is unknown, so the key
// is not given back; a repeat is told, with a code of its own, to find out before
// acting again under a new key.
func TestAStuckClaimIsItsOwn409(t *testing.T) {
	k := open(t, false)
	ctx := context.Background()
	hold(t, k, "acme", "k-1", Facts("a"), time.Now().Add(-Stale-time.Minute))
	var c counter
	_, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1"))
	var h *zip.HTTPError
	if !errors.As(err, &h) || h.Status != http.StatusConflict || h.Code != Stuck {
		t.Fatalf("a stuck claim: %v, want 409 with code %q", err, Stuck)
	}
	if c.n != 0 {
		t.Fatalf("acted %d times under a stuck claim, want 0", c.n)
	}
	// A claim still within Stale is a request at work: 409, without the code.
	hold(t, k, "acme", "k-2", Facts("a"), time.Now())
	_, err = Do(ctx, k, sending, "acme", "k-2", Facts("a"), find, c.act("m-2"))
	if !errors.As(err, &h) || h.Status != http.StatusConflict || h.Code != "" {
		t.Fatalf("a claim at work: %v, want 409 without a code", err)
	}
}

// A client that hangs up while the act is with its provider has not undone the act. What
// the act made is still recorded, so a repeat is answered with it and not told the key is
// stuck, and what it made nothing of is still given back.
func TestARequestThatEndsMidActIsStillRecorded(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		k := open(t, sealed)
		var c counter
		ctx, hangUp := context.WithCancel(context.Background())
		_, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, func() (*string, string, error) {
			hangUp()
			made := "m-1"
			return &made, made, nil
		})
		if err != nil {
			t.Fatalf("sealed=%v first: %v", sealed, err)
		}
		again, err := Do(context.Background(), k, sending, "acme", "k-1", Facts("a"), find, c.act("m-2"))
		if err != nil || *again != "m-1" || c.n != 0 {
			t.Fatalf("sealed=%v repeat answered %v %v after %d acts, want the first's m-1 and none", sealed, again, err, c.n)
		}

		ctx, hangUp = context.WithCancel(context.Background())
		if _, err := Do(ctx, k, sending, "acme", "k-2", Facts("a"), find, func() (*string, string, error) {
			hangUp()
			return nil, "", errors.New("refused")
		}); err == nil {
			t.Fatalf("sealed=%v: a refusal was answered as made", sealed)
		}
		again, err = Do(context.Background(), k, sending, "acme", "k-2", Facts("a"), find, c.act("m-3"))
		if err != nil || *again != "m-3" || c.n != 1 {
			t.Fatalf("sealed=%v retry answered %v %v after %d acts, want the key given back and m-3", sealed, again, err, c.n)
		}
	}
}

// A request that is over when it arrives asks nothing of anyone, and its key is untouched.
func TestARequestOverBeforeItBeginsClaimsNothing(t *testing.T) {
	k := open(t, false)
	var c counter
	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	if _, err := Do(ctx, k, sending, "acme", "k-1", Facts("a"), find, c.act("m-1")); status(err) != http.StatusServiceUnavailable || c.n != 0 {
		t.Fatalf("a finished request: %v after %d acts, want 503 and none", err, c.n)
	}
	got, err := Do(context.Background(), k, sending, "acme", "k-1", Facts("a"), find, c.act("m-2"))
	if err != nil || *got != "m-2" || c.n != 1 {
		t.Fatalf("the next request: %v %v after %d acts, want it to act", got, err, c.n)
	}
}

// Unsure is the stuck answer, said of a send whose provider did not.
func TestUnsureIsTheStuckAnswer(t *testing.T) {
	var he *zip.HTTPError
	if err := Unsure(sending); !errors.As(err, &he) || he.Status != http.StatusConflict || he.Code != Stuck {
		t.Fatalf("Unsure = %v, want 409 %s", err, Stuck)
	}
}
