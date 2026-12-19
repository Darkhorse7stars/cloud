package notify

// once.go — a send that may arrive twice goes out once.
//
// A caller that loses the answer to "send this" (a timeout, a 502, a dropped
// connection) cannot know whether the message left. Retrying blind sends it twice;
// not retrying may send nothing. The Idempotency-Key header lets it retry safely, by
// the one rule sdk/once keeps for every surface that honours the header (tel's calls
// and messages too):
//
//   - The first request under a key claims it BEFORE any provider is asked.
//   - A repeat with the same request is answered with the first one's outcome and
//     sends nothing.
//   - The same key with another request is 409.
//   - A key is one org's: the claim is keyed by the org the validated principal acts
//     in, so another org sending the same key meets its own claim.
//
// A claim is released only when the message provably did not leave: no account was
// configured, the credentials were missing, the provider could not be opened, or the
// provider answered with a refusal of the request (a 4xx). One under which anything
// was sent is kept, with every recipient's outcome: the message is real whatever
// happens next, and a repeat answers exactly what the first send did.
//
// One under which nothing was confirmed sent but a provider was reached and did not
// answer (a timeout, a dropped connection, a 5xx) is kept as well: that recipient's
// status is "unknown", for the provider may have delivered and the answer was lost. A
// repeat is 409 with code idempotency_key_stuck and sends nothing; the caller finds out
// whether it arrived. Releasing it would send the message a second time exactly when
// the first one got through. In a batch where another recipient was sent, the answer
// is the batch's, each recipient with its own status, "unknown" among them.
//
// The outcome is SEALED to its claim's row, bound to the deployment's master: it
// names the providers' reasons for a failure, which can carry an address.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kevinburke/rest/resterror"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/once"
	"hanzo.ai/cloud/sdk/tenure"
	"hanzo.ai/namespace"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// subsystem names the store in the system namespace; manifest.SQLStores lists it.
const subsystem = "notify"

// keysTable holds the Idempotency-Key claims, one row per (org, kind, key).
const keysTable = "notify_keys"

// sending is what a key guards here: one message, sent. Every route claims under
// it, so one key names one send whichever route it came in on.
var sending = once.Act{Kind: "message", Done: "sent"}

// store holds the claims Idempotency-Keys make.
type store struct {
	db   *sql.DB
	keys *once.Keys
}

// openStore opens the claims under dir. master is cloud.Deps.MasterKey; with none
// the store does not open, so no outcome is ever written in the clear.
func openStore(dir string, master []byte, log luxlog.Logger) (*store, error) {
	c, err := tenure.NewCipher(master)
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	if dir == "" {
		return nil, errors.New("notify: empty DataDir")
	}
	fields, err := c.Fields(namespace.System(), subsystem)
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	return locus.Use(context.Background(), log, namespace.System(), subsystem, dir, func(db *sql.DB) (*store, error) {
		if err := migrate(db); err != nil {
			return nil, err
		}
		return &store{db: db, keys: once.New(db, fields, keysTable, true, log)}, nil
	})
}

func (s *store) Close() error { return s.db.Close() }

// opened is the claims store opened lazily on first keyed send, for Shutdown to close.
var (
	openedMu sync.Mutex
	opened   *store
)

// getKeys opens the Idempotency-Key claims store lazily on first keyed send so
// booting the embedded notify capability opens zero SQL connections at idle.
func (s *service) getKeys() *once.Keys {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	if s.keys != nil {
		return s.keys
	}
	if s.dataDir == "" {
		return nil
	}
	st, err := openStore(s.dataDir, s.masterKey, s.log)
	if err != nil {
		if s.log != nil {
			s.log.Error("notify: Idempotency-Key store not open; a keyed send is refused", "err", err)
		}
		return nil
	}
	s.keys = st.keys
	openedMu.Lock()
	if opened != nil {
		_ = opened.Close()
	}
	opened = st
	openedMu.Unlock()
	return s.keys
}

// Shutdown closes the claims store. A process that mounted none has nothing to close.
func Shutdown() error {
	openedMu.Lock()
	st := opened
	opened = nil
	openedMu.Unlock()
	if st == nil {
		return nil
	}
	return st.Close()
}

// migrate creates the claims table. Idempotent (IF NOT EXISTS).
func migrate(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, once.Schema(keysTable))
		return err
	})
}

// kept is what a claim records of its send: the account it went through and the
// outcome of every recipient. The first form of the record was the outcomes alone.
type kept struct {
	Account string          `json:"account"`
	Items   []notifyOutcome `json:"items"`
}

// attempt is what one keyed send did: its delivery and the account it used.
type attempt struct {
	out     *notifyDelivery
	account string
}

// keyed sends at most once per (org, key). With no key it only sends.
//
// send answers an error when nothing was asked of any provider and the send could not
// be refused in words (the credentials could not be read): the claim is given back.
func (s *service) keyed(ctx context.Context, org, key, facts string, send func() (attempt, error)) (*notifyDelivery, error) {
	if key == "" {
		a, err := send()
		return a.out, err
	}
	return once.Do(ctx, s.getKeys(), sending, org, key, facts,
		func(made string) (*notifyDelivery, error) {
			var rec kept
			if strings.HasPrefix(made, "[") {
				if err := json.Unmarshal([]byte(made), &rec.Items); err != nil {
					return nil, zip.Errorf(http.StatusInternalServerError, "this message was sent and its answer could not be read")
				}
			} else if err := json.Unmarshal([]byte(made), &rec); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "this message was sent and its answer could not be read")
			}
			if !slices.ContainsFunc(rec.Items, sent) && slices.ContainsFunc(rec.Items, unknown) {
				return nil, once.Unsure(sending)
			}
			return &notifyDelivery{Items: rec.Items}, nil
		},
		func() (*notifyDelivery, string, error) {
			a, err := send()
			if err != nil {
				return nil, "", err
			}
			switch {
			case slices.ContainsFunc(a.out.Items, sent):
				return a.out, record(a), nil
			case slices.ContainsFunc(a.out.Items, unknown):
				return nil, record(a), once.Unsure(sending)
			}
			return a.out, "", nil
		})
}

// What a recipient's outcome says of the message: it left, it did not, or it may have.
const (
	statusSent    = "sent"
	statusFailed  = "failed"
	statusUnknown = "unknown"
)

func sent(o notifyOutcome) bool    { return o.Status == statusSent }
func unknown(o notifyOutcome) bool { return o.Status == statusUnknown }

// record is the claim's text for a send. A slice of plain string fields always marshals.
func record(a attempt) string {
	raw, _ := json.Marshal(kept{Account: a.account, Items: a.out.Items})
	return string(raw)
}

// unsent marks a failure that left the message unsent: it happened before any provider
// was asked, or the provider answered by refusing the request. A failure not marked
// and not recognised by declined may have followed a delivery.
type unsent struct{ err error }

func (u unsent) Error() string { return u.err.Error() }
func (u unsent) Unwrap() error { return u.err }

// errCredentials is a credential read the store failed. It is never a missing key: a
// send that could not read an account's credentials must not carry on to another.
var errCredentials = zip.Errorf(http.StatusServiceUnavailable, "notify: credentials could not be read, try again")

// declined says err is a refusal, so the message did not leave: one made before any
// provider was asked (unsent, errCredentials), or the provider's own answer of a 4xx.
// Any other failure after a provider was asked (a timeout, a dropped connection, a
// 5xx, an error whose cause is not known) may have followed a delivery, and is not.
// An error that joins several failures is declined only when every one of them is: one
// account refusing says nothing of another that timed out.
func declined(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case unsent:
		return true
	case *resterror.Error:
		return e.Status >= 400 && e.Status < 500
	case interface{ Unwrap() []error }:
		all := e.Unwrap()
		return len(all) > 0 && !slices.ContainsFunc(all, func(c error) bool { return !declined(c) })
	case interface{ Unwrap() error }:
		return declined(e.Unwrap())
	}
	// twilioemail words its refusal in text, and nothing else it returns starts so.
	return err == errCredentials || strings.HasPrefix(err.Error(), "twilio email endpoint returned status 4")
}

// refused is the delivery of a send that no provider was asked to make: every
// recipient failed, for the reason err gives.
func refused(to []string, err error) *notifyDelivery {
	items := make([]notifyOutcome, len(to))
	for i := range items {
		items[i] = notifyOutcome{MessageID: newMessageID(), Status: statusFailed, Error: err.Error()}
	}
	return &notifyDelivery{Items: items}
}
