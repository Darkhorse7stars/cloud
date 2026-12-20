package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const activityPilotEnv = "CLOUD_LINK_ACTIVITY_PILOT_ORG"

var activityID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

type activityEvent struct {
	// EventID is the stable original Muse run record ID, not a copied envelope ID.
	EventID string `json:"eventId" required:"true"`
	// SessionID is the original session ID, even when resumed on another device.
	SessionID string `json:"sessionId" required:"true"`
	// OccurredMS is the original event time in UTC Unix milliseconds.
	OccurredMS int64 `json:"occurredMs" required:"true"`
}

type activityBatch struct {
	// LinkID selects the caller's existing active Muse provider account and device.
	LinkID string `json:"linkId" required:"true"`
	// Consent is ignored. Consent is the account's own, recorded by POST /v1/link/activity/consent,
	// and an import without it is refused whatever a batch asserts.
	Consent bool `json:"consent"`
	// Events contains at most 100 metadata-only events; other fields are refused.
	Events []activityEvent `json:"events" required:"true"`
}

type activityReceipt struct {
	// Inserted counts new event IDs committed by this batch.
	Inserted int64 `json:"inserted"`
	// Duplicate counts already committed events whose identity and time match.
	Duplicate int64 `json:"duplicate"`
	// Watermark is an immutable read cutoff for this subject.
	Watermark int64 `json:"watermark"`
}

type activityQuery struct {
	// Start is the inclusive UTC Unix millisecond lower bound.
	Start int64 `query:"start" json:"start"`
	// End is the exclusive UTC Unix millisecond upper bound (at most 366 days after start).
	End int64 `query:"end" json:"end"`
	// Watermark is the decimal snapshot cutoff returned by an earlier read; omit to take the current cutoff.
	Watermark string `query:"watermark" json:"watermark,omitempty"`
}

type activitySummary struct {
	// HasCoverage is false when no event is known for this range; this is not proof of no activity.
	HasCoverage bool `json:"hasCoverage"`
	// Start and End are inclusive and exclusive Unix millisecond bounds.
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	// Watermark is the immutable cutoff used for these counters.
	Watermark int64 `json:"watermark"`
	// Events counts distinct native Muse events.
	Events int64 `json:"events"`
	// Sessions counts distinct original Muse sessions.
	Sessions int64 `json:"sessions"`
	// Devices counts devices that reported at least one included event.
	Devices int64 `json:"devices"`
}

func (o ops) activityScope(ctx context.Context) (string, string, error) {
	org, subject, err := scope(ctx)
	if err != nil {
		return "", "", err
	}
	if org != o.s.State.activityPilotOrg || o.s.State.activityPilotOrg == "" {
		return "", "", zip.ErrNotFound("activity pilot not available")
	}
	return org, subject, nil
}

func decodeActivityBody(body []byte, now time.Time) (activityBatch, error) {
	if len(body) > 40*1024 {
		return activityBatch{}, zip.ErrBadRequest("activity batch is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var batch activityBatch
	if dec.Decode(&batch) != nil || dec.Decode(new(any)) != io.EOF {
		return batch, zip.ErrBadRequest("invalid activity batch; only the documented metadata fields are accepted")
	}
	if !activityID.MatchString(batch.LinkID) || len(batch.Events) == 0 || len(batch.Events) > 100 {
		return batch, zip.ErrBadRequest("activity batch needs a link ID and 1–100 events")
	}
	for _, ev := range batch.Events {
		if !activityID.MatchString(ev.EventID) || !activityID.MatchString(ev.SessionID) ||
			ev.OccurredMS < now.AddDate(-2, 0, 0).UnixMilli() || ev.OccurredMS > now.Add(time.Minute).UnixMilli() {
			return batch, zip.ErrBadRequest("activity event needs native event/session IDs and a recent valid timestamp")
		}
	}
	return batch, nil
}

// ReportActivity imports explicitly opted-in metadata from an active Muse
// link in a configured pilot org. Device observations affect source coverage,
// not event or session identity. No prompts, logs or usage counters are accepted.
func (o ops) reportActivity(ctx context.Context, _ *activityBatch) (*activityReceipt, error) {
	org, subject, err := o.activityScope(ctx)
	if err != nil {
		return nil, err
	}
	// Recheck the original body to refuse unknown fields, rather than allowing
	// the generic typed binder to drop them silently. Do not log rejected values.
	req, ok := cloud.Request(ctx)
	if !ok || req == nil {
		return nil, zip.ErrBadRequest("activity import requires an HTTP JSON body")
	}
	batch, err := decodeActivityBody(req.Body(), time.Now())
	if err != nil {
		return nil, err
	}
	out, err := o.s.State.store.writeActivity(ctx, org, subject, batch.LinkID, batch.Events, time.Now())
	switch {
	case err == nil:
		return &out, nil
	case errors.Is(err, errActivityConsent):
		return nil, zip.ErrForbidden(errActivityConsent.Error())
	case errors.Is(err, errActivityLink):
		return nil, zip.ErrNotFound(errActivityLink.Error())
	case errors.Is(err, errActivityConflict):
		return nil, zip.ErrConflict(errActivityConflict.Error())
	case errors.Is(err, errActivityCapacity):
		return nil, zip.ErrConflict(errActivityCapacity.Error())
	default:
		return nil, zip.ErrInternal("activity write was not committed")
	}
}

// ActivitySummary reads the caller's own pilot counters at a fixed watermark.
// A missing feed is labeled as missing coverage, never inferred from billing.
func (o ops) activitySummary(ctx context.Context, in *activityQuery) (*activitySummary, error) {
	org, subject, err := o.activityScope(ctx)
	if err != nil {
		return nil, err
	}
	if in.Start < 0 || in.End <= in.Start || in.End-in.Start > (366*24*time.Hour).Milliseconds() {
		return nil, zip.ErrBadRequest("provide a positive range of at most 366 days in UTC Unix milliseconds")
	}
	// The typed query binder does not populate optional integer pointers.
	// A string preserves the distinction between omission and "0".
	var requested *int64
	if in.Watermark != "" {
		n, err := strconv.ParseInt(in.Watermark, 10, 64)
		if err != nil || n < 0 {
			return nil, zip.ErrBadRequest(errActivityWatermark.Error())
		}
		requested = &n
	}
	out, err := o.s.State.store.readActivity(ctx, org, subject, time.UnixMilli(in.Start), time.UnixMilli(in.End), requested, time.Now())
	if errors.Is(err, errActivityWatermark) {
		return nil, zip.ErrBadRequest(errActivityWatermark.Error())
	}
	if err != nil {
		return nil, zip.ErrInternal("activity read unavailable")
	}
	out.Start, out.End = in.Start, in.End
	return &out, nil
}

type activityConsent struct {
	// Consented is true once this account's consent is recorded.
	Consented bool `json:"consented"`
	// GrantedMs is when the server recorded the consent, in UTC Unix milliseconds.
	GrantedMs int64 `json:"grantedMs"`
	// RetentionDays is how long an imported event is kept from the moment it is stored.
	RetentionDays int `json:"retentionDays"`
}

type activityErasure struct {
	// Events counts the events removed.
	Events int64 `json:"events"`
	// Devices counts the device observations removed.
	Devices int64 `json:"devices"`
}

// supporting refuses a support session: consent and erasure are the person's, made signed in as themselves.
func supporting(ctx context.Context) error {
	if principal.ActFrom(ctx).Sub != "" {
		return zip.ErrForbidden("a support session cannot consent or erase: the person does that signed in as themselves")
	}
	return nil
}

// recordActivity appends one audit record for a consent or an erasure. A process holding no
// trail refuses: the consent or erasure is not made.
func (o ops) recordActivity(ctx context.Context, org, subject, action string, after map[string]any) error {
	if o.s.State.audit == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "the audit trail is unavailable")
	}
	raw, _ := json.Marshal(after)
	if _, err := o.s.State.audit.Append(ctx, audit.Record{
		Actor:    audit.Actor{Org: org, Sub: subject},
		Action:   action,
		Resource: audit.Resource{Type: "link_activity", ID: subject},
		Auth:     audit.AuthContext{Method: "session"},
		Outcome:  audit.Outcome{Result: "success", Status: http.StatusOK},
		After:    audit.Redact(raw),
	}); err != nil {
		o.s.Log.Error("link activity: audit write failed", "org", org, "action", action, "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "the audit trail could not record this")
	}
	return nil
}

// GrantActivityConsent records the signed-in person's consent to import Muse activity metadata.
//
// The server records it, audited, and an import is accepted only for an account that has it.
// Asserting consent in a batch grants nothing. Imported events are kept for 90 days from the
// moment they are stored. Granting again is a no-op that returns the first grant. A support
// session cannot grant it.
func (o ops) grantActivityConsent(ctx context.Context, _ *noIn) (*activityConsent, error) {
	org, subject, err := o.activityScope(ctx)
	if err != nil {
		return nil, err
	}
	if err := supporting(ctx); err != nil {
		return nil, err
	}
	at, err := o.s.State.store.grantActivityConsent(ctx, org, subject, time.Now(), func(ctx context.Context) error {
		return o.recordActivity(ctx, org, subject, "link.activity.consent", map[string]any{"retentionDays": int(activityRetention / (24 * time.Hour))})
	})
	if err != nil {
		var he *zip.HTTPError
		if errors.As(err, &he) {
			return nil, err
		}
		return nil, zip.ErrInternal("consent was not recorded")
	}
	return &activityConsent{Consented: true, GrantedMs: at, RetentionDays: int(activityRetention / (24 * time.Hour))}, nil
}

// EraseActivity deletes everything the signed-in person imported, and their consent.
//
// It removes every event and device observation under the caller's own org and subject, and the
// consent the imports rested on, then audits the erasure with the counts. Nothing of another
// subject or org is reachable. Erasing nothing answers zeros. Imports are refused again until
// consent is granted anew. A support session cannot erase.
func (o ops) eraseActivity(ctx context.Context, _ *noIn) (*activityErasure, error) {
	org, subject, err := o.activityScope(ctx)
	if err != nil {
		return nil, err
	}
	if err := supporting(ctx); err != nil {
		return nil, err
	}
	out, err := o.s.State.store.eraseActivity(ctx, org, subject, func(ctx context.Context, n activityErased) error {
		return o.recordActivity(ctx, org, subject, "link.activity.erase", map[string]any{"events": n.Events, "devices": n.Devices})
	})
	if err != nil {
		var he *zip.HTTPError
		if errors.As(err, &he) {
			return nil, err
		}
		return nil, zip.ErrInternal("erase was not committed")
	}
	return &activityErasure{Events: out.Events, Devices: out.Devices}, nil
}

// purgeLoop removes events past retention every hour until ctx ends.
func (o ops) purgeLoop(ctx context.Context) {
	for {
		n, err := o.s.State.store.purgeActivity(ctx, time.Now().Add(-activityRetention))
		switch {
		case err != nil && ctx.Err() == nil:
			o.s.Log.Error("link activity: purge failed", "err", err)
		case n > 0:
			o.s.Log.Info("link activity: purged events past retention", "events", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}
