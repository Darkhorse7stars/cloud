package device

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/rendezvous"
	"hanzo.ai/cloud/sdk/secret"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

const (
	// interval is the heartbeat period the reply asks for, in seconds.
	interval = 30
	// level is what a source reports. Slice 1 has one level; usage is not here.
	level = "metadata"
	// online is how long after a heartbeat a source still reads online.
	online = 90 * time.Second
	// skew is how far a heartbeat's signed `at` may sit from the server clock.
	skew = 5 * time.Minute

	maxName             = 128
	maxText             = 64
	maxZap              = 512
	maxProv             = 32
	maxPlan             = 64
	maxModels           = 128
	maxModelName        = 128
	maxAccelerator      = 128
	maxExecutionClasses = 16
	maxGPUs             = 64
	maxMemoryGB         = 1048576
	maxBeat             = 64 << 10
	appSubject          = "app:"
	beatSig             = "hanzo-source-heartbeat/2"
)

type state struct {
	stores *cloud.OrgStore[*Store]
	audit  *audit.Recorder
	kms    secret.Store
	now    func() time.Time
}

type service = cloud.Service[state]

var mounted *service

func newService(deps cloud.Deps) *service {
	b := cloud.NewBase(deps, "device")
	liveDevices.Close()
	liveDevices = rendezvous.New(b.Coord, "device", "device offline")
	return &service{Base: b, State: state{
		stores: cloud.NewOrgStore[*Store](b, "sources", openStore),
		audit:  deps.Audit,
		kms:    deps.KMS,
		now:    time.Now,
	}}
}

// Shutdown closes every org's store. Idempotent.
func Shutdown(_ context.Context) error {
	if mounted == nil {
		return nil
	}
	err := mounted.State.stores.CloseAll()
	mounted = nil
	return err
}

// Owns is nil when subject, in org, owns the device id, it is not revoked and its key
// is not banned (owned). It is the ownership rule the registry itself applies, for a
// caller that serves a device's session: another person's device and an absent one
// are the same answer. A fleet subject owns no session.
func Owns(ctx context.Context, org, subject, id string) error {
	_, err := OwnedKey(ctx, org, subject, id)
	return err
}

// OwnedKey verifies Owns and returns the device's registered Ed25519 public key
// (unpadded base64url) so sibling apps can verify signed device claims.
func OwnedKey(ctx context.Context, org, subject, id string) (string, error) {
	if fleet(subject) {
		return "", errFleetSession
	}
	if mounted == nil {
		return "", errors.New("source: not mounted")
	}
	sto, err := mounted.State.stores.For(namespaceOf(org))
	if err != nil {
		return "", err
	}
	return sto.ownedKey(ctx, subject, id)
}

// zipdoc lifts each typed op's doc comment into zipdoc_gen.go, the only way that
// prose reaches the published document and the tool list.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// ops is the receiver the source.v1 ops hang off.
type ops struct{ s *service }

// fleet reports that subject is the stored owner key of the org's application
// identity: the `app:` mark the identity boundary puts on an application's user id
// (sdk/auth_identity.go userID). A device it owns is a fleet device the org owns.
// The caller's kind is decided by the boundary (consistent), and a key read here was
// checked against it when the caller was admitted.
func fleet(subject string) bool { return strings.HasPrefix(subject, appSubject) }

// consistent admits the boundary's two facts about a caller, its user id and whether it is
// an application acting as itself, only when they agree: an application's id carries
// the `app:` mark and nobody else's does.
func consistent(subject string, app bool) error {
	if app != fleet(subject) {
		return zip.ErrForbidden("the caller's credential kind and subject disagree")
	}
	return nil
}

// caller is the validated org and principal behind the call, from the token only:
// a person, or the org's application identity. Link, heartbeat, list and get take
// it.
func caller(ctx context.Context) (org, subject string, err error) {
	org, err = principal.Acting(ctx)
	if err != nil {
		return "", "", err
	}
	subject, ok := principal.SubjectFrom(ctx)
	subject = strings.TrimSpace(subject)
	if !ok || subject == "" {
		return "", "", zip.ErrForbidden("a device belongs to a person or to the org's application identity")
	}
	if err := consistent(subject, principal.AppFrom(ctx)); err != nil {
		return "", "", err
	}
	return org, subject, nil
}

// who is caller restricted to a person. Revoking, sharing, dispatch, provider
// accounts, usage and the zap relay act for a person and reach their logins and
// files, so an application is refused.
func who(ctx context.Context) (org, subject string, err error) {
	org, subject, err = caller(ctx)
	if err == nil && fleet(subject) {
		return "", "", personOnly()
	}
	return org, subject, err
}

// personOnly refuses an application on an op that acts for a person.
func personOnly() error {
	return zip.ErrForbidden("this acts for a person: an application token is refused")
}

// registry is the caller's org store, for a person or the org's application.
func (o ops) registry(ctx context.Context) (*Store, string, string, error) {
	org, subject, err := caller(ctx)
	if err != nil {
		return nil, "", "", err
	}
	sto, err := o.open(org)
	return sto, org, subject, err
}

// store is the caller's org store, for a person only (who).
func (o ops) store(ctx context.Context) (*Store, string, string, error) {
	org, subject, err := who(ctx)
	if err != nil {
		return nil, "", "", err
	}
	sto, err := o.open(org)
	return sto, org, subject, err
}

func (o ops) open(org string) (*Store, error) {
	sto, err := o.s.State.stores.For(namespaceOf(org))
	if err != nil {
		return nil, o.failed(err)
	}
	return sto, nil
}

// whoReq is who for a raw route, which has the request and no typed context: the
// same two facts from the same boundary, read off the request.
func whoReq(c *zip.Ctx) (org, subject string, err error) {
	org, ok := principal.Org(c)
	if !ok {
		return "", "", principal.Refused(c)
	}
	if p, ran := principal.Minted(c); ran {
		subject, ok = principal.SubjectOf(p)
	} else {
		subject, ok = strings.TrimSpace(c.User()), true
	}
	subject = strings.TrimSpace(subject)
	if !ok || subject == "" {
		return "", "", personOnly()
	}
	if err := consistent(subject, principal.IsApp(c)); err != nil {
		return "", "", err
	}
	if fleet(subject) {
		return "", "", personOnly()
	}
	return org, subject, nil
}

// SourceProvider is the state of one provider instance on a source. It is state
// only: there is no token, email or key field.
type SourceProvider struct {
	// Provider is the provider's catalog name, for example `claude` or `ollama`.
	Provider string `json:"provider"`
	// Instance names this login, key, or local AI engine on the source, for example `claude-1` or `ollama-local`.
	Instance string `json:"instance"`
	// Kind is `login` (a subscription session that stays on the source), `key`, or `local_ai` (a local private AI engine).
	Kind string `json:"kind"`
	// State is `ready`, `needs_login` or `limited`.
	State string `json:"state"`
	// Plan is the plan label the provider reports, for example `max`. May be empty.
	Plan string `json:"plan,omitempty"`
	// Shared is the person's local choice to offer this login to their other surfaces
	// (default off). It is reported, never decided here.
	Shared bool `json:"shared"`
	// Models lists optional local or advertised model IDs exposed by this provider instance (at most 128).
	Models []string `json:"models,omitempty"`
	// ShareScope optionally overrides the device's share_scope for this provider (`private`, `devices`, `team`, `org`); empty inherits from the device.
	ShareScope string `json:"share_scope,omitempty"`
}

func namespaceOf(org string) namespace.Namespace {
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return namespace.Namespace{}
	}
	return ns
}

func stamp(unix int64) string {
	if unix == 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

// record appends one audit row for a privileged act on a source.
func (o ops) record(ctx context.Context, action, id string) {
	o.recordWith(ctx, action, id, "success", "", nil)
}

// recordWith is record with an outcome, a refusal's reason and the facts of the act
// (never a secret). The act has happened by then, so a failure to record is logged
// and never undoes it.
func (o ops) recordWith(ctx context.Context, action, id, result, reason string, after map[string]string) {
	if o.s.State.audit == nil {
		return
	}
	w := cloud.Who(ctx)
	status := http.StatusOK
	if result != "success" {
		status = http.StatusForbidden
	}
	rec := audit.Record{
		Actor:    audit.Actor{Org: w.Org, Sub: w.User, Email: w.Email},
		Action:   action,
		Resource: audit.Resource{Type: strings.SplitN(action, ".", 2)[0], ID: id},
		Auth:     audit.AuthContext{Method: "jwt", IsAdmin: principal.SuperFrom(ctx)},
		Outcome:  audit.Outcome{Result: result, Status: status, Reason: reason},
	}
	if len(after) > 0 {
		rec.After, _ = json.Marshal(after)
	}
	if _, err := o.s.State.audit.Append(ctx, rec); err != nil {
		o.s.Log.Warn("source: audit not recorded", "action", action, "source", id, "err", err)
	}
}

// failed answers a store error no named case took: 400 for text the store cannot
// hold (a NUL byte or invalid UTF-8, dialect.ErrText), else 500 with a fixed
// sentence. The error is logged and never sent: it carries driver text, SQL and
// paths that are ours, not the caller's.
func (o ops) failed(err error) error {
	if errors.Is(err, dialect.ErrText) {
		return zip.ErrBadRequest("a field holds a NUL byte or is not valid UTF-8")
	}
	o.s.Log.Error("devices: registry failed", "err", err)
	return zip.ErrInternal("the device registry failed")
}

// keyGone answers a banned device key (banned): the device stops and links again
// with a new key.
func keyGone() error {
	return zip.Errorf(http.StatusGone, "this key was revoked: link with a new key")
}

// SourceBeat is one heartbeat: the beat document and the device key's signature
// over its exact bytes.
type SourceBeat struct {
	// ID is the device, from the path.
	ID string `json:"id"`
	// Beat is the heartbeat document, a JSON object written as a string so the
	// signature covers its exact bytes (at most 64 KiB). Its fields: `at` (RFC 3339,
	// within five minutes of the server clock and newer than the last accepted beat),
	// `version`, `zap` (the reachable ZAP endpoint; empty clears it, and a fleet
	// device sends none), `providers` (state only, at most 32, replacing the last
	// set), `busy`, and optionally `execution_classes`, `accelerator`,
	// `memory_gb` and `gpus`. A field it does not name is refused.
	Beat string `json:"beat"`
	// Sig is the ed25519 signature by the device key, unpadded base64url, over
	// `hanzo-source-heartbeat/2\n<id>\n<lowercase hex sha256 of beat>\n`.
	Sig string `json:"sig"`
}

// beatDoc is the signed heartbeat document SourceBeat.Beat carries.
type beatDoc struct {
	At               string           `json:"at"`
	Version          string           `json:"version"`
	Zap              string           `json:"zap"`
	Providers        []SourceProvider `json:"providers"`
	Busy             int              `json:"busy"`
	ExecutionClasses []string         `json:"execution_classes,omitempty"`
	Accelerator      string           `json:"accelerator,omitempty"`
	MemoryGB         int              `json:"memory_gb,omitempty"`
	GPUs             []DeviceGPU      `json:"gpus,omitempty"`
}

// SourceBeatReply is the answer to a heartbeat.
type SourceBeatReply struct {
	// Interval is the heartbeat period in seconds.
	Interval int `json:"interval"`
	// Level is the usage level the person chose.
	Level string `json:"level"`
	// Revoked is false: a revoked source is answered 410 instead.
	Revoked bool `json:"revoked"`
}

// b64 decodes s as n bytes of unpadded base64url and accepts only the one spelling
// of those bytes. The decoder skips CR and LF and ignores the unused low bits of the
// last character, so one key has many spellings; any s that is not the encoding of
// what it decodes to is refused.
func b64(s string, n int) ([]byte, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return b, err == nil && len(b) == n && base64.RawURLEncoding.EncodeToString(b) == s
}

func text(name, v string, max int, required bool) error {
	v = strings.TrimSpace(v)
	if required && v == "" {
		return zip.ErrBadRequest(name + " is required")
	}
	if len(v) > max {
		return zip.ErrBadRequest(name + " is too long")
	}
	return nil
}

func zapURL(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > maxZap {
		return zip.ErrBadRequest("zap is too long")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "wss") || u.Host == "" || u.User != nil {
		return zip.ErrBadRequest("zap must be an https or wss URL")
	}
	return nil
}

var validExecutionClasses = map[string]bool{
	"cpu":       true,
	"cuda":      true,
	"rocm":      true,
	"metal":     true,
	"vulkan":    true,
	"inference": true,
	"train":     true,
}

func normalizeExecutionClasses(in []string) ([]string, error) {
	if in == nil {
		return nil, nil
	}
	if len(in) > maxExecutionClasses {
		return nil, zip.ErrBadRequest("too many execution_classes")
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if !validExecutionClasses[tok] {
			return nil, zip.ErrBadRequest("execution_classes must be from: cpu, cuda, rocm, metal, vulkan, inference, train")
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out, nil
}

func normalizeAccelerator(v string) (string, error) {
	v = strings.TrimSpace(v)
	if len(v) > maxAccelerator {
		return "", zip.ErrBadRequest("accelerator is too long")
	}
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return "", zip.ErrBadRequest("accelerator contains invalid characters")
	}
	return v, nil
}

func validateMemoryGB(v int) error {
	if v < 0 || v > maxMemoryGB {
		return zip.ErrBadRequest("memory_gb must be a non-negative integer up to 1048576")
	}
	return nil
}

var validGPUBackends = map[string]bool{
	"cuda":   true,
	"rocm":   true,
	"metal":  true,
	"vulkan": true,
}

func normalizeDeviceGPUs(in []DeviceGPU) ([]DeviceGPU, error) {
	if in == nil {
		return nil, nil
	}
	if len(in) > maxGPUs {
		return nil, zip.ErrBadRequest("too many gpus")
	}
	out := make([]DeviceGPU, 0, len(in))
	seen := make(map[int]struct{}, len(in))
	for i, g := range in {
		idx := g.Index
		if idx < 0 {
			return nil, zip.ErrBadRequest("gpu index must be non-negative")
		}
		if _, dup := seen[idx]; dup {
			if idx == 0 && i > 0 {
				idx = i
			} else {
				return nil, zip.ErrBadRequest("gpu index repeated")
			}
		}
		seen[idx] = struct{}{}
		name, err := normalizeAccelerator(g.Name)
		if err != nil {
			return nil, err
		}
		if name == "" {
			return nil, zip.ErrBadRequest("gpu name is required")
		}
		backend := strings.ToLower(strings.TrimSpace(g.Backend))
		if backend != "" && !validGPUBackends[backend] {
			return nil, zip.ErrBadRequest("gpu backend must be from: cuda, rocm, metal, vulkan")
		}
		if err := validateMemoryGB(g.MemoryGB); err != nil {
			return nil, err
		}
		var util *float64
		if g.UtilizationPct != nil {
			u := *g.UtilizationPct
			if u < 0 || u > 100 {
				return nil, zip.ErrBadRequest("gpu utilization_pct must be between 0 and 100")
			}
			util = &u
		}
		out = append(out, DeviceGPU{
			Index:          idx,
			Name:           name,
			Backend:        backend,
			MemoryGB:       g.MemoryGB,
			UtilizationPct: util,
		})
	}
	return out, nil
}

// beatMessage is the byte string a heartbeat's signature covers: the beat
// document's digest, as usageMessage covers a usage report's.
func beatMessage(id, doc string) []byte {
	sum := sha256.Sum256([]byte(doc))
	return []byte(beatSig + "\n" + id + "\n" + hex.EncodeToString(sum[:]) + "\n")
}

// decodeBeat reads a signed beat document strictly: one JSON object naming only
// beatDoc's fields.
func decodeBeat(doc string) (*beatDoc, error) {
	d := json.NewDecoder(strings.NewReader(doc))
	d.DisallowUnknownFields()
	var b beatDoc
	if err := d.Decode(&b); err != nil {
		return nil, zip.ErrBadRequest("beat is not a heartbeat document: " + err.Error())
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, zip.ErrBadRequest("beat is not a heartbeat document: trailing data")
	}
	return &b, nil
}

func providerState(ps []SourceProvider) ([]prov, error) {
	if len(ps) > maxProv {
		return nil, zip.ErrBadRequest("too many providers")
	}
	seen := map[string]bool{}
	out := make([]prov, 0, len(ps))
	for _, p := range ps {
		if err := text("provider", p.Provider, maxText, true); err != nil {
			return nil, err
		}
		if err := text("instance", p.Instance, maxText, true); err != nil {
			return nil, err
		}
		if err := text("plan", p.Plan, maxPlan, false); err != nil {
			return nil, err
		}
		if p.Kind != "login" && p.Kind != "key" && p.Kind != "local_ai" {
			return nil, zip.ErrBadRequest("provider kind must be login, key, or local_ai")
		}
		if p.State != "ready" && p.State != "needs_login" && p.State != "limited" {
			return nil, zip.ErrBadRequest("provider state must be ready, needs_login or limited")
		}
		if seen[p.Instance] {
			return nil, zip.ErrBadRequest("provider instance repeated")
		}
		seen[p.Instance] = true
		scope := strings.ToLower(strings.TrimSpace(p.ShareScope))
		if scope != "" && !isValidShareScope(scope) {
			return nil, zip.ErrBadRequest("provider share_scope must be private, devices, team, or org")
		}
		var models []string
		if len(p.Models) > maxModels {
			return nil, zip.ErrBadRequest("too many models on provider")
		}
		if len(p.Models) > 0 {
			models = make([]string, 0, len(p.Models))
			seenModel := make(map[string]struct{}, len(p.Models))
			for _, m := range p.Models {
				m = strings.TrimSpace(m)
				if m == "" || len(m) > maxModelName || strings.IndexFunc(m, unicode.IsControl) >= 0 {
					return nil, zip.ErrBadRequest("model name must be 1..128 non-control characters")
				}
				if _, dup := seenModel[m]; dup {
					continue
				}
				seenModel[m] = struct{}{}
				models = append(models, m)
			}
		}
		out = append(out, prov{
			Provider:   p.Provider,
			Instance:   p.Instance,
			Kind:       p.Kind,
			State:      p.State,
			Plan:       p.Plan,
			Shared:     p.Shared,
			Models:     models,
			ShareScope: scope,
		})
	}
	return out, nil
}

// Heartbeat records that a device is alive and what its providers can do, and
// answers the interval and usage level. The beat document is signed by the device
// key, so a stolen token alone cannot impersonate it or rewrite what it reports: a
// bad or missing signature is 401. A revoked device is answered 410 and should stop
// beating; its key cannot link again. A device is online for 90 seconds after a
// beat; beats closer than 10 seconds are refused 429. A fleet device advertises no
// zap. Providers are state only and carry no token, email or key material.
//
// Example: {"id": "dev_0123456789abcdef0123456789abcdef", "beat": "{\"at\":\"2026-11-20T10:00:00Z\",\"version\":\"1.8.4\",\"zap\":\"\",\"providers\":[{\"provider\":\"claude\",\"instance\":\"claude-1\",\"kind\":\"login\",\"state\":\"ready\",\"plan\":\"max\",\"shared\":false}],\"busy\":0}", "sig": "c2lnbmF0dXJl"}
func (o ops) heartbeat(ctx context.Context, in *SourceBeat) (*SourceBeatReply, error) {
	sto, _, subject, err := o.registry(ctx)
	if err != nil {
		return nil, err
	}
	r, err := sto.Get(ctx, subject, in.ID)
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("source not found")
	}
	if err != nil {
		return nil, o.failed(err)
	}
	if r.RevokedAt != 0 {
		return nil, zip.Errorf(http.StatusGone, "source revoked")
	}
	if in.Beat == "" {
		return nil, zip.ErrBadRequest("beat is required: a heartbeat carries its signed document")
	}
	if len(in.Beat) > maxBeat {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "a heartbeat is at most 64 KiB")
	}
	pub, _ := b64(r.Key, ed25519.PublicKeySize)
	sig, ok := b64(in.Sig, ed25519.SignatureSize)
	if !ok || !ed25519.Verify(pub, beatMessage(in.ID, in.Beat), sig) {
		return nil, zip.ErrUnauthorized("heartbeat signature invalid")
	}
	doc, err := decodeBeat(in.Beat)
	if err != nil {
		return nil, err
	}
	now := o.s.State.now()
	at, err := time.Parse(time.RFC3339, doc.At)
	if err != nil {
		return nil, zip.ErrBadRequest("at must be RFC 3339")
	}
	if d := now.Sub(at); d > skew || d < -skew {
		return nil, zip.ErrBadRequest("at is too far from the server clock")
	}
	if err := text("version", doc.Version, maxText, true); err != nil {
		return nil, err
	}
	if err := zapURL(doc.Zap); err != nil {
		return nil, err
	}
	if fleet(subject) && doc.Zap != "" {
		return nil, zip.ErrBadRequest("a fleet device advertises no zap")
	}
	ps, err := providerState(doc.Providers)
	if err != nil {
		return nil, err
	}
	ecs, err := normalizeExecutionClasses(doc.ExecutionClasses)
	if err != nil {
		return nil, err
	}
	accel, err := normalizeAccelerator(doc.Accelerator)
	if err != nil {
		return nil, err
	}
	if err := validateMemoryGB(doc.MemoryGB); err != nil {
		return nil, err
	}
	gpus, err := normalizeDeviceGPUs(doc.GPUs)
	if err != nil {
		return nil, err
	}
	err = sto.Beat(ctx, subject, in.ID, beat{
		At: at.Unix(), Version: strings.TrimSpace(doc.Version), Zap: doc.Zap,
		ExecutionClasses: ecs, HasExecClasses: doc.ExecutionClasses != nil,
		Accelerator: accel, MemoryGB: doc.MemoryGB,
		GPUs: gpus, HasGPUs: doc.GPUs != nil,
		Providers: ps,
	}, now)
	switch {
	case errors.Is(err, errRevoked):
		return nil, zip.Errorf(http.StatusGone, "source revoked")
	case errors.Is(err, errKeyRevoked):
		return nil, keyGone()
	case errors.Is(err, errTooSoon):
		return nil, zip.Errorf(http.StatusTooManyRequests, "heartbeat too soon")
	case errors.Is(err, errStale):
		return nil, zip.Errorf(http.StatusConflict, "heartbeat is not newer than the last")
	case err != nil:
		return nil, o.failed(err)
	}
	return &SourceBeatReply{Interval: interval, Level: level, Revoked: false}, nil
}
