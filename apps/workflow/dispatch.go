// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	devicespeer "hanzo.ai/cloud/client/devices"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// Who may put work on a machine, and who may serve it.
//
// A hanzod worker polls queues named for its host and runs what it claims, and
// `hanzod.run` is a shell command. The engine's store is per org, and the engine
// checks nothing finer than that: every member of an org can start, read, claim and
// complete every activity in it. So the org is the only wall unless this file is
// another: work addressed to a machine goes through here, and it reaches the engine
// only when the caller is the one the machine's owner has made it so.
//
// The decision is made where the request is validated and nowhere else. The engine
// is a dependency this binary wraps, never forks, and a worker's own checks are a
// second wall rather than a replacement for this one.

const (
	// submitter is the input field a worker reads to learn who sent a job. The
	// gate writes it from the validated principal and drops whatever the body said.
	submitter = "_submitter"
	// registryWithin bounds one question to the device registry.
	registryWithin = 5 * time.Second
	// hostAny is the host a worker's `queue:any.pN` names: every machine of the org.
	hostAny = "any"
)

// The queue spellings that name a machine are the ones a worker polls
// (hanzod tasks_worker claim_queues): `queue:<host>.p1..p4`,
// `queue:<org>.<host>.p1..p4`, `queue:any.p1..p4`, `gpu:<host>` and `hanzod:<host>`
// with an optional `.high` or `.low`, and the shared lane `gpu-jobs`.
var (
	hostQueue   = regexp.MustCompile(`^queue:(?:[a-z0-9-]+\.)?([a-z0-9-]+)\.p[1-4]$`)
	legacyQueue = regexp.MustCompile(`^(?:gpu|hanzod):([a-z0-9-]+)(?:\.(?:high|low))?$`)
	sharedLane  = regexp.MustCompile(`^gpu-jobs(?:\.(?:high|low))?$`)
)

// shape says whom a queue's work is for.
type shape int

const (
	// shapeOpen is work for no machine in particular: an app's own queue.
	shapeOpen shape = iota
	// shapeHost is work for one named machine.
	shapeHost
	// shapeLane is work for whichever machine of the org takes it.
	shapeLane
)

// queue is a task queue name read for what it addresses.
type queue struct {
	shape shape
	host  string
}

// classify reads a queue name as a worker would. It answers false for a name that
// claims the `queue:` prefix and is not one a worker writes: that is refused rather
// than treated as an app's own queue, because the prefix is what a worker polls by.
func classify(raw string) (queue, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(s, "queue:"):
		m := hostQueue.FindStringSubmatch(s)
		if m == nil {
			return queue{}, false
		}
		if m[1] == hostAny {
			return queue{shape: shapeLane}, true
		}
		return queue{shape: shapeHost, host: m[1]}, true
	case legacyQueue.MatchString(s):
		return queue{shape: shapeHost, host: legacyQueue.FindStringSubmatch(s)[1]}, true
	case sharedLane.MatchString(s):
		return queue{shape: shapeLane}, true
	}
	return queue{}, true
}

// runsShell is a type whose input is a command the claiming host runs.
func runsShell(typ string) bool {
	return typ == "hanzod.run" || typ == "FleetDispatchWorkflow"
}

// harmless is a type that runs nothing a submitter wrote: a render graph a renderer
// reads, and an echo. Work of any other type, or of none, addressed to a machine
// needs that machine's owner's say; this is the whole list of those that do not.
func harmless(typ string) bool { return typ == "studio.render" || typ == "echo" }

// who is the caller as the gate decides on it.
type who struct {
	org, user string
	orgAdmin  bool
	app       bool
}

// admin is an admin of the org the call acts in: the IAM isAdmin bit in the
// person's own home org, minted only from validated claims. An application holds
// neither admin scope, and a SuperAdmin acting in another org is not one.
func (w who) admin() bool { return w.orgAdmin && !w.app }

// refusal is a refusal the gate answers with, in the engine's own envelope.
type refusal struct {
	status int
	msg    string
}

func (e *refusal) Error() string { return e.msg }

func refused(status int, msg string) *refusal { return &refusal{status: status, msg: msg} }

// zipErr is the refusal as the plane carries it.
func (e *refusal) zipErr() error { return zip.Errorf(e.status, "%s", e.msg) }

// callerHTTP reads the caller off a request that passed gate: the same two facts
// gate decided on, and the three that say what the caller is. The kind and the
// subject must agree, as they do at the device registry: an application's id
// carries the `app:` mark and nobody else's does.
func callerHTTP(r *http.Request) (who, *refusal) {
	user := strings.TrimSpace(r.Header.Get(authz.HeaderUser))
	org, ok := principal.OrgOf(user, r.Header.Get(authz.HeaderOrg))
	if !ok {
		return who{}, refused(http.StatusForbidden, "identity required")
	}
	app := r.Header.Get(principal.HeaderUserIsApp) == "true"
	if app != strings.HasPrefix(user, "app:") {
		return who{}, refused(http.StatusForbidden, "the caller's credential kind and subject disagree")
	}
	home := strings.TrimSpace(r.Header.Get(authz.HeaderUserOwner))
	return who{
		org: org, user: user, app: app,
		orgAdmin: r.Header.Get(authz.HeaderUserOrgAdmin) == "true" && home == org,
	}, nil
}

// callerPlane reads the caller of a plane op: the one the peer stated, which is the
// one the boundary attested on the request behind it.
func callerPlane(ctx context.Context) who {
	c := cloud.Who(ctx)
	user, org := strings.TrimSpace(c.User), strings.TrimSpace(c.Org)
	return who{
		org: org, user: user, app: strings.HasPrefix(user, "app:"),
		orgAdmin: c.OrgAdmin && strings.TrimSpace(c.Owner) == org,
	}
}

// hostsOf is the device registry's answer, asked on the plane because the registry
// is the devices app's store: the active devices of org that answer to host, or that
// subject owns. A registry that cannot answer is an error, never an empty list. A
// test replaces it.
var hostsOf = func(ctx context.Context, org, user, host, subject string) ([]client.HostDevice, error) {
	ctx, cancel := context.WithTimeout(cloud.For(ctx, org), registryWithin)
	defer cancel()
	out, err := devicespeer.DevicesHosts(zip.WithCaller(ctx, zip.Caller{Org: org, User: user}),
		&client.HostIn{Host: host, Subject: subject})
	if err != nil {
		return nil, err
	}
	return out.Devices, nil
}

// grant is what a caller was admitted under.
type grant struct {
	// authority is the basis: member (work no machine owner answers for), owner,
	// org-admin, or team.
	authority string
	host      string
	owners    []string
}

// authorityOver is the basis on which w may put work on device d, "" for none.
//
//	owner      the device is w's: the person's own, or the org's fleet to the
//	           application identity that linked it
//	org-admin  the device is the org's fleet, and w is an admin of the org
//	team       the device's owner shared it with the team AND offered a provider of
//	           it, by their own choice; never an application
//
// A person's private device is nobody else's, an org admin's included: the org's
// fleet is the org's to administer and a member's machine is the member's.
func authorityOver(w who, d client.HostDevice) string {
	switch {
	case w.user != "" && w.user == d.Owner:
		return "owner"
	case d.Fleet && w.admin():
		return "org-admin"
	case !d.Fleet && d.Shared && !w.app:
		return "team"
	}
	return ""
}

// mayAddress decides whether w may put work of types on queue q, and says on what
// basis. Types is what the work runs: an activity's type, or a workflow's and a
// schedule's.
func mayAddress(ctx context.Context, w who, q queue, types ...string) (grant, *refusal) {
	shell := slices.ContainsFunc(types, runsShell)
	switch q.shape {
	case shapeOpen:
		if shell {
			return grant{}, refused(http.StatusForbidden, "hanzod.run runs on a host: address it to a host queue")
		}
		return grant{authority: "member"}, nil
	case shapeLane:
		if shell {
			if !w.admin() {
				return grant{}, refused(http.StatusForbidden, "a command for any host of the org is an org admin's to send: address a host you may use")
			}
			return grant{authority: "org-admin"}, nil
		}
		return grant{authority: "member"}, nil
	}
	if len(types) > 0 && !slices.ContainsFunc(types, func(t string) bool { return !harmless(t) }) {
		return grant{authority: "member", host: q.host}, nil
	}
	devs, ref := hostDevices(ctx, w, q.host, "")
	if ref != nil {
		return grant{}, ref
	}
	g := grant{host: q.host}
	var bases []string
	for _, d := range devs {
		a := authorityOver(w, d)
		if a == "" {
			return grant{}, refused(http.StatusForbidden, noHost)
		}
		if !slices.Contains(bases, a) {
			bases = append(bases, a)
		}
		if !slices.Contains(g.owners, d.Owner) {
			g.owners = append(g.owners, d.Owner)
		}
	}
	g.authority = strings.Join(bases, ",")
	return g, nil
}

// noHost is the one answer for a host nobody linked and a host that is somebody
// else's, so a refusal does not tell a caller which names the org's machines have.
const noHost = "no host of this org that you may use answers to that name"

// hostDevices is the active devices of w's org that answer to host, or that subject
// owns; none is a refusal, because work for a machine nobody linked has nobody to be
// safe against.
func hostDevices(ctx context.Context, w who, host, subject string) ([]client.HostDevice, *refusal) {
	devs, err := hostsOf(ctx, w.org, w.user, host, subject)
	if err != nil {
		return nil, refused(http.StatusServiceUnavailable, "the device registry cannot be reached")
	}
	if len(devs) == 0 {
		return nil, refused(http.StatusForbidden, noHost)
	}
	return devs, nil
}

// mayServe decides whether w may serve queue q: claim from it and report on what it
// claimed. A host's queue is served by that host's owner, which is the identity its
// worker runs under, and by nobody else, an org admin included; the shared lane is
// served by the owner of a linked device of the org.
func mayServe(ctx context.Context, w who, q queue) *refusal {
	switch q.shape {
	case shapeOpen:
		return nil
	case shapeLane:
		if w.user == "" {
			return refused(http.StatusForbidden, "serving the shared lane takes a linked device")
		}
		_, ref := hostDevices(ctx, w, "", w.user)
		return ref
	}
	devs, ref := hostDevices(ctx, w, q.host, "")
	if ref != nil {
		return ref
	}
	for _, d := range devs {
		if w.user == "" || w.user != d.Owner {
			return refused(http.StatusForbidden, noHost)
		}
	}
	return nil
}

// mayTouch decides whether w may read, cancel or signal work already on queue q that
// submitter sent: its sender, an org admin, or the machine's own worker.
func mayTouch(ctx context.Context, w who, q queue, sent string) *refusal {
	if q.shape == shapeOpen || (sent != "" && sent == w.user) || w.admin() {
		return nil
	}
	return mayServe(ctx, w, q)
}

// sender is who the gate stamped on an input.
func sender(input json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m[submitter], &s) != nil {
		return ""
	}
	return s
}

// stamp is input as the worker will read it: an object whose `_submitter` is user,
// whatever the body said, and with none when there is no user to name. Input that is
// not an object cannot carry a stamp, so work for a machine may not be.
func stamp(input json.RawMessage, user string) (json.RawMessage, *refusal) {
	m := map[string]json.RawMessage{}
	if t := bytes.TrimSpace(input); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if err := json.Unmarshal(t, &m); err != nil || m == nil {
			return nil, refused(http.StatusBadRequest, "input must be a JSON object for work addressed to a host")
		}
	}
	for k := range m {
		if strings.EqualFold(k, submitter) {
			delete(m, k)
		}
	}
	if user != "" {
		m[submitter], _ = marshal(user)
	}
	b, err := marshal(m)
	if err != nil {
		return nil, refused(http.StatusBadRequest, "input is not JSON")
	}
	return b, nil
}

// marshal is json.Marshal without rewriting `<`, `>` and `&`, so a command the
// caller sent reaches the worker as written.
func marshal(v any) (json.RawMessage, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// trail is the audit trail the app was mounted with. A process with none audits
// nothing, as the device registry does.
var trail *audit.Recorder

// admit decides whether w may put work of types, carrying input, on rawQueue, and
// records the decision. It answers the queue read, the input as the worker will read
// it, and whether that differs from what was sent: an app's own work on an app's own
// queue passes untouched, and what is addressed to a machine is stamped.
func admit(ctx context.Context, w who, op, rawQueue string, input json.RawMessage, types ...string) (json.RawMessage, bool, *refusal) {
	q, ok := classify(rawQueue)
	var g grant
	var ref *refusal
	switch {
	case !ok:
		ref = refused(http.StatusForbidden, "that is not a queue name a worker polls")
	default:
		g, ref = mayAddress(ctx, w, q, types...)
	}
	addressed := ok && (q.shape != shapeOpen || slices.ContainsFunc(types, runsShell))
	if ref != nil {
		record(ctx, w, op, rawQueue, types, g, input, ref)
		return nil, false, ref
	}
	if !addressed {
		return input, false, nil
	}
	out, ref := stamp(input, w.user)
	if ref != nil {
		return nil, false, ref
	}
	if ref := record(ctx, w, op, rawQueue, types, g, out, nil); ref != nil {
		return nil, false, ref
	}
	return out, true, nil
}

// record appends one `workflow.dispatch` row: who, the host and its owners, the basis
// the caller was admitted under or the reason it was not, and what was sent. Of the
// command it carries only its length and a digest, never the text. A failure to
// record on an admitted dispatch refuses it, because privileged work that cannot be
// accounted for does not run; a refusal that cannot be recorded is still refused.
func record(ctx context.Context, w who, op, rawQueue string, types []string, g grant, input json.RawMessage, deny *refusal) *refusal {
	if trail == nil {
		return nil
	}
	sum := sha256.Sum256(input)
	after := map[string]any{
		"op": op, "queue": rawQueue, "types": types, "host": g.host, "owners": g.owners,
		"authority": g.authority, "input_bytes": len(input), "input_sha256": hex.EncodeToString(sum[:]),
	}
	rec := audit.Record{
		Actor:    audit.Actor{Org: w.org, Sub: w.user},
		Action:   "workflow.dispatch",
		Resource: audit.Resource{Type: "workflow", ID: cmp.Or(g.host, rawQueue)},
		Auth:     audit.AuthContext{Method: "jwt"},
		Outcome:  audit.Outcome{Result: "success", Status: http.StatusOK},
	}
	if deny != nil {
		rec.Outcome = audit.Outcome{Result: "deny", Status: deny.status, Reason: deny.msg}
	}
	rec.After, _ = json.Marshal(after)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryWithin)
	defer cancel()
	if _, err := trail.Append(ctx, rec); err != nil && deny == nil {
		return refused(http.StatusServiceUnavailable, "the dispatch could not be recorded")
	}
	return nil
}
