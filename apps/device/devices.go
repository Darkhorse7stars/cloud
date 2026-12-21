// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"zap-proto.io/zip"
)

// isValidDeviceKind reports whether kind names a supported device class: a
// person's desktop app, phone, tablet, browser extension or CLI, or a headless
// node (hanzod).
func isValidDeviceKind(kind string) bool {
	switch kind {
	case "desktop", "mobile", "tablet", "browser", "cli", "node":
		return true
	default:
		return false
	}
}

// DeviceGPU describes one physical accelerator attached to a linked device.
type DeviceGPU struct {
	// Index is the zero-based ordinal of this physical accelerator on the host device (0..N-1).
	Index int `json:"index"`
	// Name is the accelerator model name (e.g. "NVIDIA H100 80GB", "NVIDIA GB10").
	Name string `json:"name"`
	// Backend is the compute runtime backend (`cuda`, `rocm`, `metal`, or `vulkan`).
	Backend string `json:"backend,omitempty"`
	// MemoryGB is the accelerator's VRAM or unified memory capacity in GiB.
	MemoryGB int `json:"memory_gb,omitempty"`
	// UtilizationPct is the latest observed utilization percentage (0..100), when reported.
	UtilizationPct *float64 `json:"utilization_pct,omitempty"`
}

// Device is one linked endpoint holding an Ed25519 key, served at /v1/devices: a
// person's desktop, phone, tablet, browser extension or CLI, or a headless node.
// A person's token links a personal device; the org's application identity links
// a fleet device the org owns.
type Device struct {
	// ID is the device's identifier (`dev_...` for devices linked on /v1/devices,
	// or `src_...` for previously linked installs).
	ID string `json:"id"`
	// Kind classifies the device: `desktop`, `mobile`, `tablet`, `browser`, `cli`, or `node`.
	Kind string `json:"kind"`
	// Name is the human-readable label for this device (e.g. "MacBook Pro", "iPhone Z").
	Name string `json:"name"`
	// OS is the operating system (`darwin`, `ios`, `android`, `linux`, `windows`).
	OS string `json:"os"`
	// Arch is the CPU architecture (`arm64`, `amd64`, etc.).
	Arch string `json:"arch"`
	// Version is the Hanzo app or CLI version as of the last link or heartbeat.
	Version string `json:"version"`
	// State is availability: `online` (heartbeat within 90s), `offline`, or `revoked`.
	State string `json:"state"`
	// Routable is true when the device is online and advertises an https/wss ZAP endpoint.
	Routable bool `json:"routable"`
	// LastSeen is the last accepted heartbeat, RFC 3339 UTC. Absent before the first beat.
	LastSeen string `json:"last_seen,omitempty"`
	// LinkedAt is when the device was linked, RFC 3339 UTC.
	LinkedAt string `json:"linked_at"`
	// Zap is the device's reachable ZAP endpoint, when routable over Hanzo ZAP.
	Zap string `json:"zap,omitempty"`
	// ShareScope controls opt-in visibility and dispatch sharing: `private` (default, owner only), `devices`, `team`, or `org`.
	ShareScope string `json:"share_scope,omitempty"`
	// RunJobs is true when the owner lets teammates' jobs run on this device. Off at
	// link, separate from share_scope, and shown to the owner only.
	RunJobs bool `json:"run_jobs,omitempty"`
	// Owned is true when the signed-in caller owns this device and false for org-shared team devices.
	Owned bool `json:"owned"`
	// OwnerLabel is a safe non-secret display handle identifying the teammate who owns a shared device.
	OwnerLabel string `json:"owner_label,omitempty"`
	// Fleet is true for a device the org's application identity linked: the org owns it, not a person.
	Fleet bool `json:"fleet,omitempty"`
	// ExecutionClasses lists supported hardware/workload execution classes (e.g. `cpu`, `cuda`, `rocm`, `metal`, `vulkan`, `inference`, `train`).
	ExecutionClasses []string `json:"execution_classes,omitempty"`
	// Accelerator names the primary hardware accelerator (e.g. "NVIDIA GB10", "AMD Strix Halo", "Apple M3 Ultra").
	Accelerator string `json:"accelerator,omitempty"`
	// MemoryGB is the device's unified or accelerator memory capacity in GiB, when reported.
	MemoryGB int `json:"memory_gb,omitempty"`
	// GPUs lists each physical accelerator reported by the device (index 0..N-1).
	GPUs []DeviceGPU `json:"gpus,omitempty"`
	// Providers is the optional provider state reported by the device (state only, never secrets).
	Providers []SourceProvider `json:"providers,omitempty"`
}

// DeviceLink registers a device for the caller, or refreshes the existing device
// holding the same ed25519 device key.
type DeviceLink struct {
	// Kind is `desktop`, `mobile`, `tablet`, `browser`, `cli`, or `node`. Fixed once linked. An application links only `node`.
	Kind string `json:"kind"`
	// Name is the label to show for this device, up to 128 characters. Required.
	Name string `json:"name"`
	// OS is the operating system, for example `darwin`, `ios`, `android`, `linux`, `windows`. Required.
	OS string `json:"os"`
	// Arch is the CPU architecture, for example `arm64` or `amd64`. Required.
	Arch string `json:"arch"`
	// Version is the Hanzo app or CLI version. Required.
	Version string `json:"version"`
	// Key is the device's own ed25519 public key, 32 bytes as unpadded base64url. Required.
	Key string `json:"key"`
	// Zap is the device's reachable ZAP endpoint (https or wss URL, up to 512 chars). Optional.
	Zap string `json:"zap"`
	// ExecutionClasses optionally declares supported execution classes (`cpu`, `cuda`, `rocm`, `metal`, `vulkan`, `inference`, `train`).
	ExecutionClasses []string `json:"execution_classes,omitempty"`
	// Accelerator optionally names the primary hardware accelerator (up to 128 chars).
	Accelerator string `json:"accelerator,omitempty"`
	// MemoryGB optionally reports device memory in GiB (non-negative).
	MemoryGB int `json:"memory_gb,omitempty"`
	// GPUs optionally reports each physical accelerator on a multi-GPU device (index 0..N-1).
	GPUs []DeviceGPU `json:"gpus,omitempty"`
}

// DeviceLinked acknowledges linking a personal device.
type DeviceLinked struct {
	// ID is the device's identifier. Relinking the same device key returns the same id.
	ID string `json:"id"`
	// Interval is the heartbeat period in seconds.
	Interval int `json:"interval"`
	// Level is the reporting level (`metadata`).
	Level string `json:"level"`
}

// DeviceQuery optionally filters GET /v1/devices.
type DeviceQuery struct {
	// Kind filters by device class: `desktop`, `mobile`, `tablet`, `browser`, `cli`, `node`, or empty for all.
	Kind string `json:"-" url:"kind"`
	// State filters by availability: `online`, `offline`, or empty for all active devices.
	State string `json:"-" url:"state"`
	// Scope selects visibility: empty or `mine` returns only the caller's own devices; `team` or `all` also includes active org-shared devices (`share_scope` in `team`, `org`) and the org's fleet devices. An application sees only the devices it linked.
	Scope string `json:"-" url:"scope"`
	// ExecutionClass filters by declared execution class (`cpu`, `cuda`, `rocm`, `metal`, `vulkan`, `inference`, `train`).
	ExecutionClass string `json:"-" url:"execution_class"`
}

// DeviceShare updates the opt-in sharing scope of a linked device.
type DeviceShare struct {
	// ID is the device identifier, from the path.
	ID string `json:"id"`
	// ShareScope is the new sharing scope: `private`, `devices`, `team`, or `org`.
	ShareScope string `json:"share_scope"`
}

// DeviceJobs turns on or off teammates' jobs running on a linked device.
type DeviceJobs struct {
	// ID is the device identifier, from the path.
	ID string `json:"id"`
	// RunJobs is whether jobs a teammate sent may run on this device. Off at link.
	RunJobs bool `json:"run_jobs"`
}

// DeviceList is the caller's linked devices.
type DeviceList struct {
	// Devices is every active linked device of the caller, newest heartbeat first.
	Devices []Device `json:"devices"`
	// Online is how many devices in Devices are currently online.
	Online int `json:"online"`
	// Total is the total number of devices in Devices.
	Total int `json:"total"`
}

// DeviceRef addresses one linked device.
type DeviceRef struct {
	// ID is the device identifier, from the path.
	ID string `json:"id"`
}

// DeviceRevoked acknowledges unlinking a device.
type DeviceRevoked struct {
	// ID is the device that was revoked.
	ID string `json:"id"`
	// Revoked is true.
	Revoked bool `json:"revoked"`
}

// FleetRevoke names fleet devices an org admin revokes at once.
type FleetRevoke struct {
	// IDs are the fleet devices to revoke: 1 to 1024, each a fleet device of the
	// caller's org.
	IDs []string `json:"ids"`
}

// FleetRevoked answers a fleet revoke.
type FleetRevoked struct {
	// Revoked are the ids now revoked, including any already revoked.
	Revoked []string `json:"revoked"`
	// Missing are the ids that name no fleet device of the org.
	Missing []string `json:"missing"`
}

// Use mounts /v1/devices, the one registry of linked devices: a person's devices
// and the org's fleet devices.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("device.Use: nil app")
	}
	if cloud.DataDir() == "" {
		return errors.New("device.Use: empty DataDir")
	}
	s := newService(deps)
	mounted = s
	deviceRoutes(app, s)
	exposeOwns()
	s.Base.Log.Info("devices mounted", "prefixes", []string{"/v1/devices"})
	return nil
}

func deviceRoutes(app cloud.Router, s *service) {
	o := ops{s: s}

	d := app.Group("/v1/devices")
	d.Use(cloud.Bridge())
	// Provider accounts: keys sealed into KMS and the logins devices report. Declared
	// ahead of /:id so `accounts` is never read as an id.
	a := app.Group("/v1/devices/accounts")
	a.Use(cloud.Bridge())
	a.Get("", o.accounts)
	a.Post("", o.createAccount, zip.WithStatus(http.StatusCreated))
	a.Patch("/:id/share", o.shareAccount)
	a.Delete("/:id", o.deleteAccount)

	d.Post("", o.linkDevice)
	d.Get("", o.listDevices)
	d.Get("/usage", o.usage)
	d.Post("/revoke", o.revokeFleet)
	d.Get("/:id", o.getDevice)
	d.Patch("/:id/share", o.shareDevice)
	d.Patch("/:id/jobs", o.jobsDevice)
	d.Delete("/:id", o.revokeDevice)
	d.Post("/:id/heartbeat", o.heartbeat)
	d.Post("/:id/dispatch", o.dispatch)
	d.Delete("/:id/dispatch/:lease", o.release)
	// The usage report is raw: its signature covers the exact body bytes and rides
	// in a header, which a typed op cannot see.
	d.Raw(http.MethodPost, "/:id/usage", o.report)
	d.Raw(http.MethodGet, "/:id/zap", o.zapWS)
}

// deviceView projects a stored row for callerSubject. A caller that does not own
// the device sees only its team-shared providers, never an unshared login.
func (o ops) deviceView(r row, callerSubject string) Device {
	owned := r.Subject == callerSubject
	d := Device{
		ID: r.ID, Kind: r.Kind, Name: r.Name, OS: r.OS, Arch: r.Arch, Version: r.Version,
		LastSeen: stamp(r.LastSeen), LinkedAt: stamp(r.LinkedAt), Zap: r.Zap,
		ShareScope: normalizeShareScope(r.ShareScope), RunJobs: owned && opened(r), Owned: owned, Fleet: fleet(r.Subject),
		ExecutionClasses: slices.Clone(r.ExecutionClasses), Accelerator: r.Accelerator, MemoryGB: r.MemoryGB,
		GPUs: slices.Clone(r.GPUs),
		Providers: []SourceProvider{}, State: "offline",
	}
	if !owned {
		d.OwnerLabel = ownerLabel(r.Subject)
	}
	switch {
	case r.RevokedAt != 0:
		d.State = "revoked"
	case r.LastSeen != 0 && o.s.State.now().Sub(time.Unix(r.LastSeen, 0)) <= online:
		d.State = "online"
	}
	d.Routable = !d.Fleet && d.State == "online" && strings.TrimSpace(d.Zap) != ""
	for _, p := range r.Providers {
		if !owned && !isProviderTeamShared(r.ShareScope, p) {
			continue
		}
		d.Providers = append(d.Providers, SourceProvider{
			Provider: p.Provider, Instance: p.Instance, Kind: p.Kind, State: p.State, Plan: p.Plan,
			Shared: p.Shared, Models: slices.Clone(p.Models), ShareScope: p.ShareScope,
		})
	}
	return d
}

// LinkDevice links a device to the caller, or refreshes the device that already
// holds the same ed25519 device key and answers with its existing id. A person's
// token links a personal device (desktop, mobile, tablet, browser, cli, or node);
// the org's application identity links a fleet node the org owns, and links only
// kind `node`. Identity comes from the validated token, never the body. A person
// holds at most 25 active devices and links 10 new ones an hour; the org's fleet
// holds at most 1024 and links 128 an hour.
//
// Example: {"kind": "mobile", "name": "iPhone Z", "os": "ios", "arch": "arm64", "version": "1.2.0", "key": "dGhpcyBpcyBhIDMyIGJ5dGUgZGV2aWNlIGtleSEhISE"}
func (o ops) linkDevice(ctx context.Context, in *DeviceLink) (*DeviceLinked, error) {
	sto, org, subject, err := o.registry(ctx)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !isValidDeviceKind(kind) {
		return nil, zip.ErrBadRequest("kind must be one of desktop, mobile, tablet, browser, cli, node")
	}
	if fleet(subject) && kind != "node" {
		return nil, zip.ErrBadRequest("an application links only kind node")
	}
	if fleet(subject) && in.Zap != "" {
		return nil, zip.ErrBadRequest("a fleet device advertises no zap")
	}
	for _, f := range []struct {
		n, v string
		max  int
	}{{"name", in.Name, maxName}, {"os", in.OS, maxText}, {"arch", in.Arch, maxText}, {"version", in.Version, maxText}} {
		if err := text(f.n, f.v, f.max, true); err != nil {
			return nil, err
		}
	}
	if _, ok := b64(in.Key, ed25519.PublicKeySize); !ok {
		return nil, zip.ErrBadRequest("key must be a 32 byte ed25519 public key in canonical unpadded base64url")
	}
	if err := zapURL(in.Zap); err != nil {
		return nil, err
	}
	ecs, err := normalizeExecutionClasses(in.ExecutionClasses)
	if err != nil {
		return nil, err
	}
	accel, err := normalizeAccelerator(in.Accelerator)
	if err != nil {
		return nil, err
	}
	if err := validateMemoryGB(in.MemoryGB); err != nil {
		return nil, err
	}
	gpus, err := normalizeDeviceGPUs(in.GPUs)
	if err != nil {
		return nil, err
	}
	r, created, err := sto.Link(ctx, org, row{
		Subject: subject, Kind: kind, Name: strings.TrimSpace(in.Name), OS: strings.TrimSpace(in.OS),
		Arch: strings.TrimSpace(in.Arch), Version: strings.TrimSpace(in.Version), Key: in.Key, Zap: in.Zap,
		ExecutionClasses: ecs, Accelerator: accel, MemoryGB: in.MemoryGB, GPUs: gpus,
	}, mint.ID("dev"), o.s.State.now())
	switch {
	case errors.Is(err, errKind):
		return nil, zip.Errorf(http.StatusConflict, "this key is already linked as another device kind")
	case errors.Is(err, errKeyRevoked):
		return nil, keyGone()
	case errors.Is(err, errCap):
		active, _ := limits(subject)
		return nil, zip.Errorf(http.StatusConflict, "at most %d devices can be linked: revoke one first", active)
	case errors.Is(err, errLinkRate):
		_, hourly := limits(subject)
		return nil, zip.Errorf(http.StatusTooManyRequests, "at most %d devices can be linked an hour", hourly)
	case err != nil:
		return nil, o.failed(err)
	}
	if created {
		cloud.Created(ctx)
		o.record(ctx, "device.link", r.ID)
	}
	return &DeviceLinked{ID: r.ID, Interval: interval, Level: level}, nil
}

// ListDevices returns the caller's active linked devices, newest heartbeat first.
// For a person, `scope=team` or `scope=all` also includes non-revoked devices in
// the same org whose `share_scope` is `team` or `org`, and the org's fleet devices
// (filtering out unshared providers). An application lists only the devices it
// linked. Does not include cloud compute VMs or provider API keys.
func (o ops) listDevices(ctx context.Context, in *DeviceQuery) (*DeviceList, error) {
	sto, _, subject, err := o.registry(ctx)
	if err != nil {
		return nil, err
	}

	kindFilter := ""
	stateFilter := ""
	scopeFilter := ""
	execClassFilter := ""
	if in != nil {
		kindFilter = strings.ToLower(strings.TrimSpace(in.Kind))
		stateFilter = strings.ToLower(strings.TrimSpace(in.State))
		scopeFilter = strings.ToLower(strings.TrimSpace(in.Scope))
		execClassFilter = strings.ToLower(strings.TrimSpace(in.ExecutionClass))
	}

	var rows []row
	switch scopeFilter {
	case "", "mine", "team", "all":
	default:
		return nil, zip.ErrBadRequest("scope must be mine, team, or all")
	}
	if (scopeFilter == "team" || scopeFilter == "all") && !fleet(subject) {
		rows, err = sto.ListOrg(ctx, subject)
	} else {
		rows, err = sto.List(ctx, subject)
	}
	if err != nil {
		return nil, o.failed(err)
	}

	out := &DeviceList{Devices: []Device{}}
	for _, r := range rows {
		dev := o.deviceView(r, subject)
		if kindFilter != "" && kindFilter != "all" && !strings.EqualFold(dev.Kind, kindFilter) {
			continue
		}
		if stateFilter != "" && stateFilter != "all" && !strings.EqualFold(dev.State, stateFilter) {
			continue
		}
		if execClassFilter != "" && execClassFilter != "all" && !has(dev.ExecutionClasses, execClassFilter) {
			continue
		}
		if dev.State == "online" {
			out.Online++
		}
		out.Devices = append(out.Devices, dev)
	}
	out.Total = len(out.Devices)
	return out, nil
}

// GetDevice returns one of the caller's own linked devices (including a revoked
// one whose state reads `revoked`). A person may also read an active same-org
// device its owner shared with the team/org, and an active fleet device of the
// org. Another person's private or revoked device and an unknown id answer the
// same 404.
func (o ops) getDevice(ctx context.Context, in *DeviceRef) (*Device, error) {
	sto, _, subject, err := o.registry(ctx)
	if err != nil {
		return nil, err
	}
	r, err := sto.Get(ctx, subject, in.ID)
	if errors.Is(err, errNotFound) && !fleet(subject) {
		r, err = sto.GetOrg(ctx, in.ID)
	}
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("device not found")
	}
	if err != nil {
		return nil, o.failed(err)
	}
	dev := o.deviceView(r, subject)
	return &dev, nil
}

// ShareDevice sets the opt-in sharing scope (`private`, `devices`, `team`, or `org`)
// of one of the signed-in person's own active devices. Strictly owner-only: another
// person's device answers 404. Audited.
//
// Example: {"id": "dev_0123456789abcdef0123456789abcdef", "share_scope": "team"}
func (o ops) shareDevice(ctx context.Context, in *DeviceShare) (*Device, error) {
	sto, _, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	scope := strings.ToLower(strings.TrimSpace(in.ShareScope))
	if !isValidShareScope(scope) {
		return nil, zip.ErrBadRequest("share_scope must be private, devices, team, or org")
	}
	r, err := sto.SetShareScope(ctx, subject, in.ID, scope)
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("device not found")
	case errors.Is(err, errRevoked):
		return nil, zip.Errorf(http.StatusGone, "device revoked")
	case err != nil:
		return nil, o.failed(err)
	}
	o.recordWith(ctx, "device.share", r.ID, "success", "", map[string]string{"share_scope": r.ShareScope})
	dev := o.deviceView(r, subject)
	return &dev, nil
}

// JobsDevice turns on or off teammates' jobs running on one of the signed-in person's
// own active devices. It is the one switch for that: a job a teammate sent runs on a
// person's machine only when its owner turned this on, and sharing a model or a scope
// does not. Off at link. Owner-only (another person's device answers 404), refused for
// the org's fleet, whose devices the org owns, and audited.
//
// Example: {"id": "dev_0123456789abcdef0123456789abcdef", "run_jobs": true}
func (o ops) jobsDevice(ctx context.Context, in *DeviceJobs) (*Device, error) {
	sto, _, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	if fleet(subject) {
		return nil, zip.ErrForbidden("a fleet device is the org's: its jobs are not an application's to open")
	}
	r, err := sto.SetRunJobs(ctx, subject, in.ID, in.RunJobs)
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("device not found")
	case errors.Is(err, errRevoked):
		return nil, zip.Errorf(http.StatusGone, "device revoked")
	case err != nil:
		return nil, o.failed(err)
	}
	o.recordWith(ctx, "device.jobs", r.ID, "success", "", map[string]string{"run_jobs": strconv.FormatBool(r.RunJobs)})
	dev := o.deviceView(r, subject)
	return &dev, nil
}

// RevokeDevice unlinks one of the caller's own devices, or, for an org admin acting
// in their own org, one of the org's fleet devices, and drops its active routing
// state so nothing dispatches to it. A revoked key cannot link again. An
// application token is refused: every seat of a fleet holds the same one.
func (o ops) revokeDevice(ctx context.Context, in *DeviceRef) (*DeviceRevoked, error) {
	sto, org, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	now := o.s.State.now()
	r, fresh, err := sto.Revoke(ctx, subject, in.ID, now)
	if errors.Is(err, errNotFound) && orgAdmin(ctx, org) {
		r, fresh, err = sto.RevokeFleet(ctx, in.ID, now)
		if err == nil {
			o.fleetRevoked(ctx, r, fresh)
			return &DeviceRevoked{ID: r.ID, Revoked: true}, nil
		}
	}
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("device not found")
	}
	if err != nil {
		return nil, o.failed(err)
	}
	if fresh {
		o.record(ctx, "device.revoke", r.ID)
	}
	return &DeviceRevoked{ID: r.ID, Revoked: true}, nil
}

// RevokeFleet revokes up to 1024 of the org's fleet devices at once, for an org
// admin acting in their own org; anyone else is 403. Each revoked key cannot link
// again, and each revoke is audited. An id that names no fleet device of the org
// is answered in missing, never as another person's device.
//
// Example: {"ids": ["dev_0123456789abcdef0123456789abcdef"]}
func (o ops) revokeFleet(ctx context.Context, in *FleetRevoke) (*FleetRevoked, error) {
	sto, org, _, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	if !orgAdmin(ctx, org) {
		return nil, zip.ErrForbidden("only an org admin revokes the org's fleet devices")
	}
	if len(in.IDs) == 0 || len(in.IDs) > maxFleet {
		return nil, zip.ErrBadRequest("ids must name 1 to 1024 fleet devices")
	}
	now := o.s.State.now()
	out := &FleetRevoked{Revoked: []string{}, Missing: []string{}}
	seen := make(map[string]bool, len(in.IDs))
	for _, id := range in.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		r, fresh, err := sto.RevokeFleet(ctx, id, now)
		switch {
		case errors.Is(err, errNotFound):
			out.Missing = append(out.Missing, id)
		case err != nil:
			return nil, o.failed(err)
		default:
			o.fleetRevoked(ctx, r, fresh)
			out.Revoked = append(out.Revoked, r.ID)
		}
	}
	return out, nil
}

// fleetRevoked audits an org admin's revoke of a fleet device once: on the call
// that revoked it, with the owner it was taken from and the authority it was taken
// under.
func (o ops) fleetRevoked(ctx context.Context, r row, fresh bool) {
	if fresh {
		o.recordWith(ctx, "device.revoke", r.ID, "success", "", map[string]string{"owner": r.Subject, "authority": "org-admin"})
	}
}
