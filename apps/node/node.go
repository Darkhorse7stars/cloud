// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

// Deployment knobs.
const (
	// envAllow and envDeny are the operator's overlay on the per-platform command
	// defaults. Allow is the ONLY way a dangerous command (camera.snap,
	// screen.record, sms.send…) becomes reachable at all; Deny wins over both.
	envAllow = "CLOUD_BOT_ALLOW"
	envDeny  = "CLOUD_BOT_DENY"
)

const (
	// defaultInvokeTimeout is what a caller that names none gets; maxInvokeTimeout
	// bounds the ones that do, so a single request cannot pin a node's socket (and
	// a peer's connection) for an unbounded stretch.
	defaultInvokeTimeout = 30 * time.Second
	maxInvokeTimeout     = 5 * time.Minute

	// maxNodeID bounds the {id} path param before it is looked up. An oversize id
	// is not a node this org has, so it answers exactly like an absent one.
	maxNodeID = 256
)

// state is the plane's one value: the registry. The deployment's policy is not
// here — it is bound into the registry's gate, where it is applied, and a second
// copy beside it would be a second answer to the same question.
type state struct {
	reg *Registry
}

// running holds the presence-renew loop so Shutdown can end it. It is package
// state because Shutdown is a package function (cloud.Plugin.Shutdown), and
// there is one node plane per process.
var running struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	stop   func() // stops answering the other pods
}

// Mount brings up the registry and registers /v1/node/{connect,,{id}/invoke,peer}.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("node: nil app")
	}
	if luxlog.Default() == nil {
		return errors.New("node.Use:  nil luxlog.Default()")
	}
	base := cloud.NewBase(deps, "node")

	// Auth is AuthIAM as a statement of fact, not a setting: every route here
	// requires a principal the gateway validated against IAM, so there is no
	// deployment of this file in which an anonymous caller reaches a node.
	mode := Mode{Auth: AuthIAM, Allow: envList(envAllow), Deny: envList(envDeny)}

	opts := []Option{WithGate(gate(mode))}
	var stopServing = func() {}
	if base.Coord != nil && base.Coord.Shared() {
		c := BusCluster(base.Coord)
		c.Logger = base.Log
		opts = append(opts, WithCluster(c))
	}
	reg := NewRegistry(opts...)
	if base.Coord != nil && base.Coord.Shared() {
		stopServing = reg.Serve(base.Coord)
	}

	s := &cloud.Service[state]{Base: base, State: state{reg: reg}}
	routes(app, s, deps)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { reg.Run(ctx); close(done) }()
	running.mu.Lock()
	running.cancel, running.done, running.stop = cancel, done, stopServing
	running.mu.Unlock()

	base.Log.Info("node plane mounted", "brand", cloud.Brand(), "allow", len(mode.Allow), "deny", len(mode.Deny))
	return nil
}

// Shutdown ends the presence-renew loop, which releases this replica's claims on
// the way out so peers stop forwarding into a pod that is draining.
func Shutdown(ctx context.Context) error {
	running.mu.Lock()
	cancel, done, stop := running.cancel, running.done, running.stop
	running.cancel, running.done, running.stop = nil, nil, nil
	running.mu.Unlock()
	if cancel == nil {
		return nil
	}
	stop()
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time. Run by
// `make -C apps/node describe` and by the Dockerfile before every build.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// ops binds the mounted Service so each op can be a method value — the only bound
// form cmd/zipdoc can lift prose from. It carries STATE and no logic.
type ops struct{ s *cloud.Service[state] }

// routes registers the surface. The untyped handlers that RETURN an error are
// wrapped in cloud.Terminal because this subsystem mounts AFTER the commerce
// embed, whose /v1 error filter rewrites any error a downstream handler
// PROPAGATES into a 500 — which would turn every refusal here (the 403 that is
// the tenant boundary, the 404 that is a node in another org) into an
// indistinguishable server error. The peer hop needs no wrapper: it writes every
// answer itself and returns nil, so nothing reaches that filter.
//
// THREE OF THE FOUR ROUTES STAY UNTYPED, each for a wire reason named at its
// registration below. A typed op answers ONE marshalled value at ONE declared
// success status, and these three do not.
func routes(app cloud.Router, s *cloud.Service[state], deps cloud.Deps) {
	// cloud.Bridge is not installed here. Whoever composes the program installs it
	// once at the root — after the identity check that mints the validated org and
	// before any subsystem registers a route (serve.go) — because that order is a
	// property of the whole program and no subsystem can assert it for itself.

	// One transport for the process, not one per dial: it carries the uptime a
	// node reads out of the handshake, which is the process's, not the socket's.
	ws := NodeWS(s.State.reg, WSOptions{ServerVersion: deps.Version, Logger: s.Log})

	g := app.Group("/v1/node")
	// The socket nodes dial. The upgrade itself is refused without a validated
	// principal: the transport reads the org off the request, and off-gateway that
	// header is a client's claim until a principal proves otherwise — which would
	// let anyone attach a node into any tenant.
	//
	// UNTYPED BY DESIGN: this is a WebSocket upgrade. It answers 101 and then the
	// connection is a duplex frame stream for the life of the node, which is not a
	// status a typed op can declare or a value it can return.
	g.Raw(http.MethodGet, "/connect", cloud.Terminal(cloud.Handle(s, func(_ *cloud.Service[state], c *zip.Ctx) error {
		if _, ok := principal.Org(c); !ok {
			return principal.Refused(c)
		}
		return ws(c)
	})))

	o := ops{s: s}
	// Registered on the ROOT group with the last segment as the path, the way
	// run.go registers /v1/bot/runs: g.Get("") on a /v1/node group would
	// normalise to "/v1/node/", and a trailing slash in the document is a
	// trailing slash in every generated SDK.
	root := app.Group("/v1/node")
	root.Get("", o.listNodes)
	root.Post("/:id/call", o.callNode)

	// UNTYPED BY DESIGN: a policy refusal here is a 403 carrying a DOMAIN body —
	// {"error":"denied","code":…,"reason":…} — that a client switches on, and the
	// SAME body is returned both for a pre-flight sanitize refusal and for the
	// node's own denial. A typed op's only way to refuse is to RETURN an error,
	// which zip renders as its RFC 9457 problem members; writing the
	// body from inside the op does not escape it either, because a nil Out makes
	// zip stamp cmp.Or(op.Status, 204) over the 403. Same class as apps/ml's
	// in-band 402 and task #78's multi-status responses. It also needs the
	// caller's X-Device-Id (callerOf), which no In field may carry: a caller that
	// could name its own device could pre-approve its own system.run.
	g.Raw(http.MethodPost, "/:id/invoke", cloud.Terminal(cloud.Handle(s, invokeNode)))

	// The machine hop. It carries no user identity and authenticates with its own
	// token, so it is deliberately outside the principal gate the routes above use.
	//
	// UNTYPED BY DESIGN, and NATIVE: Registry.PeerInvoke writes its own bytes on
	// a zip Ctx, so there is no adapter here and no wildcard. Its refusals are
	// text/plain — 503 "peer forwarding disabled", 403 "forbidden", 400 — where
	// every propagated zip error is an RFC 9457 problem document; its success is
	// bare application/json terminated by a newline, which c.JSON does not send;
	// and its org arrives IN THE BODY, correct for a forward authenticated by a
	// shared token and exactly what an In field must never be.
	app.Group("/v1/node").Raw(http.MethodPost, "/peer/invoke", s.State.reg.PeerInvoke)
}

// The prose for the three raw routes above, declared beside the wire facts that
// keep them raw.
//
// zipdoc lifts a typed op's prose off its handler's doc comment, which is how
// GET /v1/node explains itself. These three have no typed op to lift from, so
// without this they publish an operationId and nothing else — three SDK methods
// that cannot say what they do and three CLI commands with no help. Describe is the
// client for exactly the operations the wire refuses to type; keyed by the fiber
// pattern verbatim, so prose renders only while the router serves the route.
func init() {
	spec.Describe("/v1/node/connect", http.MethodGet,
		"The socket a bot node dials and holds open to become invokable.",
		"Upgrades to a WebSocket and keeps it for the life of the node. cloud writes a "+
			"challenge frame immediately; the node answers with a connect frame naming the "+
			"protocol range it speaks, the role `node`, its own node id, and the display name, "+
			"platform, agent version, capabilities and commands it reports for itself. On "+
			"acceptance the session is registered, the node appears in this org's node list, and "+
			"invocations begin arriving as frames on the same connection.\n\n"+

			"The upgrade needs a validated principal and answers 401 without one. The org is the "+
			"gateway's verdict — injected after IAM validation and after any client copy is "+
			"stripped — and is never read from the request itself, because a caller that could "+
			"name an org could attach a machine into someone else's tenant.\n\n"+

			"A request carrying an Origin header is refused outright. A node is a daemon and a "+
			"browser has no business here; since no same-origin policy applies to WebSockets, a "+
			"page could otherwise ride a signed-in viewer's session into registering a node. "+
			"Removing the whole category is the gate, not an allowlist of brand domains. The "+
			"handshake deadline is one fixed instant rather than a per-read timer, so a peer "+
			"cannot hold a pre-handshake socket open indefinitely by sending frames this endpoint "+
			"ignores.\n\n"+

			"Two things to get right. Everything the node declares about itself — capabilities, "+
			"commands, platform — is a SELF-REPORT: it is useful to show and never load-bearing, "+
			"because what the node may actually be asked to run is decided at this socket against "+
			"the deployment's allowlist. And a node can only ever answer calls placed on its own "+
			"connection: correlation ids are minted under the connection id and checked against "+
			"it, so naming another node's in-flight call resolves nothing.")

	spec.Describe("/v1/node/:id/invoke", http.MethodPost,
		"Ask one of your connected machines to run a command, and get its answer back.",
		"Sends {command, params, timeoutMs, idempotencyKey} to the named node and answers with "+
			"what the node returned: {ok, payload, code, message}, where payload is the node's own "+
			"JSON passed through — cloud routes the call, it does not interpret the result. A "+
			"reply that is not valid JSON becomes an empty payload rather than corrupting the "+
			"response, which ok and code already qualify.\n\n"+

			"Neither the node nor the org is a body field: the node is the path and the org is the "+
			"caller's validated identity, and a field for either would be a field somebody could "+
			"set to a stranger's. A validated principal is required (401 without one), and a node "+
			"id that belongs to another org answers exactly like one that does not exist — not "+
			"found — so this cannot be used to probe another tenant's fleet.\n\n"+

			"Authorization happened ONCE, at the socket, on the replica holding that node — the "+
			"only place that knows what the node declared it can do. A node attached to a "+
			"different replica is reached through the peer forward and is authorized by the same "+
			"code with the same session in hand, so a local node and a forwarded one cannot get "+
			"different answers. The timeout defaults to 30s and is clamped to 5 minutes, so one "+
			"request can never pin a node's socket open indefinitely.\n\n"+

			"system.run is rewritten before dispatch: its approval control fields are re-derived "+
			"from the approval record and whatever the caller claimed is discarded, because a "+
			"caller that could pre-approve itself is the whole thing approvals exist to prevent. "+
			"No approval registry is wired today, so an invocation CLAIMING an approval is refused "+
			"while an ordinary one is unaffected.\n\n"+

			"The one thing to get right: a refusal is a 403 carrying a DOMAIN body — "+
			"{error, code, reason} — not the flat error envelope the rest of cloud returns, and "+
			"the same body comes back whether the pre-flight sanitize refused it or the node's own "+
			"gate did. Switch on `code`. The remaining failures are ordinary statuses: the node "+
			"not answering in time is 504, and a node that disconnected or could not be reached is "+
			"502.")

	spec.Describe(PeerInvokePath, http.MethodPost,
		"Replica-to-replica forward of one invocation to the pod holding the node's socket.",
		"A machine hop, not a caller-facing route. A node's socket lands on one replica while "+
			"invocations land on any, so the replica that took the request forwards it here to the "+
			"one that actually holds the node, and returns that answer as its own.\n\n"+

			"It authenticates with the shared peer token, compared in constant time, and carries "+
			"no user identity at all. That is why the org arrives IN THE BODY here: the forwarding "+
			"replica already derived it from a gateway-validated header, so the value is a fact "+
			"being relayed rather than a claim being made. On any caller-facing route the same "+
			"field would be a cross-tenant invoke primitive.\n\n"+

			"It fails closed on its own configuration: with no peer token set, or a half-wired "+
			"cluster that has presence but no way to forward, it serves 503 and forwards nothing "+
			"— an unauthenticated endpoint that takes an org from a body is precisely the hole. A "+
			"missing or wrong token is 403, and the forwarded body is bounded.\n\n"+

			"Two things to get right. Its refusals are text/plain rather than the JSON every zip "+
			"error uses, so a client decoding them as JSON will fail on the error path only. And "+
			"an invocation that RAN but was denied still answers 200 here, carrying a stable error "+
			"token in the JSON body — no such node, timeout, node gone, denied, failed — which the "+
			"calling replica maps back onto the status codes a caller sees. Authorization already "+
			"ran on this replica at the socket and is deliberately not repeated.")
}

// ---------------------------------------------------------------------------
// GET /v1/node
// ---------------------------------------------------------------------------

// nodeView is one connected node as an operator sees it. Everything in it is the
// node's own self-report — useful to show, never load-bearing: what a node may
// be ASKED to do is the allowlist and the declared commands, checked at the
// socket, not this list.
type nodeView struct {
	// ID is the node's own identifier within the org — the value
	// POST /v1/node/{id}/invoke addresses it by.
	ID string `json:"id"`
	// DisplayName is the human name the node reported for itself.
	DisplayName string `json:"displayName,omitempty"`
	// Platform is the operating system and architecture the node reported.
	Platform string `json:"platform,omitempty"`
	// Version is the node agent's own version string.
	Version string `json:"version,omitempty"`
	// Caps is the capability list the node reported. It is a self-report, useful
	// to SHOW and never load-bearing: what a node may actually be asked to do is
	// decided at the socket by the deployment's allowlist.
	Caps []string `json:"caps"`
	// Commands is the command list the node reported. Same standing as Caps: a
	// self-report, checked again at the socket before anything runs.
	Commands []string `json:"commands"`
	// ConnectedAt is when this node's socket was established, RFC3339 UTC.
	ConnectedAt string `json:"connectedAt"`
}

// nodesView is the org's live node list.
type nodesView struct {
	// Nodes is every node of the caller's org with a live socket to THIS replica,
	// ordered by id. A node connected to a different replica is not in it.
	Nodes []nodeView `json:"nodes"`
}

// nodesQuery is the node list's input. It carries nothing: which nodes a caller
// sees is entirely their validated org's.
type nodesQuery struct{}

// listNodes returns the caller org's currently connected bot nodes: what each one
// calls itself, the platform it runs on, its agent version, when its socket was
// established, and the capabilities and commands it reported.
//
// Only this org's nodes are listed — the org is half of every key in the table it
// reads — and only nodes attached to THIS replica, because the list is of live
// sockets rather than of registrations. The capability and command lists are the
// node's own self-report: useful to show, never load-bearing, because what a node
// may actually be asked to do is decided at the socket against the deployment's
// allowlist.
func (o ops) listNodes(ctx context.Context, _ *nodesQuery) (*nodesView, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	sessions := o.s.State.reg.List(org)
	out := make([]nodeView, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, nodeView{
			ID:          sess.Key.NodeID,
			DisplayName: sess.DisplayName,
			Platform:    sess.Platform,
			Version:     sess.Version,
			Caps:        nonNil(sess.Caps),
			Commands:    nonNil(sess.Commands),
			ConnectedAt: sess.ConnectedAt.UTC().Format(time.RFC3339),
		})
	}
	// A map has no order; a list a human reads should have one.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return &nodesView{Nodes: out}, nil
}

// ---------------------------------------------------------------------------
// POST /v1/node/{id}/call — typed invocation projected to /v1/mcp, CLI, SDKs
// ---------------------------------------------------------------------------

// callNodeIn invokes a command (computer.*, browser.proxy, mcp.tools, mcp.call,
// device.info, etc.) on a connected machine in the caller's org.
type callNodeIn struct {
	// ID is the connected node's identifier within the caller's org (from GET /v1/node).
	ID string `path:"id"`
	// Command is the declared node command to run (e.g. "computer.screenshot",
	// "browser.proxy", "mcp.tools", "mcp.call", "device.info").
	Command string `json:"command"`
	// Params is an optional JSON object of arguments for the command.
	Params json.RawMessage `json:"params,omitempty"`
	// TimeoutMs bounds how long cloud waits for the node (default 30s, max 5m).
	TimeoutMs int `json:"timeoutMs,omitempty"`
	// IdempotencyKey optionally deduplicates retried invocations.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

// callNode asks one of the caller org's connected machines to execute a declared
// command (such as computer control, browser proxy, or local MCP tool call) and
// returns the node's JSON answer. Projected into POST /v1/mcp so mobile apps,
// cloud agents, and third-party MCP clients can control linked machines securely
// under the caller's IAM-validated organization.
func (o ops) callNode(ctx context.Context, in *callNodeIn) (*invokeView, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	nodeID := strings.TrimSpace(in.ID)
	if nodeID == "" {
		return nil, zip.ErrBadRequest("a node id is required")
	}
	if len(nodeID) > maxNodeID {
		return nil, zip.ErrNotFound("no such node for this org")
	}
	command := strings.TrimSpace(in.Command)
	if command == "" {
		return nil, zip.ErrBadRequest("command is required")
	}

	key := NodeKey{Org: org, NodeID: nodeID}
	params := in.Params
	if command == CommandSystemRun {
		var p SystemRunParams
		if len(params) > 0 && json.Unmarshal(params, &p) != nil {
			return nil, zip.ErrBadRequest("invalid system.run params")
		}
		next, d := SanitizeSystemRun(key, p, Caller{}, nil, time.Now())
		if !d.Allow {
			return nil, zip.ErrForbidden(d.Reason)
		}
		b, err := json.Marshal(next)
		if err != nil {
			return nil, zip.ErrInternal("bot: could not re-encode system.run params")
		}
		params = b
	}

	timeout := defaultInvokeTimeout
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	if timeout > maxInvokeTimeout {
		timeout = maxInvokeTimeout
	}

	res, err := o.s.State.reg.Invoke(ctx, key,
		InvokeFrame(key, command, params, timeout, strings.TrimSpace(in.IdempotencyKey)), timeout)

	var denied *Denied
	switch {
	case err == nil:
		return &invokeView{OK: res.OK, Payload: payloadJSON(res.Payload), Code: res.Code, Message: res.Message}, nil
	case errors.As(err, &denied):
		return nil, zip.ErrForbidden(denied.Message)
	case errors.Is(err, ErrNoSuchNode):
		return nil, zip.ErrNotFound("no such node for this org")
	case errors.Is(err, ErrInvokeTimeout):
		return nil, zip.Errorf(http.StatusGatewayTimeout, "bot: the node did not answer within %s", timeout)
	case errors.Is(err, ErrNodeGone):
		return nil, zip.Errorf(http.StatusBadGateway, "bot: the node disconnected before it answered")
	default:
		o.s.Log.Warn("bot: call failed", "org", org, "node", nodeID, "command", command, "err", err)
		return nil, zip.Errorf(http.StatusBadGateway, "bot: the node could not be reached")
	}
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// ---------------------------------------------------------------------------
// POST /v1/node/{id}/invoke
// ---------------------------------------------------------------------------

// invokeBody is one invocation as a caller writes it. There is no node id and no
// org in it: the node is the path, the org is the caller's identity, and a field
// for either would be a field someone could set to a stranger's.
type invokeBody struct {
	Command        string          `json:"command"`
	Params         json.RawMessage `json:"params,omitempty"`
	TimeoutMs      int             `json:"timeoutMs,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
}

// invokeView is what the node answered. payload is the node's own JSON, passed
// through: cloud routes the call, it does not interpret the result.
type invokeView struct {
	// OK reports whether the node completed the command without error.
	OK bool `json:"ok"`
	// Payload is the node's raw JSON answer when valid JSON was returned.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Code is the stable error code returned by the node when OK is false.
	Code string `json:"code,omitempty"`
	// Message is a human-readable diagnostic returned by the node on failure.
	Message string `json:"message,omitempty"`
}

// deniedView is a refusal, carrying the stable code a client switches on.
type deniedView struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

func invokeNode(s *cloud.Service[state], c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok {
		return principal.Refused(c)
	}
	nodeID := strings.TrimSpace(c.Param("id"))
	if nodeID == "" {
		return zip.ErrBadRequest("a node id is required")
	}
	if len(nodeID) > maxNodeID {
		return zip.ErrNotFound("no such node for this org")
	}
	var in invokeBody
	if err := c.Bind(&in); err != nil {
		return zip.ErrBadRequest("invalid invoke body")
	}
	command := strings.TrimSpace(in.Command)
	if command == "" {
		return zip.ErrBadRequest("command is required")
	}

	key := NodeKey{Org: org, NodeID: nodeID}
	params := in.Params
	if command == CommandSystemRun {
		// system.run carries control fields (approved, approvalDecision) that a
		// caller must not be able to set for itself. Sanitizing re-derives them
		// from the approval record and drops whatever was claimed.
		//
		// The store is nil: no approval registry is wired yet, so an invocation
		// that CLAIMS an approval is refused (APPROVALS_UNAVAILABLE) while an
		// ordinary one is unaffected. Fail-closed in the direction that matters.
		var p SystemRunParams
		if len(params) > 0 && json.Unmarshal(params, &p) != nil {
			return zip.ErrBadRequest("invalid system.run params")
		}
		next, d := SanitizeSystemRun(key, p, callerOf(c), nil, time.Now())
		if !d.Allow {
			return c.JSON(http.StatusForbidden, deniedView{Error: "denied", Code: d.Code, Reason: d.Reason})
		}
		b, err := json.Marshal(next)
		if err != nil {
			return zip.ErrInternal("bot: could not re-encode system.run params")
		}
		params = b
	}

	timeout := defaultInvokeTimeout
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	if timeout > maxInvokeTimeout {
		timeout = maxInvokeTimeout
	}

	res, err := s.State.reg.Invoke(c.Context(), key,
		InvokeFrame(key, command, params, timeout, strings.TrimSpace(in.IdempotencyKey)), timeout)

	var denied *Denied
	switch {
	case err == nil:
		return c.JSON(http.StatusOK, invokeView{OK: res.OK, Payload: payloadJSON(res.Payload), Code: res.Code, Message: res.Message})
	case errors.As(err, &denied):
		return c.JSON(http.StatusForbidden, deniedView{Error: "denied", Code: denied.Code, Reason: denied.Message})
	case errors.Is(err, ErrNoSuchNode):
		// The same answer a node in another tenant gets, which is the point.
		return zip.ErrNotFound("no such node for this org")
	case errors.Is(err, ErrInvokeTimeout):
		return zip.Errorf(http.StatusGatewayTimeout, "bot: the node did not answer within %s", timeout)
	case errors.Is(err, ErrNodeGone):
		return zip.Errorf(http.StatusBadGateway, "bot: the node disconnected before it answered")
	default:
		s.Log.Warn("bot: invoke failed", "org", org, "node", nodeID, "command", command, "err", err)
		return zip.Errorf(http.StatusBadGateway, "bot: the node could not be reached")
	}
}

// payloadJSON passes a node's answer through only if it IS JSON. A node that
// answered with something else would otherwise corrupt this response body; the
// empty payload says "nothing usable came back", which the ok/code fields
// already qualify.
func payloadJSON(b []byte) json.RawMessage {
	if len(b) == 0 || !json.Valid(b) {
		return nil
	}
	return json.RawMessage(b)
}

// callerOf is who asked, as the approval rules bind it.
//
// Scopes are deliberately EMPTY. They would only ever widen what a caller may
// do — holding operator.approvals is what lets one pre-approve its own
// system.run without a record — and cloud's identity boundary mints no scope
// header, so the only way to fill them would be to read one a client can write.
// A caller that could name its own scopes could grant itself the exact
// permission the approval system exists to withhold.
func callerOf(c *zip.Ctx) Caller {
	return Caller{DeviceID: strings.TrimSpace(c.Header("X-Device-Id"))}
}

// ---------------------------------------------------------------------------
// The gate
// ---------------------------------------------------------------------------

// gate is the deployment's policy, bound once and run at every socket.
func gate(mode Mode) Gate {
	return func(s *Session, command string, params json.RawMessage) error {
		if d := Check(s, command, argvOf(command, params), mode); !d.Allow {
			return &Denied{Code: d.Code, Message: d.Reason}
		}
		return nil
	}
}

// argvOf is the argv Check consults for the host-exec commands where the argv IS
// the command being run. For everything else there is none, and Check ignores it.
func argvOf(command string, params json.RawMessage) []string {
	if command != CommandSystemRun || len(params) == 0 {
		return nil
	}
	var p SystemRunParams
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	argv, _, d := ResolveSystemRunCommand(p.Command, p.RawCommand)
	if !d.Allow {
		return nil
	}
	return argv
}

func envList(name string) []string { return splitList(env.Or(name, "")) }

func splitList(v string) []string {
	var out []string
	for part := range strings.SplitSeq(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
