// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	luxlog "lux.network/log"
)

// A job's sender is a fact the gate signs, not a field a client writes.
//
// `_submitter` is what a worker reads to learn whose job it has, and what the gate
// reads at a claim to learn whose authority the job runs under. Anything that can
// put a row in the engine without passing the gate (a row sent before the gate was
// deployed, a writer that never went through it) can write that field too, and a
// worker that trusts it hands the writer the machine of whoever it names. So the
// gate seals what it admits: an HMAC over the sender, the org, the job's type, its
// queue and its input, written beside the sender as `_stamp`. A claim, a bridge and a
// report take a sender only from a row whose seal checks; a row whose seal does not is
// one the gate did not admit, whatever it says about its sender.
//
// The key is derived from the process master (Deps.MasterKey), the one key every
// replica of a deployment shares, so what one replica admits another claims. With none
// there is nothing to seal with and nothing to check against: work that needs a sender
// is refused when it is sent, and a job already on a queue is put back unread.

const (
	// sealed is the input field that carries the seal.
	sealed = "_stamp"
	// vouch is the field a claim's answer carries, set by the gate beside the engine's own
	// fields: the sender of a job whose seal checked. Nothing a client sends reaches it,
	// because it is not a field of the job.
	vouched = "vouched"
)

// sealKey signs and checks seals. A test sets it, and Use sets it from the master.
var sealKey []byte

// sealKeyOf derives the signing key from the deployment's master, so the master itself
// never signs anything.
func sealKeyOf(master []byte) []byte {
	if len(master) == 0 {
		return nil
	}
	m := hmac.New(sha256.New, master)
	m.Write([]byte("hanzo.ai/cloud/apps/workflow seal/1"))
	return m.Sum(nil)
}

var (
	// errNoSeal: the deployment has no key, so no seal can be made or checked.
	errNoSeal = errors.New("workflow: no key to seal a job's sender with")
	// errUnsealed: the job carries no `_stamp` at all, so no gate sealed it.
	errUnsealed = errors.New("workflow: the job carries no seal")
	// errBadSeal: the job carries a `_stamp` and it does not check: another deployment's
	// key, a master that rotated, or a forgery. The three look alike from here.
	errBadSeal = errors.New("workflow: the job's seal does not check")
)

// essence is the input a seal covers: an object read the way the engine reads it (into
// a generic value, so a row it stored and wrote back reads as what was sent) without the
// two fields the gate writes, and written with its keys in order. It answers false for
// an input that is not an object.
func essence(input json.RawMessage) ([]byte, bool) {
	m := map[string]any{}
	if t := bytes.TrimSpace(input); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if json.Unmarshal(t, &m) != nil || m == nil {
			return nil, false
		}
	}
	delete(m, submitter)
	delete(m, sealed)
	b, err := json.Marshal(m)
	return b, err == nil
}

// tagOf is the seal over a sender and a job: its org, type, queue and essence. Each part
// is written with its length, so no two jobs share a message.
func tagOf(org, sub, typ, queue string, ess []byte) ([]byte, error) {
	if sealKey == nil {
		return nil, errNoSeal
	}
	mac := hmac.New(sha256.New, sealKey)
	for _, part := range [][]byte{
		[]byte(org), []byte(sub), []byte(typ),
		[]byte(cmp.Or(strings.ToLower(strings.TrimSpace(queue)), "default")), ess,
	} {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(part)))
		mac.Write(n[:])
		mac.Write(part)
	}
	return mac.Sum(nil), nil
}

// seal is input as the worker will read it: an object whose `_submitter` is user and
// whose `_stamp` is the gate's seal over it, whatever the body said of either, and with
// neither when there is no user to name. Input that is not an object cannot carry a
// seal, so work for a machine may not be.
func seal(org, user, typ, queue string, input json.RawMessage) (json.RawMessage, *refusal) {
	m := map[string]json.RawMessage{}
	if t := bytes.TrimSpace(input); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if err := json.Unmarshal(t, &m); err != nil || m == nil {
			return nil, refused(http.StatusBadRequest, "input must be a JSON object for work addressed to a host")
		}
	}
	for k := range m {
		if strings.EqualFold(k, submitter) || strings.EqualFold(k, sealed) {
			delete(m, k)
		}
	}
	if user != "" {
		plain, err := marshal(m)
		if err != nil {
			return nil, refused(http.StatusBadRequest, "input is not JSON")
		}
		ess, ok := essence(plain)
		if !ok {
			return nil, refused(http.StatusBadRequest, "input is not JSON")
		}
		tag, err := tagOf(org, user, typ, queue, ess)
		if err != nil {
			return nil, refused(http.StatusServiceUnavailable, "the gate has no key to seal this job with")
		}
		m[submitter], _ = marshal(user)
		m[sealed], _ = marshal(hex.EncodeToString(tag))
	}
	b, err := marshal(m)
	if err != nil {
		return nil, refused(http.StatusBadRequest, "input is not JSON")
	}
	return b, nil
}

// scrub is input with the fields the gate writes taken out, for work the gate does not
// address to a machine, and whether it changed anything. Nothing a client sent may look
// like the gate's word on a row, wherever the row is.
func scrub(input json.RawMessage) (json.RawMessage, bool) {
	m := map[string]json.RawMessage{}
	if t := bytes.TrimSpace(input); len(t) == 0 || json.Unmarshal(t, &m) != nil || m == nil {
		return input, false
	}
	changed := false
	for k := range m {
		if strings.EqualFold(k, submitter) || strings.EqualFold(k, sealed) {
			delete(m, k)
			changed = true
		}
	}
	if !changed {
		return input, false
	}
	b, err := marshal(m)
	if err != nil {
		return input, false
	}
	return b, true
}

// vouch is the sender of a job whose seal checks: the one the gate admitted it for. A
// deployment with no key answers errNoSeal, a job with no `_stamp` errUnsealed, and a job
// whose `_stamp` does not check errBadSeal.
func vouch(org, typ, queue string, input json.RawMessage) (string, error) {
	if sealKey == nil {
		return "", errNoSeal
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil || len(m[sealed]) == 0 {
		return "", errUnsealed
	}
	var sub, sig string
	if json.Unmarshal(m[submitter], &sub) != nil || json.Unmarshal(m[sealed], &sig) != nil || sub == "" || sig == "" {
		return "", errBadSeal
	}
	got, err := hex.DecodeString(sig)
	ess, ok := essence(input)
	if err != nil || !ok {
		return "", errBadSeal
	}
	want, err := tagOf(org, sub, typ, queue, ess)
	if err != nil {
		return "", err
	}
	if !hmac.Equal(got, want) {
		return "", errBadSeal
	}
	return sub, nil
}

// alarm says in the log and in the audit trail that a job's seal does not check. The job
// is put back and not cancelled: a seal that fails is as likely to be a replica holding
// another key, or a master that rotated, as a forgery, and cancelling is the one answer
// that cannot be taken back, so a mismatched key must never empty a queue. A job that
// carries no `_stamp` at all is not in doubt, and is cancelled.
func alarm(ctx context.Context, c who, queue, typ, why string) {
	luxlog.Default().New("subsystem", "workflow").Error("a job's seal does not check: it was put back, not run",
		"org", c.org, "queue", queue, "type", typ)
	record(ctx, c, "claim.seal", queue, named(typ), grant{}, nil, refused(http.StatusConflict, why))
}
