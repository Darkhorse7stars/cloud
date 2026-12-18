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
// A claim is released when nothing was sent under it (every recipient failed), so
// the same key can be tried again. One under which anything was sent is kept, with
// every recipient's outcome: the message is real whatever happens next, and a repeat
// answers exactly what the first send did.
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
	"sync"
	"time"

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

// keyed sends at most once per (org, key). With no key it only sends.
func (s *service) keyed(ctx context.Context, org, key, facts string, send func() *notifyDelivery) (*notifyDelivery, error) {
	var keys *once.Keys
	if key != "" {
		keys = s.getKeys()
	}
	return once.Do(ctx, keys, sending, org, key, facts,
		func(made string) (*notifyDelivery, error) {
			var items []notifyOutcome
			if err := json.Unmarshal([]byte(made), &items); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "this message was sent and its answer could not be read")
			}
			return &notifyDelivery{Items: items}, nil
		},
		func() (*notifyDelivery, string, error) {
			out := send()
			for _, o := range out.Items {
				if o.Status == "sent" {
					// A slice of plain string fields always marshals.
					raw, _ := json.Marshal(out.Items)
					return out, string(raw), nil
				}
			}
			return out, "", nil
		})
}
