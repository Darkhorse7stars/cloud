package content

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/sdk"
	"github.com/zap-proto/zip"
)

// channels.go is the REAL Distributor: the edge that fans a published/queued content
// item OUT to a brand's social channels. It sends nothing itself. Social
// (apps/social) is the ONE publish and schedule lifecycle for every org: it owns the
// connected accounts, the scheduler, the publish edge and the post's state. Content
// asks it, in-process over the plane, exactly as any other surface does:
//
//	social_channels_list  → the org's connected channels
//	social_post_create    → one post per target channel, with an idempotency key
//
// A post therefore exists ONCE, in social, whichever surface made it, and its state
// (scheduled, submitted, published, failed, rejected) is the provider's answer as
// social recorded it — never inferred here from a call having returned.
//
// ONE POST per channel, keyed by (item, channel). The key is the idempotency guard
// that does not depend on this process: a retry, a re-transition or a second
// publisher whose lease was stolen mid fan-out asks social for the same keyed post
// and gets the one that exists back, sent once.
//
// The org rides the call (cloud.For), so social scopes every read and write to the
// validated tenant. No credential is held or fetched here: the org's account tokens
// and relay key stay in KMS behind social.

// distributeTimeout bounds a single call into social so a slow edge never wedges a
// publish/transition.
const distributeTimeout = 20 * time.Second

// errUpstream is the honest "the social edge is temporarily unavailable" signal. It
// maps to 503 (the dependency, not this service, is down) and, on a transition,
// records distribution "failed" (retryable) — never a 5xx from a bug, never a wedge.
var errUpstream = errors.New("content: distribution edge unavailable")

// socialPlane is the two social operations content uses. The default asks the
// social app over the plane; a test hands in its own.
type socialPlane interface {
	Channels(ctx context.Context, org string) ([]client.PlaneChannel, error)
	Create(ctx context.Context, org string, in *client.PlanePostCreateIn) (*client.PlanePostCreateOut, error)
}

// askSocial reaches the social app over the plane, acting for org.
type askSocial struct{}

func (askSocial) Channels(ctx context.Context, org string) ([]client.PlaneChannel, error) {
	ctx, cancel := context.WithTimeout(ctx, distributeTimeout)
	defer cancel()
	out, err := cloud.Ask[client.PlaneChannelFilter, client.PlaneChannels](
		cloud.For(ctx, org), "social", client.SocialChannelsList, &client.PlaneChannelFilter{})
	if err != nil {
		return nil, socialErr(err)
	}
	if out == nil {
		return nil, nil
	}
	return out.Data, nil
}

func (askSocial) Create(ctx context.Context, org string, in *client.PlanePostCreateIn) (*client.PlanePostCreateOut, error) {
	ctx, cancel := context.WithTimeout(ctx, distributeTimeout)
	defer cancel()
	out, err := cloud.Ask[client.PlanePostCreateIn, client.PlanePostCreateOut](
		cloud.For(ctx, org), "social", client.SocialPostCreate, in)
	if err != nil {
		return nil, socialErr(err)
	}
	if out == nil {
		return nil, fmt.Errorf("%w: social answered no post", errUpstream)
	}
	return out, nil
}

// socialErr folds a plane failure into content's two honest signals: social is not
// part of this deployment, or answered that it is not set up (errNotConfigured → 503
// "not_configured"); anything else is the edge being unavailable (errUpstream → 503).
// A 4xx is social refusing this request and is reported as such.
func socialErr(err error) error {
	if errors.Is(err, cloud.ErrNoPeer) {
		return errNotConfigured
	}
	var he *zip.HTTPError
	if errors.As(err, &he) {
		switch {
		case he.Status == http.StatusServiceUnavailable:
			return fmt.Errorf("%w: %v", errNotConfigured, err)
		case he.Status >= 400 && he.Status < 500:
			return err
		}
	}
	return fmt.Errorf("%w: %w", errUpstream, err)
}

// socialDistributor is the real Distributor over social. It opens no store; the CMS
// state is the framework's and the post state is social's.
type socialDistributor struct {
	social socialPlane
}

// newDistributor builds the real Distributor. Wired at Mount as the ONE place the
// edge is selected.
func newDistributor() Distributor {
	return socialDistributor{social: askSocial{}}
}

// socialIntegration is one connected channel as the Distributor resolves targets
// against it: the id a post targets, the provider, and whether it may be targeted.
type socialIntegration struct {
	ID         string
	Name       string
	Identifier string
	Disabled   bool
}

// integrations reads the org's channels from social. A channel switched off, or not
// connected, is listed but never targeted.
func (d socialDistributor) integrations(ctx context.Context, org string) ([]socialIntegration, error) {
	chans, err := d.social.Channels(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]socialIntegration, 0, len(chans))
	for _, c := range chans {
		name := c.Name
		if name == "" {
			name = c.Handle
		}
		out = append(out, socialIntegration{
			ID: c.ID, Name: name, Identifier: c.Provider,
			Disabled: c.Disabled || c.Status != "connected",
		})
	}
	return out, nil
}

// Channels lists a brand's connected social channels. Social not being part of this
// deployment fails closed (errNotConfigured → 503); a brand with no channels yet
// honestly returns an empty list (200), not an error.
func (d socialDistributor) Channels(ctx context.Context, org string) ([]Channel, error) {
	raw, err := d.integrations(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(raw))
	for _, r := range raw {
		out = append(out, Channel{ID: r.ID, Provider: r.Identifier, Name: r.Name, Disabled: r.Disabled})
	}
	return out, nil
}

// Publish fans a content item OUT to its channels through social. It resolves the
// requested channel tokens against the brand's connected channels (by id OR provider;
// an empty request targets every connected, enabled channel), then asks social for ONE
// keyed post per channel, so a per-channel failure is reported honestly rather than
// failing the whole fan-out. A brand with no connected channel fails closed as
// "not_configured".
func (d socialDistributor) Publish(ctx context.Context, org string, req DistributeRequest) (DistributeResult, error) {
	connected, err := d.integrations(ctx, org)
	if err != nil {
		return DistributeResult{}, err
	}
	if len(connected) == 0 {
		return DistributeResult{}, errNotConfigured // social is up but the brand has no channels
	}

	targets, unknown := resolveTargets(connected, req.Channels)
	targets = skipDistributed(targets, req.Distributed) // a channel on record is never asked again
	when, scheduled, werr := scheduleTime(req.ScheduleAt)

	results := make([]ChannelResult, 0, len(targets)+len(unknown))
	external := make(map[string]string, len(targets))
	for _, t := range targets {
		if werr != nil {
			results = append(results, ChannelResult{Channel: t.ID, Provider: t.Identifier, Status: "failed", Error: werr.Error()})
			continue
		}
		post, perr := d.send(ctx, org, t, req, when, scheduled)
		if errors.Is(perr, context.DeadlineExceeded) {
			// Content stopped waiting; social did not. A claimed send runs to its
			// answer there, so this is not a failure: nothing goes on record and the
			// next publish reads the settled post back under the same key.
			results = append(results, ChannelResult{Channel: t.ID, Provider: t.Identifier, Status: "publishing",
				Error: "social is still sending this post; publish again to read its outcome"})
			continue
		}
		if perr != nil {
			results = append(results, ChannelResult{Channel: t.ID, Provider: t.Identifier, Status: "failed", Error: shortErr(perr)})
			continue
		}
		r := channelResult(t, post)
		if r.ExternalID != "" {
			external[t.ID] = r.ExternalID
		}
		results = append(results, r)
	}
	// A requested channel that matches no connected channel is an honest per-channel
	// failure — the caller named something the brand has not connected.
	for _, u := range unknown {
		results = append(results, ChannelResult{Channel: u, Status: "failed", Error: "channel not connected"})
	}

	return DistributeResult{Scheduled: scheduled, ExternalIDs: external, Channels: results}, nil
}

// send asks social for the item's one post on channel t. A repeat of the same key
// returns the post social already holds, as it stands. Content never sends a failed
// post again on its own: social cannot always know whether a failed send reached the
// network (a timeout, a relay 5xx after it queued the post), so the retry is social's
// publish, made on purpose by whoever checked.
func (d socialDistributor) send(ctx context.Context, org string, t socialIntegration, req DistributeRequest, when int64, scheduled bool) (client.PlanePost, error) {
	in := &client.PlanePostCreateIn{
		Content:   req.Content,
		AccountID: t.ID,
		Status:    "now",
		Media:     mediaURLs(req.Media),
	}
	if scheduled {
		in.Status, in.ScheduleAt = "scheduled", when
	}
	if req.Key != "" {
		in.IdempotencyKey = req.Key + "|" + t.ID
	}
	out, err := d.social.Create(ctx, org, in)
	if err != nil {
		return client.PlanePost{}, err
	}
	return out.PlanePost, nil
}

// channelResult reads social's post into the channel's outcome. A post social has
// settled for this channel — scheduled, submitted to the relay, or published — is on
// record (ExternalID is social's post id, the one place its state lives). A post still
// being sent is not, so the next publish reads its real state from social. A failed or
// rejected post is not either, and the reason names social's post so it can be
// checked and published (or edited) there.
func channelResult(t socialIntegration, p client.PlanePost) ChannelResult {
	r := ChannelResult{Channel: t.ID, Provider: t.Identifier, Error: p.Error}
	switch p.Status {
	case "published":
		r.Status, r.ExternalID = "distributed", p.ID
	case "submitted", "scheduled":
		r.Status, r.ExternalID = p.Status, p.ID
	case "publishing":
		r.Status = "publishing"
	default:
		r.Status = "failed"
		if p.Status == "rejected" {
			r.Status = "rejected"
		}
		reason := r.Error
		if reason == "" {
			reason = "recorded as " + p.Status
		}
		r.Error = "social post " + p.ID + ": " + reason + " (check it, then publish or edit it in social)"
	}
	return r
}

// scheduleTime reads an ISO-8601 go-live. Empty is now.
func scheduleTime(v string) (int64, bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return 0, true, fmt.Errorf("scheduleAt %q is not an RFC 3339 time", v)
	}
	return t.Unix(), true, nil
}

// mediaURLs is the media a social post carries: the URLs, in order.
func mediaURLs(media []MediaRef) []string {
	out := make([]string, 0, len(media))
	for _, m := range media {
		if u := strings.TrimSpace(m.URL); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// skipDistributed drops any target whose channel id is already recorded on the doc
// (req.Distributed). A channel that failed last time is NOT in the set (only posts
// social holds are recorded), so it stays retryable.
func skipDistributed(targets []socialIntegration, done map[string]bool) []socialIntegration {
	if len(done) == 0 {
		return targets
	}
	out := make([]socialIntegration, 0, len(targets))
	for _, t := range targets {
		if !done[t.ID] {
			out = append(out, t)
		}
	}
	return out
}

// resolveTargets maps the requested channel tokens onto the brand's connected
// channels. Matching is by exact channel id OR by provider identifier (which targets
// EVERY connected account of that provider). An empty request targets ALL connected,
// ENABLED channels. Disabled channels are never targeted. Tokens that match nothing
// come back as `unknown`, so the caller reports them as honest per-channel failures
// rather than silently dropping them.
func resolveTargets(connected []socialIntegration, want []string) (targets []socialIntegration, unknown []string) {
	enabled := make([]socialIntegration, 0, len(connected))
	byID := make(map[string]socialIntegration, len(connected))
	byProvider := make(map[string][]socialIntegration, len(connected))
	for _, c := range connected {
		if c.Disabled {
			continue
		}
		enabled = append(enabled, c)
		byID[c.ID] = c
		byProvider[c.Identifier] = append(byProvider[c.Identifier], c)
	}

	if len(want) == 0 {
		return enabled, nil
	}

	seen := make(map[string]bool, len(want))
	add := func(c socialIntegration) {
		if !seen[c.ID] {
			seen[c.ID] = true
			targets = append(targets, c)
		}
	}
	for _, w := range want {
		matched := false
		if c, ok := byID[w]; ok {
			add(c)
			matched = true
		}
		for _, c := range byProvider[w] {
			add(c)
			matched = true
		}
		if !matched {
			unknown = append(unknown, w)
		}
	}
	return targets, unknown
}

// shortErr renders a per-channel failure reason for a ChannelResult — one trimmed
// line, never a stack.
func shortErr(err error) string {
	s := strings.TrimSpace(err.Error())
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
