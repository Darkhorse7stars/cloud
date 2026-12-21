// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	devicespeer "hanzo.ai/cloud/client/devices"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/coord"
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
// The decision is made where the request is validated, and again where a machine
// takes the job (mayRun): a job can wait in a queue as long as it likes, and the share,
// the membership or the device that admitted it may be gone by then. The engine is a
// dependency this binary wraps, never forks, and a worker's own checks are a second
// wall rather than a replacement for this one.

const (
	// submitter is the input field a worker reads to learn who sent a job. The
	// gate writes it from the validated principal and drops whatever the body said.
	submitter = "_submitter"
	// registryWithin bounds one question to the device registry.
	registryWithin = 5 * time.Second
)

// A machine is named in a queue by the id the device registry issued it at link, and
// by nothing its owner typed: a name is display, two machines may carry one, and a
// queue that went by it would hand work to whoever took the name first. The
// spellings a worker polls are `queue:<id>.p1..p4`, `gpu:<id>` and `hanzod:<id>`
// with an optional `.high` or `.low`, `queue:any.p1..p4` for every machine of the
// org, and the shared lane `gpu-jobs`. A queue that went by a name, or by an org and
// a name, is not one a worker polls.
const deviceToken = `(?:dev|src)_[0-9a-f]{32}`

// deviceID is a device id alone: what a worker claims the shared lane under once it is linked.
var deviceID = regexp.MustCompile(`^` + deviceToken + `$`)

var (
	hostQueue   = regexp.MustCompile(`^queue:(` + deviceToken + `)\.p[1-4]$`)
	legacyQueue = regexp.MustCompile(`^(?:gpu|hanzod):(` + deviceToken + `)(?:\.(?:high|low))?$`)
	anyQueue    = regexp.MustCompile(`^queue:any\.p[1-4]$`)
	sharedLane  = regexp.MustCompile(`^(?:gpu|gpu-jobs)(?:\.(?:high|low))?$`)
)

// shape says whom a queue's work is for.
type shape int

const (
	// shapeOpen is work for no machine in particular: an app's own queue.
	shapeOpen shape = iota
	// shapeHost is work for one machine, named by its device id.
	shapeHost
	// shapeLane is work for whichever machine of the org takes it.
	shapeLane
)

// queue is a task queue name read for what it addresses.
type queue struct {
	shape  shape
	device string
}

// classify reads a queue name as a worker polls it: exactly, in lower case and unpadded,
// because the engine matches a queue by the bytes it was given. A name that claims a
// worker's prefix or the shared lane in any other spelling is not a queue a worker polls
// and answers false, so it is refused and not forwarded to wait on a queue nobody serves.
// So is a machine's name in one, and so is an org's: neither addresses a machine, and a
// queue that went by one would be work for whoever typed it first.
func classify(raw string) (queue, bool) {
	switch {
	case anyQueue.MatchString(raw), sharedLane.MatchString(raw):
		return queue{shape: shapeLane}, true
	case hostQueue.MatchString(raw):
		return queue{shape: shapeHost, device: hostQueue.FindStringSubmatch(raw)[1]}, true
	case legacyQueue.MatchString(raw):
		return queue{shape: shapeHost, device: legacyQueue.FindStringSubmatch(raw)[1]}, true
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"queue:", "gpu:", "hanzod:"} {
		if strings.HasPrefix(s, prefix) {
			return queue{}, false
		}
	}
	return queue{}, !sharedLane.MatchString(s)
}

// runsShell is a type whose input is a command the claiming host runs. An app's own
// queue is refused it: a command is addressed to a host.
func runsShell(typ string) bool {
	return typ == "hanzod.run" || typ == "FleetDispatchWorkflow"
}

// harmless is a type that runs nothing a submitter wrote: an echo. It is the whole
// list. Every other type a machine takes is host execution on that machine, under
// its owner's identity and token: a render graph names URLs the worker fetches from and
// posts to, a coding job's tools run on the host, a function is user code. Work of any
// other type, or of none, addressed to a specific machine needs that machine's owner's
// say; on the org's shared lane (`gpu-jobs`, `queue:any.p1..p4`), any authenticated
// member of the org may submit it and it runs only where servesLane says (the sender's
// own machine or the org's fleet, never another member's private host).
func harmless(typ string) bool { return typ == "echo" }

// harmlessAll is true when types names something and every one of them is harmless.
func harmlessAll(types []string) bool {
	return len(types) > 0 && !slices.ContainsFunc(types, func(t string) bool { return !harmless(t) })
}

// who is the caller as the gate decides on it.
type who struct {
	org, user    string
	orgAdmin     bool
	app          bool
	foreignSuper bool
}

// admin is an admin of the org the call acts in: the IAM isAdmin bit in the
// person's own home org, minted only from validated claims. An application holds
// neither admin scope, and a SuperAdmin acting in another org is not one.
func (w who) admin() bool { return w.orgAdmin && !w.app }

// member is an authenticated human member of the org the call acts in: not an
// application, and not a platform SuperAdmin acting in another org without
// membership in it.
func (w who) member() bool { return w.user != "" && !w.app && !w.foreignSuper }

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
	inOrgs := false
	for _, s := range strings.Split(r.Header.Get(cloud.HeaderUserOrgs), ",") {
		if strings.TrimSpace(s) == org {
			inOrgs = true
			break
		}
	}
	return who{
		org: org, user: user, app: app,
		orgAdmin:     r.Header.Get(authz.HeaderUserOrgAdmin) == "true" && home == org,
		foreignSuper: home == "admin" && org != "admin" && !inOrgs,
	}, nil
}

// callerPlane reads the caller of a plane op: the one the peer stated, which is the
// one the boundary attested on the request behind it.
func callerPlane(ctx context.Context) who {
	c := cloud.Who(ctx)
	user, org := strings.TrimSpace(c.User), strings.TrimSpace(c.Org)
	home := strings.TrimSpace(c.Owner)
	return who{
		org: org, user: user, app: strings.HasPrefix(user, "app:"),
		orgAdmin:     c.OrgAdmin && home == org,
		foreignSuper: home == "admin" && org != "admin",
	}
}

// hostsOf is the device registry's answer, asked on the plane because the registry
// is the devices app's store: the active device of org that id names, or the devices
// that subject owns. A registry that cannot answer is an error, never an empty list. A
// test replaces it.
var hostsOf = func(ctx context.Context, org, user, id, subject string) ([]client.HostDevice, error) {
	ctx, cancel := context.WithTimeout(cloud.For(ctx, org), registryWithin)
	defer cancel()
	out, err := devicespeer.DevicesHosts(zip.WithCaller(ctx, zip.Caller{Org: org, User: user}),
		&client.HostIn{ID: id, Subject: subject})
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
	// device is the id of the machine the work is for, and the audit trail's name for it.
	device string
	owners []string
}

// authorityOver is the basis on which w may put work on device d, "" for none.
//
//	owner      the device is w's: the person's own, or the org's fleet to the
//	           application identity that linked it
//	org-admin  the device is the org's fleet, and w is an admin of the org
//	team       the device's owner turned on running teammates' jobs on it (the
//	           device's `run_jobs`, off at link); never an application
//
// A person's private device is nobody else's, an org admin's included: the org's
// fleet is the org's to administer and a member's machine is the member's.
func authorityOver(w who, d client.HostDevice) string {
	switch {
	case w.user != "" && w.user == d.Owner:
		return "owner"
	case d.Fleet && w.admin():
		return "org-admin"
	case !d.Fleet && d.Open && !w.app:
		return "team"
	}
	return ""
}

// mayAddress decides whether w may put work of types on queue q, and says on what
// basis. Types is what the work runs: an activity's type, or a workflow's and a
// schedule's.
func mayAddress(ctx context.Context, w who, q queue, types ...string) (grant, *refusal) {
	switch q.shape {
	case shapeOpen:
		if slices.ContainsFunc(types, runsShell) {
			return grant{}, refused(http.StatusForbidden, "hanzod.run runs on a host: address it to a host queue")
		}
		return grant{authority: "member"}, nil
	case shapeLane:
		if !harmlessAll(types) {
			if !w.member() {
				return grant{}, refused(http.StatusForbidden, "work for the org queue requires an authenticated org member")
			}
			if w.admin() {
				return grant{authority: "org-admin"}, nil
			}
			return grant{authority: "member"}, nil
		}
		return grant{authority: "member"}, nil
	}
	if harmlessAll(types) {
		return grant{authority: "member", device: q.device}, nil
	}
	devs, ref := hostDevices(ctx, w, q.device, "")
	if ref != nil {
		return grant{}, ref
	}
	g := grant{device: q.device}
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

// notAQueue is the answer for a name that claims a worker's prefix and is not one a worker
// writes, and says what a machine is called in one.
const notAQueue = "that is not a queue name a worker polls: a machine is named in one by its device id, never by what it is called"

// noHost is the one answer for a machine nobody linked and a machine that is somebody
// else's, so a refusal does not tell a caller which names the org's machines have.
const noHost = "no machine of this org that you may use has that id"

// hostDevices is the active device of w's org that id names, or the devices that
// subject owns; none is a refusal, because work for a machine nobody linked has nobody
// to be safe against.
func hostDevices(ctx context.Context, w who, id, subject string) ([]client.HostDevice, *refusal) {
	devs, err := hostsOf(ctx, w.org, w.user, id, subject)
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
	devs, ref := hostDevices(ctx, w, q.device, "")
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

// servesLane says whether device d may run lane work that s sent: it is s's own
// machine, or the org's fleet for any authenticated member of the org (IAM standing is
// verified by mayRun). The lane runs on whichever machine takes the job, and a job on
// it is host execution (see harmless), so this is what stands between an org member's
// job and a colleague's private laptop. A machine whose owner opted in to teammates'
// jobs (`run_jobs`) takes them addressed to it by name and is not a lane machine for
// anyone else.
func servesLane(s who, d client.HostDevice) bool {
	switch {
	case s.user != "" && s.user == d.Owner:
		return true
	case d.Fleet:
		return s.member()
	}
	return false
}

// standing is IAM's answer, asked of the stored sender as an automation's run asks it,
// to whether a person may still act in an org and administer it. A test replaces it.
var standing = func(ctx context.Context, org, subject string) (*client.Roles, error) {
	ctx, cancel := context.WithTimeout(zip.WithCaller(cloud.For(ctx, org), zip.Caller{Org: org, User: subject}), registryWithin)
	defer cancel()
	return iampeer.IAMRoles(ctx)
}

// ruling is what a claim decides about a job it took off a queue.
type ruling int

const (
	// allowed: the claimer may run it.
	allowed ruling = iota
	// notHere: it is not for this claimer, and may be for another: it goes back.
	notHere
	// void: nobody may run it, because its sender holds no authority over the machine now
	// (the share, the membership or the device that admitted it is gone): it is cancelled.
	void
	// suspect: it carries a seal that does not check. It goes back like a job that is not
	// for this claimer, and the claim raises an alarm: it is not known to be nobody's.
	suspect
)

// mayRun decides whether c, who has just claimed a job of type typ off rawQueue
// carrying input, may run it, and answers the sender the job's seal vouches for.
// Authority was decided when the job was sent; it is decided again here, on the sealed
// sender and on what the registry and IAM say now, because a job can wait in a queue for
// as long as it likes and the world moves.
//
// A job that runs nothing its sender wrote runs anywhere. Anything else runs only if the
// gate sealed it: a job with no seal, or one that does not check, is not one the gate
// admitted and is cancelled, whatever its input says of its sender. Work for a host runs
// only on that host's owner's worker and only while its sender still has authority over
// the device the queue names. Work for the org's shared lane runs only where servesLane
// says, for an active member of the org; an application never sends it.
func mayRun(ctx context.Context, c who, rawQueue, typ string, input json.RawMessage) (ruling, string, string) {
	q, ok := classify(rawQueue)
	if !ok {
		return notHere, notAQueue, ""
	}
	if q.shape == shapeOpen || harmless(typ) {
		return allowed, "", ""
	}
	sent, err := vouch(c.org, typ, rawQueue, input)
	switch {
	case errors.Is(err, errNoSeal):
		return notHere, "the gate has no key to check the job's sender with", ""
	case errors.Is(err, errBadSeal):
		return suspect, "the job's seal does not check: another key, or a forgery", ""
	case err != nil:
		return void, "the job carries no seal the gate made", ""
	}
	s := who{org: c.org, user: sent, app: strings.HasPrefix(sent, "app:")}
	if s.app && q.shape == shapeLane {
		return void, "an application does not send work for any host", ""
	}
	if !s.app {
		got, err := standing(ctx, c.org, sent)
		if err != nil || got == nil {
			return notHere, "the sender's standing could not be read", ""
		}
		if !got.Member {
			return void, "the sender may no longer act in this org", ""
		}
		s.orgAdmin = got.Admin
	}
	v, why := placed(ctx, c, q, s)
	return v, why, sent
}

// placed decides whether the machines c owns are ones sender s's authority reaches:
// the device the queue names, or every device c owns for the lane.
func placed(ctx context.Context, c who, q queue, s who) (ruling, string) {
	device, owner := q.device, ""
	if q.shape == shapeLane {
		device, owner = "", c.user
	}
	devs, ref := hostDevices(ctx, c, device, owner)
	if ref != nil {
		return notHere, ref.msg
	}
	for _, d := range devs {
		if q.shape == shapeHost && authorityOver(s, d) == "" {
			return void, "the sender holds no authority over this machine now"
		}
		if q.shape == shapeLane && !servesLane(s, d) {
			return notHere, "this machine is not one the sender's work may run on"
		}
	}
	return allowed, ""
}

// entitled is nil when c, who serves rawQueue, may report on a job of type typ that
// input says who sent: complete it, fail it, give it up, keep its lease. It is the
// machine half of mayRun, asked without IAM and for every report, so a report is
// refused to the owner of a machine the job could not have been handed to, and the
// sender is taken to be an admin where that is all that stands between a command and
// the org's fleet (mayRun asked IAM when the job was handed out). A job the gate did not
// seal is nobody's to report on.
func entitled(ctx context.Context, c who, rawQueue, typ string, input json.RawMessage) *refusal {
	q, ok := classify(rawQueue)
	if !ok || q.shape == shapeOpen || harmless(typ) {
		return nil
	}
	sent, err := vouch(c.org, typ, rawQueue, input)
	switch {
	case errors.Is(err, errNoSeal):
		return refused(http.StatusServiceUnavailable, "the gate has no key to check the job's sender with")
	case err != nil:
		return refused(http.StatusForbidden, "the job carries no seal the gate made")
	}
	s := who{org: c.org, user: sent, app: strings.HasPrefix(sent, "app:"), orgAdmin: true}
	if v, why := placed(ctx, c, q, s); v != allowed {
		return refused(http.StatusForbidden, why)
	}
	return nil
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

func reservedEval(typ string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(typ)), "eval.")
}

// admit decides whether w may put work of types, carrying input, on rawQueue, and
// records the decision. It answers the queue read, the input as the worker will read
// it, and whether that differs from what was sent: an app's own work on an app's own
// queue passes with only the gate's own fields taken out, and what is addressed to a
// machine is sealed with who sent it. The seal is over the last type named, which is
// the activity's, or the workflow's where there is no activity.
func admit(ctx context.Context, w who, op, rawQueue string, input json.RawMessage, types ...string) (json.RawMessage, bool, *refusal) {
	q, ok := classify(rawQueue)
	var g grant
	var ref *refusal
	switch {
	case !ok:
		ref = refused(http.StatusForbidden, notAQueue)
	case slices.ContainsFunc(types, reservedEval) &&
		(op != "enqueue" || len(types) != 1 || types[0] != evalRun || w.user == "" ||
			q.shape != shapeHost || rawQueue != "gpu:"+q.device):
		ref = refused(http.StatusForbidden, "Eval jobs require a submitter and an assigned device on the internal queue")
	default:
		g, ref = mayAddress(ctx, w, q, types...)
	}
	if ref == nil && ok && q.shape == shapeLane && !harmlessAll(types) && !laneTally.take(w.org+"\x00"+w.user, laneCap) {
		ref = refused(http.StatusTooManyRequests, "too many jobs for the shared lane: wait, or address a host")
	}
	if ref == nil && ok && q.shape != shapeOpen && harmlessAll(types) && !echoTally.take(w.org+"\x00"+w.user, echoCap) {
		ref = refused(http.StatusTooManyRequests, "too many echoes: wait")
	}
	addressed := ok && (q.shape != shapeOpen || slices.ContainsFunc(types, runsShell))
	if ref != nil {
		record(ctx, w, op, rawQueue, types, g, input, ref)
		return nil, false, ref
	}
	if !addressed {
		out, changed := scrub(input)
		return out, changed, nil
	}
	typ := ""
	if len(types) > 0 {
		typ = types[len(types)-1]
	}
	out, ref := seal(w.org, w.user, typ, rawQueue, input)
	if ref != nil {
		return nil, false, ref
	}
	if ref := record(ctx, w, op, rawQueue, types, g, out, nil); ref != nil {
		return nil, false, ref
	}
	return out, true, nil
}

// laneCap is how many jobs one person may put on the shared lane in laneWindow. A job
// on the lane waits for a machine it may run on, and every claim that meets one it
// cannot run sets it back and looks at the next: one sender's pile of them is the
// head of the queue every other worker reads through. echoCap is the same bound for the
// echoes one person sends to any machine's queue or the lane, which run nothing and
// still fill a queue.
var (
	laneCap    = 32
	echoCap    = 256
	laneWindow = time.Minute
)

// tally counts what each sender put on a queue in the clock minute it is in. The count
// is the deployment's (coord.Bound): every replica charges the same window, so a sender
// spread across replicas is held to the cap and not to the cap times the replicas. A
// count that cannot be asked admits nobody: there is no replica's own count to fall back
// to. The cap holds in each clock minute, so a sender that times the turn of one gets up
// to the cap on each side of it.
type tally struct{ name string }

func newTally(name string) *tally { return &tally{name: name} }

var (
	laneTally = newTally("workflow.lane")
	echoTally = newTally("workflow.echo")
)

// take counts one more for key, and says whether it was within limit. Over the limit
// nothing is charged.
func (t *tally) take(key string, limit int) bool {
	sum := sha256.Sum256([]byte(key))
	window := strconv.FormatInt(time.Now().Unix()/int64(laneWindow/time.Second), 10)
	_, ok := coord.Default().Bound(context.Background(), t.name, []coord.Window{{
		Key: hex.EncodeToString(sum[:16]) + ":" + window, Limit: limit, TTL: 2 * laneWindow,
	}})
	return ok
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
		"op": op, "queue": rawQueue, "types": types, "device": g.device, "owners": g.owners,
		"authority": g.authority, "input_bytes": len(input), "input_sha256": hex.EncodeToString(sum[:]),
	}
	rec := audit.Record{
		Actor:    audit.Actor{Org: w.org, Sub: w.user},
		Action:   "workflow.dispatch",
		Resource: audit.Resource{Type: "workflow", ID: cmp.Or(g.device, rawQueue)},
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
