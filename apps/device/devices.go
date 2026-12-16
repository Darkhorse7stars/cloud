// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"zap-proto.io/zip"
)

// isValidDeviceKind reports whether kind names a supported personal device class.
func isValidDeviceKind(kind string) bool {
	switch kind {
	case "desktop", "mobile", "tablet", "browser", "cli":
		return true
	default:
		return false
	}
}

// Device is one linked personal device belonging to the signed-in person
// (desktop, mobile phone, tablet, browser extension, or CLI), served at
// /v1/devices. Cloud compute machines live on /v1/machines and provider keys
// live on /v1/machines/accounts or /v1/provider.
type Device struct {
	// ID is the device's identifier (`dev_...` for devices linked on /v1/devices,
	// or `src_...` for previously linked installs).
	ID string `json:"id"`
	// Kind classifies the device: `desktop`, `mobile`, `tablet`, `browser`, or `cli`.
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
	// Owned is true when the signed-in caller owns this device and false for org-shared team devices.
	Owned bool `json:"owned"`
	// OwnerLabel is a safe non-secret display handle identifying the teammate who owns a shared device.
	OwnerLabel string `json:"owner_label,omitempty"`
	// ExecutionClasses lists supported hardware/workload execution classes (e.g. `cpu`, `cuda`, `rocm`, `metal`, `vulkan`, `inference`, `train`).
	ExecutionClasses []string `json:"execution_classes,omitempty"`
	// Accelerator names the primary hardware accelerator (e.g. "NVIDIA GB10", "AMD Strix Halo", "Apple M3 Ultra").
	Accelerator string `json:"accelerator,omitempty"`
	// MemoryGB is the device's unified or accelerator memory capacity in GiB, when reported.
	MemoryGB int `json:"memory_gb,omitempty"`
	// Providers is the optional provider state reported by the device (state only, never secrets).
	Providers []SourceProvider `json:"providers,omitempty"`
}

// DeviceHeartbeat is the signed device heartbeat payload accepted by POST /v1/devices/{id}/heartbeat.
type DeviceHeartbeat = SourceBeat

// DeviceLink registers a personal device for the signed-in person, or refreshes
// the existing device holding the same ed25519 device key.
type DeviceLink struct {
	// Kind is `desktop`, `mobile`, `tablet`, `browser`, or `cli`. Fixed once linked.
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
	// Kind filters by device class: `desktop`, `mobile`, `tablet`, `browser`, `cli`, or empty for all.
	Kind string `json:"-" url:"kind"`
	// State filters by availability: `online`, `offline`, or empty for all active devices.
	State string `json:"-" url:"state"`
	// Scope selects visibility: empty or `mine` returns only the caller's own devices; `team` or `all` also includes active org-shared devices (`share_scope` in `team`, `org`).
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

// DeviceList is the caller's linked personal devices.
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

// Use mounts /v1/devices — the canonical registry of a person's linked
// devices (desktops, phones, tablets, browser extensions, and CLIs), separated
// cleanly from org cloud compute (/v1/machines) and provider accounts.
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

// UseDevices is an alias for Use.
func UseDevices(app cloud.Router, deps cloud.Deps) error {
	return Use(app, deps)
}

func deviceRoutes(app cloud.Router, s *service) {
	o := ops{s: s}

	d := app.Group("/v1/devices")
	d.Use(cloud.Bridge())
	d.Post("", o.linkDevice)
	d.Get("", o.listDevices)
	d.Get("/usage", o.usage)
	d.Get("/:id", o.getDevice)
	d.Patch("/:id/share", o.shareDevice)
	d.Delete("/:id", o.revokeDevice)
	d.Post("/:id/heartbeat", o.heartbeat)
	d.Post("/:id/dispatch", o.dispatch)
	d.Delete("/:id/dispatch/:lease", o.release)
	d.Raw(http.MethodPost, "/:id/usage", o.report)
	d.Raw(http.MethodGet, "/:id/zap", o.zapWS)
}

func (o ops) deviceView(r row, callerSubject string) Device {
	s := o.viewFor(r, callerSubject)
	owned := r.Subject == callerSubject
	ownerLbl := ""
	if !owned {
		ownerLbl = ownerLabel(r.Subject)
	}
	return Device{
		ID:               s.ID,
		Kind:             s.Kind,
		Name:             s.Name,
		OS:               s.OS,
		Arch:             s.Arch,
		Version:          s.Version,
		State:            s.State,
		Routable:         s.State == "online" && strings.TrimSpace(s.Zap) != "",
		LastSeen:         s.LastSeen,
		LinkedAt:         s.LinkedAt,
		Zap:              s.Zap,
		ShareScope:       normalizeShareScope(r.ShareScope),
		Owned:            owned,
		OwnerLabel:       ownerLbl,
		ExecutionClasses: s.ExecutionClasses,
		Accelerator:      s.Accelerator,
		MemoryGB:         s.MemoryGB,
		Providers:        s.Providers,
	}
}

// LinkDevice links a personal device (desktop, mobile, tablet, browser, or cli)
// to the signed-in person, or refreshes the device that already holds the same
// ed25519 device key and answers with its existing id.
//
// Example: {"kind": "mobile", "name": "iPhone Z", "os": "ios", "arch": "arm64", "version": "1.2.0", "key": "dGhpcyBpcyBhIDMyIGJ5dGUgZGV2aWNlIGtleSEhISE"}
func (o ops) linkDevice(ctx context.Context, in *DeviceLink) (*DeviceLinked, error) {
	sto, org, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !isValidDeviceKind(kind) {
		return nil, zip.ErrBadRequest("kind must be one of desktop, mobile, tablet, browser, cli")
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
		return nil, zip.ErrBadRequest("key must be a 32 byte ed25519 public key, base64url")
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
	r, created, err := sto.Link(ctx, org, row{
		Subject: subject, Kind: kind, Name: strings.TrimSpace(in.Name), OS: strings.TrimSpace(in.OS),
		Arch: strings.TrimSpace(in.Arch), Version: strings.TrimSpace(in.Version), Key: in.Key, Zap: in.Zap,
		ExecutionClasses: ecs, Accelerator: accel, MemoryGB: in.MemoryGB,
	}, mint.ID("dev"), o.s.State.now())
	switch {
	case errors.Is(err, errKind):
		return nil, zip.Errorf(http.StatusConflict, "this key is already linked as another device kind")
	case errors.Is(err, errCap):
		return nil, zip.Errorf(http.StatusConflict, "at most %d devices can be linked: revoke one first", maxActive)
	case errors.Is(err, errLinkRate):
		return nil, zip.Errorf(http.StatusTooManyRequests, "at most %d devices can be linked an hour", maxLinksPerHour)
	case err != nil:
		return nil, zip.Errorf(http.StatusInternalServerError, "devices: %v", err)
	}
	if created {
		cloud.Created(ctx)
		o.record(ctx, "device.link", r.ID)
	}
	return &DeviceLinked{ID: r.ID, Interval: interval, Level: level}, nil
}

// ListDevices returns active linked personal devices for the signed-in person
// (desktops, phones, tablets, browsers, and CLIs), newest heartbeat first.
// With `scope=team` or `scope=all`, it also includes non-revoked devices in the
// same org whose `share_scope` is `team` or `org` (filtering out unshared
// providers). Does not include cloud compute VMs or provider API keys.
func (o ops) listDevices(ctx context.Context, in *DeviceQuery) (*DeviceList, error) {
	sto, _, subject, err := o.store(ctx)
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
	case "", "mine":
		rows, err = sto.List(ctx, subject)
	case "team", "all":
		rows, err = sto.ListTeam(ctx, subject)
	default:
		return nil, zip.ErrBadRequest("scope must be mine, team, or all")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "devices: %v", err)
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

// GetDevice returns one of the signed-in person's own linked devices (including
// a revoked one whose state reads `revoked`), or an active same-org device that
// its owner shared with the team/org. Another person's private or revoked device
// and an unknown id answer the same 404.
func (o ops) getDevice(ctx context.Context, in *DeviceRef) (*Device, error) {
	sto, _, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	r, err := sto.Get(ctx, subject, in.ID)
	if errors.Is(err, errNotFound) {
		r, err = sto.GetTeamShared(ctx, in.ID)
	}
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("device not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "devices: %v", err)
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
		return nil, zip.Errorf(http.StatusInternalServerError, "devices: %v", err)
	}
	o.recordWith(ctx, "device.share", r.ID, "success", "", map[string]string{"share_scope": r.ShareScope})
	dev := o.deviceView(r, subject)
	return &dev, nil
}

// RevokeDevice unlinks one of the signed-in person's own devices and drops its
// active routing state so nothing dispatches to it.
func (o ops) revokeDevice(ctx context.Context, in *DeviceRef) (*DeviceRevoked, error) {
	sto, _, subject, err := o.store(ctx)
	if err != nil {
		return nil, err
	}
	r, err := sto.Revoke(ctx, subject, in.ID, o.s.State.now())
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("device not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "devices: %v", err)
	}
	o.record(ctx, "device.revoke", r.ID)
	return &DeviceRevoked{ID: r.ID, Revoked: true}, nil
}
