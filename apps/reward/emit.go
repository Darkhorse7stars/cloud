package reward

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/orm"
	"zap-proto.io/zip"

	"hanzo.ai/reward/catalog"
	"hanzo.ai/reward/engine"
	"hanzo.ai/reward/refuse"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
)

// emitTimeout bounds one statement to the rules engine.
const emitTimeout = 30 * time.Second

// state is what the feeders share: the engine, the store beside it, and the lease
// the loops that must run once per deployment are held under.
type state struct {
	roll rolled
	eng  *engine.Engine
	db   orm.DB
	base cloud.Base
}

// emit states one event to the rules engine, in process. The engine is idempotent
// by the event's id: the same id again is the same claim, so a feeder that runs
// twice, or two replicas that both see a delivery, award nothing twice. An event
// the catalog refuses is a feeder bug and comes back as the refusal.
func (s *state) emit(ctx context.Context, ev catalog.Event) (engine.Outcome, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emitTimeout)
	defer cancel()
	out, err := s.eng.Evaluate(ctx, ev)
	if err != nil {
		if refuse.Is(err) {
			return out, fmt.Errorf("reward: %s %s refused: %w", ev.Type, ev.ID, err)
		}
		return out, fmt.Errorf("reward: %s %s: %w", ev.Type, ev.ID, err)
	}
	return out, nil
}

// claimed is how many claims an outcome made now.
func claimed(out engine.Outcome) int {
	n := 0
	for _, d := range out.Decisions {
		if d.Result == engine.Claimed {
			n++
		}
	}
	return n
}

// platform reports whether the caller of a plane op is the platform: the brand
// whose deployment this is, or the admin org. A plane op names no member, so only
// a peer that acts for one of these may state events or read across tenants.
func platform(ctx context.Context) bool {
	org, ok := cloud.Tenant(ctx)
	return ok && (org == cloud.Brand() || org == authz.AdminOrg)
}

// errNotPlatform is the refusal for a plane op asked by anyone else.
var errNotPlatform = zip.ErrForbidden("reward: only the platform states events")

// planeState holds the live mounted state served by internal plane ops.
var planeState atomic.Pointer[state]

// planeReg serializes registration of reward's internal plane ops so concurrent
// or retried embedded mounts never race in zip.registerTyped or duplicate ops
// on the shared cloud.Plane() app.
var planeReg struct {
	sync.Mutex
	app *zip.App
}

// active returns the currently mounted reward state for a plane op, falling
// back to the receiver when a test invokes the handler method directly.
func (s *state) active() (*state, error) {
	if cur := planeState.Load(); cur != nil {
		return cur, nil
	}
	if s != nil && s.eng != nil {
		return s, nil
	}
	return nil, zip.Errorf(http.StatusServiceUnavailable, "reward: not ready")
}

// exposePlane publishes all reward internal plane ops once per cloud.Plane()
// instance. Called synchronously at the start of Use before any store I/O so
// plane registration finishes before ServePlanes freezes cloud.Plane(), and
// skips registration if the plane is already frozen on a late/degraded retry.
func exposePlane() {
	planeReg.Lock()
	defer planeReg.Unlock()
	p := cloud.Plane()
	if planeReg.app == p || p.Frozen() {
		return
	}
	var s state
	s.exposeGitHubOn(p)
	s.exposeProfilesOn(p)
	s.exposeLevelsOn(p)
	planeReg.app = p
}

// exposeGitHub publishes the GitHub delivery on the internal plane. Use calls it.
func (s *state) exposeGitHub() {
	exposePlane()
}

func (s *state) exposeGitHubOn(p *zip.App) {
	p.Post("/reward/github", s.github,
		zip.WithOperationID(client.RewardGitHub),
		zip.WithSummary("Tell the rewards program one verified GitHub delivery"))
	p.Post("/reward/event", s.event,
		zip.WithOperationID(client.RewardEvent),
		zip.WithSummary("State one event to the rewards program's rules engine"))
}

// event states one event another process saw, as the catalog lists it. The engine
// refuses what is not exactly an event of the catalog, and a refusal is the
// caller's bug, answered 400. Only the platform asks.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (s *state) event(ctx context.Context, in *client.RewardEventIn) (*client.RewardEventOut, error) {
	if !platform(ctx) {
		return nil, errNotPlatform
	}
	cur, err := s.active()
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("event: an event is required")
	}
	fields, err := in.FieldMap()
	if err != nil {
		return nil, zip.ErrBadRequest("event: " + err.Error())
	}
	ev := catalog.Event{ID: in.ID, Type: in.Type, Subject: in.Subject, Org: in.Org, Fields: fields, At: time.Now().UTC()}
	if len(in.Evidence) > 0 {
		var e catalog.Evidence
		if err := json.Unmarshal(in.Evidence, &e); err != nil {
			return nil, zip.ErrBadRequest("event: evidence is not evidence")
		}
		ev.Evidence = &e
	}
	out, err := cur.emit(ctx, ev)
	if err != nil {
		if refuse.Is(err) {
			return nil, zip.ErrBadRequest(err.Error())
		}
		return nil, zip.Errorf(502, "event: %v", err)
	}
	return &client.RewardEventOut{Claims: claimed(out)}, nil
}

// github takes one GitHub webhook delivery, as the provider app verified it, and
// states what it earns to the rules engine. A delivery that earns nothing is
// answered with the reason, never failed, so GitHub is not asked to retry it.
// Only the platform asks.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (s *state) github(ctx context.Context, in *client.GitHubDelivery) (*client.GitHubTold, error) {
	if !platform(ctx) {
		return nil, errNotPlatform
	}
	cur, err := s.active()
	if err != nil {
		return nil, err
	}
	if in == nil || in.Event == "" || len(in.Body) == 0 {
		return nil, zip.ErrBadRequest("github: event and body are required")
	}
	n, why, err := cur.delivery(ctx, in.Event, in.Delivery, in.Body)
	if err != nil {
		if errors.Is(err, errUnreadable) {
			return nil, zip.ErrBadRequest("github: " + err.Error())
		}
		return nil, zip.Errorf(502, "github: %v", err)
	}
	return &client.GitHubTold{Events: n, Reason: why}, nil
}
