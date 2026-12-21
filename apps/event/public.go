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

// public.go — the ANONYMOUS lane. EVERY credential-less write in this package lands
// here, whichever endpoint it arrived at.
//
// A logged-out visitor on a marketing surface, and a visitor on a customer's published
// site, carry no bearer and no key, so eventTenant resolves nothing. This file is the
// lane such a request falls through to, so a pageview or a browser error from a
// logged-out page lands in the warehouse instead of being refused.
//
// Anonymous input is attested by nobody. It is therefore admitted under a policy the
// vouched-for lane never applies, and the two lanes are SEPARATE FUNCTIONS rather
// than one function with a mode flag: handle's credentialed branch is untouched by
// anything in this file, and every restriction below is unreachable from it.
//
// The policy is in two providers and no more: the request-scoped gates (publicIngest)
// and the pure decision (admitPublic).
//
//   - CAPABILITY is decided by TRUST LEVEL, not by endpoint. There is exactly one caller
//     shape for this lane and no way to reach the write core at full capability
//     without a credential: the functions that used to take an org and write
//     unprojected (ingestBody / eventWithOrg / captureWithOrg / insightsWithOrg) are
//     gone, so an endpoint that resolved a tenant from a request Host has nowhere else to
//     go. That is the isolation proof — not a check that can be bypassed, but an
//     argument list that cannot express the alternative.
//   - TENANT is the ENDPOINT's, and admitPublic cannot influence it: the projection
//     takes no *zip.Ctx and no org at all, so no header, query, or body field reaches
//     attribution. The org is the reduced principal's own, resolved from the
//     credential it presented — a caller that proves no org reaches no lane at all.
//   - WHAT MAY BE STORED is ONE rule: THE SERVER NAMES THE ROW. An anonymous event is
//     admitted only when its stored name comes from THIS FILE and not from the caller's
//     bytes (publicName). That is what keeps the anonymous name space closed — an
//     unattested caller can introduce neither a new name into the read lenses nor
//     unbounded cardinality into the warehouse's keys. Two families satisfy the rule:
//
//     KIND — pageview and error (publicKinds), whose name the ROUTE derives
//     (resolveName ⇒ page_viewed / error). The caller's own `event` string is dropped
//     on the way through, so the body cannot reach the name at all.
//
//     NAME — the closed autocapture vocabulary carried by the `event` kind
//     (publicNames: $click, $input, $change, $submit, $view, $scroll, $rageclick). An interaction's whole
//     identity IS its name — strip it and there is no event — so the kind allowlist
//     alone could not admit one. The name is instead RESOLVED through a server-owned
//     table, and the TABLE'S VALUE is what gets stored.
//
//     `identify` and `group` (which name a person and a group) and every OTHER custom
//     event — the whole commerce/billing/metering surface — are dropped, counted in the
//     honest receipt, never stored.
//
//     THE KIND HALF WAS UNTRUE UNTIL RECENTLY, and it is worth saying why rather than
//     just asserting the rule again. resolveName is shared with the credentialed lane,
//     and its error branch fell back to naming a row after the caller's exception class.
//     So an anonymous `{"type":"error","error":{"type":"…"}}` put 60 KiB of chosen bytes
//     into `name`, fifty distinct per request, and on a published-site host into a REAL
//     org — while this comment claimed it could not. The fix is in resolveName, because
//     the class was never `name`'s fact to hold; a special case here would have left the
//     lane with a rule and an exception instead of a rule.
//   - FIELDS are a PROJECTION, not a filter: admitPublic builds a fresh CaptureEvent
//     from the fields it names, so a field it does not name — personId, groupId,
//     revenue, productId, quantity, currency, refCode, channel, signupWeek — cannot
//     reach the row. The property bag is projected the SAME way and by the same
//     argument (publicProps): the @hanzo/observe annotation and NOTHING else. So an
//     anonymous row's attributes still hold exactly what the SERVER put there — the
//     folded $exception and the write core's $source.
//     A FIELD IS ALSO PROJECTED BY FAMILY, not only by name: an exception is carried on
//     the error kind and nowhere else (publicException). It has to be, because the
//     projection runs BEFORE the fold — foldException stamps `attributes['$exception']`
//     on whatever ingestDecoded hands it — so carrying Error onto a `$click` put the
//     caller's message and stack, measured at 32 KiB, into an interaction row's
//     attributes dictionary. The invariant two bullets up says an anonymous row's
//     attributes hold only what the SERVER put there; this is the other half of making
//     that true.
//   - BYTES and COUNT are bounded first, and REFUSED rather than truncated. Bounding the
//     REQUEST is not bounding a stored VALUE, so the two fields an anonymous caller can
//     spend a whole request on — the annotation and the exception's class — carry their
//     own bounds (publicProps, publicException). Both are read off what the real client
//     emits, and both DROP the offending field rather than clip it.
//   - IDENTITY is NAMESPACED, because nobody signed for it (publicSubject). The ids an
//     anonymous caller supplies are its own browser's, and they are stored under a
//     reserved prefix that no identified subject can carry — so an unattested row can
//     never join, in any lens, to a person the org actually knows.
//   - RATE is capped per client IP and, independently, per socket peer.
//   - DNT / Sec-GPC on the wire is stamped (`refused`) and forwards nothing; the rows
//     are first party and are kept like every other lane's (consent.go).
//
// Everything admitted here flows through the SAME ONE write core (ingestEvents)
// onto the SAME event plane. One write path; this file only decides what a caller
// nobody vouched for may put on it.

package event

import (
	"math"
	"net/http"
	"strings"

	"zap-proto.io/zip"
)

// There is no reserved anonymous tenant. Rows used to land under a `$public`
// constant whenever a beacon carried no credential; no org could read that
// partition, so every such caller lost everything it sent behind a 200. The lane
// is gone (handle, event.go) and so is the constant — an event now lands in the
// org a credential named, or is refused.
//
// This lane survives for the REDUCED principal: a team guest holds a credential
// that proves its org but not its capability, so its writes go through the same
// projection into that org. `org` below is therefore always a real tenant.
//
// apps/reference keeps its own `$public` literal, and correctly: it EXCLUDES that
// org from cross-org aggregates, and the historical rows it excludes still exist.

// maxPublicBytes / maxPublicBatch bound ONE anonymous request. @hanzo/event's default
// batchSize is 20 and it also drains the queue on page-unload, so 50 leaves real
// headroom; 64 KiB is the browser's own sendBeacon ceiling, which makes it the honest
// cap for the transport that reaches here. Over either bound is REFUSED, never
// truncated — a silent truncation would make the receipt a lie.
const (
	maxPublicBytes = 64 << 10
	maxPublicBatch = 50
)

// publicKinds is the ALLOWLIST of canonical kinds (canonicalType's closed set) whose
// name the ROUTE derives, so an anonymous caller may store one whatever its body says:
// admitPublic drops the caller's `event` string and resolveName supplies page_viewed /
// error. `identify` and `group` bind an event to a named person and a named group, and
// are refused here for that reason.
//
// Delegating the name to resolveName is only sound because resolveName has no
// caller-bytes path left. It HAD one: its error branch fell back to e.Error.Type, so this
// table admitted a kind whose name an anonymous caller then chose — 60 KiB of it, fifty
// distinct per request, in a real org on a published-site host. That is fixed where it
// was wrong (fact.go) rather than worked around here, so this stays a plain allowlist and
// the lane keeps ONE name rule instead of a rule and an exception.
var publicKinds = map[string]bool{"pageview": true, "error": true}

// publicNames is the other half of the same rule, for the ONE kind whose name is
// load-bearing. An autocaptured interaction arrives as the `event` kind, and its entire
// identity is its name — drop the name and there is no event at all, because
// resolveName returns "" for an unnamed track and the write core discards it. So the
// kind allowlist could never carry one: `event` as a KIND is the whole custom
// commerce/billing/metering surface, and that stays refused.
//
// The set is CLOSED, and it is the client's own reserved vocabulary rather than a
// server invention: @hanzo/observe derives an interaction's name from its kind
// (observer.ts NAME) and emits exactly these seven through capture() — since 0.1.13
// also $scroll (a page's depth milestones) and $rageclick (three presses on one spot
// inside a second), which are what a scroll map and a frustration map are drawn from.
// Its eighth, nav, calls pageview() and arrives as the pageview KIND — which is why
// $pageview is not a name here. It would be a second way to say the first thing.
//
// THE MAP'S VALUE IS WHAT GETS STORED, and that is the security property. The lookup
// folds case and space (the same fold canonicalType already applies to the sibling
// field), so what lands in `name` is a constant declared HERE and never the caller's
// bytes: an anonymous caller can introduce neither a new name nor a second SPELLING of
// an admitted one — $Click and $click are one name, not two. Adding an entry here, or a
// kind above, is the ONLY way to widen the anonymous surface.
var publicNames = map[string]string{
	"$click":     "$click",
	"$input":     "$input",
	"$change":    "$change",
	"$submit":    "$submit",
	"$view":      "$view",
	"$scroll":    "$scroll",
	"$rageclick": "$rageclick",
}

// Rate limiting for public event ingest is owned exclusively at the gateway edge
// (hanzoai/gateway -> cloud); apps/event does not maintain per-app rate windows.

// publicName is the anonymous admission decision AND the name it yields, in one
// function because it is one rule: AN EVENT IS ADMITTED ONLY WHEN THE SERVER CAN NAME
// IT WITHOUT READING THE CALLER'S NAME.
//
// ok=false ⇒ dropped. ok=true with an EMPTY name ⇒ the route names itself downstream
// (resolveName's server-chosen default), which is how pageview and error are named on
// this lane — admitPublic rebuilds without the caller's `event`, so the empty string is
// not a gap in the decision but the whole of it. A non-empty name is a publicNames value,
// and nothing else can be.
//
// The empty case is only as strong as resolveName's defaults, and that is where this rule
// was once broken rather than here: resolveName named an error after its exception class,
// so "the route names it" was false for exactly one admitted kind. Both halves have to
// hold for the sentence above to be true, which is why the fix went there.
func publicName(e CaptureEvent) (string, bool) {
	kind := canonicalType(e.Type)
	if publicKinds[kind] {
		return "", true
	}
	if kind != "event" {
		return "", false
	}
	name, ok := publicNames[strings.ToLower(strings.TrimSpace(e.Event))]
	return name, ok
}

// publicProps is the property bag's PROJECTION — the field projection's own argument,
// applied one level down. It keeps FOUR declared families — the @hanzo/observe
// annotation (annotationKeys, fact.go), the pointer position (positionKeys), where the
// interaction happened (placeKeys) and, on a $scroll alone, its depth (scrollDepth) —
// and drops every other key, so the property names an anonymous row may carry are a
// set this SERVER declares. name is the row's stored name (publicName's), which is what
// lets a family belong to one interaction and no other.
//
// The annotation is what makes an anonymous interaction worth storing: a $click with a
// url and no element identity is a count, not a heatmap. It widens nothing, which is why
// it may cross: the annotation keys are LIFTED OUT of the bag into the `el` tuple
// (annotationOf), and attributesOf skips exactly the same keys — so admitting them adds
// no key to attributes, whose Map(LowCardinality(String), String) dictionary is the thing
// an unbounded anonymous property bag would actually attack.
//
// THE POSITION IS THE SECOND FAMILY, and it is the one that finishes the sentence above:
// element identity says WHICH thing was clicked and never where on the page it sat, so a
// heat map cannot be drawn from the annotation alone. The bulk of what a heat map is made
// of is logged-out traffic, so a position admitted only on the signed-in lane is a
// position for the minority of clicks.
//
// It does NOT get the annotation's free ride — nothing lifts these into a column, so each
// one really does add a key to the dictionary. What bounds it is that the set is CLOSED
// and spelled by this server: nine keys, never a caller's own vocabulary, so the
// dictionary grows by nine and stops. The values are numbers and a boolean, so they carry
// no text to widen. The place family (placeKeys) and a $scroll's depth cost the same way
// and are bounded the same way — three string keys whose values boundedPlace bounds, and
// one key whose value is one of four numbers. The invariant that mattered survives with
// its reason intact: an anonymous row's attributes hold the folded $exception, the write
// core's $source, and a fixed set of keys this file names — never a key a caller chose.
//
// A value is projected only when it is WITHIN BOUNDS (maxAnnotation / maxAnnotationPath);
// an out-of-bounds value is simply not carried. That is this same projection with a
// complete predicate rather than a second mechanism bolted beside it — the function
// already answers "may this key be stored", and a key whose value cannot be stored
// safely is a key that may not be stored.
//
// The bound is necessary because maxPublicBytes does NOT subsume it. That cap bounds a
// REQUEST; it does not bound one stored VALUE, and inside 64 KiB a caller can spend
// nearly all of it on a single $el or a 6000-element $path. Those land in the `el`
// tuple, and cloud cannot narrow that column: this package is forbidden from declaring
// schema at all (capture_test.go enforces it — cloud writes and reads the plane, o11y
// owns its shape). When the writer cannot narrow the column, the writer must narrow the
// value.
func publicProps(name string, p map[string]any) map[string]any {
	if len(p) == 0 {
		return nil
	}
	// Ranging over annotationKeys rather than over p is what binds this to the reader:
	// a key fact.go starts lifting into the tuple is carried here by construction,
	// instead of by remembering to spell the set a second time.
	out := make(map[string]any, len(annotationKeys)+len(positionKeys)+len(placeKeys)+2)
	// The consent the page sent the event under, spelled as the cookie spells it:
	// the visitor's grant is what decides whether the event is kept at all.
	if c, ok := p["consent"].(string); ok {
		g, _ := ParseGrants(c)
		out["consent"] = g.String()
	}
	for _, k := range annotationKeys {
		v, ok := p[k]
		if !ok {
			continue
		}
		if v, ok := boundedAnnotation(v); ok {
			out[k] = v
		}
	}
	for _, k := range positionKeys {
		v, ok := p[k]
		if !ok {
			continue
		}
		if v, ok := boundedPosition(v); ok {
			out[k] = v
		}
	}
	for _, k := range placeKeys {
		v, ok := p[k]
		if !ok {
			continue
		}
		if v, ok := boundedPlace(k, v); ok {
			out[k] = v
		}
	}
	if name == "$scroll" {
		if v, ok := scrollDepth(p[depthKey]); ok {
			out[depthKey] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// maxAnnotation / maxAnnotationPath bound ONE stored annotation value on the anonymous
// lane. They are READ OFF THE CLIENT rather than invented, so no real annotation can hit
// them: @hanzo/observe walks at most maxDepth=12 ancestors (annotate.ts) and clips every
// accessible name to MAX_NAME=80, which puts a genuine $el label — twelve `role[name]`
// steps joined by '/' — around 1.4 KiB at its very worst. 2 KiB clears that with room to
// spare while cutting the demonstrated 60 KiB value by thirty times, and 32 path elements
// is 2.6x the client's own depth.
//
// A caller mounting this attack is not running the client at all, which is exactly why
// the server keeps its own copy of the bound.
const (
	maxAnnotation     = 2 << 10
	maxAnnotationPath = 32
)

// boundedAnnotation reports whether one annotation value is within bounds, and yields the
// value to store. It is a FILTER, never a truncator: a clipped label would be a different
// element identity than the one the visitor touched, and a heatmap drawn on silently
// altered identities is worse than one with a gap. Over the bound, the key is dropped and
// the event still lands — the annotation is enrichment, so losing it costs context, never
// the interaction.
//
// The shapes are the two the annotation actually has: $path is a list of steps, every
// other key is a string. Anything else (an object, a number, a nested array) is not an
// annotation and is refused, so the `el` tuple's six fixed fields are the only thing this
// can ever produce.
func boundedAnnotation(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		return t, len(t) <= maxAnnotation
	case []any:
		if len(t) > maxAnnotationPath {
			return nil, false
		}
		for _, el := range t {
			s, ok := el.(string)
			if !ok || len(s) > maxAnnotation {
				return nil, false
			}
		}
		return t, true
	default:
		return nil, false
	}
}

// positionKeys are WHERE a click happened — the pointer position @hanzo/observe measures
// off the MouseEvent, and the family a heat map is actually drawn from. The set is
// CLOSED, spelled here, and read off the client's own wire (observer.ts).
//
// Written down beside annotationKeys rather than derived from it, because the two are
// admitted for different reasons and cost different things: the annotation is free
// (lifted into the `el` tuple), the position is nine dictionary keys. A family that costs
// something should have to be named.
//
// @hanzo/observe 0.1.13 added four, for the same picture: $el_x/$el_y place the pointer
// inside the target's own box, so a click can be redrawn on its element after the page
// around it moved, and $page_width/$page_height are the document it was measured on, so
// a heat map can be normalised to the page's height. A $scroll carries the page and
// viewport sizes from this same set.
var positionKeys = []string{
	"$x", "$y", "$target_fixed", "$viewport_width", "$viewport_height",
	"$el_x", "$el_y", "$page_width", "$page_height",
}

// maxCoordinate bounds ONE stored coordinate. A page a million pixels down is not a page,
// and a viewport that size is not a viewport — this is far past any real document while
// keeping the stored decimal short.
//
// It is the SERVER's bound, and deliberately not the warehouse's: the projection into
// `heatmaps` clamps again on its way into an Int16 grid. Two layers, each stating the
// limit it actually owns, because neither can assume the other ran.
const maxCoordinate = 1 << 20

// boundedPosition reports whether one position value is within bounds, and yields the
// value to store. Like boundedAnnotation it is a FILTER, never a truncator: a clamped
// coordinate is a click somewhere the visitor did not click, and a heat map is a picture
// of exactly that. Over the bound the key is dropped and the click still lands as a
// count.
//
// The shapes are the two the position actually has: $target_fixed is a flag, every other
// key is a number. JSON has one number type, so a coordinate arrives as float64 —
// anything else (a string "640", an object, a list) is not a position and is refused,
// which is what keeps a text value out of a dictionary these keys are supposed to cost
// nine entries in.
func boundedPosition(v any) (any, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || t < -maxCoordinate || t > maxCoordinate {
			return nil, false
		}
		return t, true
	default:
		return nil, false
	}
}

// placeKeys are WHERE on the site an interaction happened, which neither the annotation
// nor the position says: the link it follows ($href), the target's own id ($id) and the
// section of the page it sits in ($section). @hanzo/observe (annotate.ts attribution)
// emits them on every interaction since 0.1.13, so a heat map can be cut by section and
// a click on a span inside a link still names the link.
//
// Like the position they are NOT lifted into a column, so each is a dictionary key: three
// keys, closed, spelled here. Their VALUES are strings a caller chooses, which is what
// boundedPlace is for.
var placeKeys = []string{"$href", "$id", "$section"}

// maxPlace bounds ONE place value. It is READ OFF THE CLIENT like maxAnnotation: the
// client drops a reference past 256 UTF-16 units, which is at most 768 bytes of UTF-8,
// so 1 KiB passes everything an honest client sends and nothing much past it.
const maxPlace = 1 << 10

// boundedPlace reports whether one place value may be stored. A FILTER, as every bound
// in this file is: a clipped path names a different page. $href has one more rule,
// because it is the one place a credential could ride — the client sends a path with no
// query and no fragment (a token rides either), so an $href carrying one is not the
// client's and is not stored.
func boundedPlace(k string, v any) (any, bool) {
	s, ok := v.(string)
	if !ok || s == "" || len(s) > maxPlace {
		return nil, false
	}
	if k == "$href" && strings.ContainsAny(s, "?#") {
		return nil, false
	}
	return s, true
}

// depthKey is a $scroll's one property of its own: the milestone the visitor reached,
// as a share of the document's height.
const depthKey = "depth"

// scrollDepth admits a depth only when it is one of the milestones @hanzo/observe
// reports (observer.ts DEPTHS). The set is four values, so the stored attribute is four
// strings and never a caller's number; anything else is refused and the $scroll still
// lands as a count.
func scrollDepth(v any) (any, bool) {
	f, ok := v.(float64)
	if !ok {
		return nil, false
	}
	switch f {
	case 25, 50, 75, 100:
		return f, true
	}
	return nil, false
}

// maxClass bounds an anonymous exception's CLASS. A class is an identifier — TypeError,
// ReferenceError, java.lang.IllegalStateException — so 256 bytes is far past anything a
// runtime emits, and a value beyond it is not a class.
const maxClass = 256

// publicException decides whether an anonymous exception may be carried at all, and
// then bounds the one field of it a caller can spend real cardinality on.
//
// AN EXCEPTION IS THE ERROR FAMILY'S FIELD, so it is carried on the error kind and
// nowhere else. Every other admitted kind returns nil. This is not defensive tidying:
// the projection ran BEFORE the fold, and foldException (publishable.go, called from
// ingestDecoded) stamps `attributes['$exception']` on whatever it is handed — so
// carrying Error onto a `$click` put the caller's whole exception, message and stack
// included, into the attributes dictionary of an autocapture row. Measured at 32 KiB
// from one request. The class bound below does not help there, because the bytes are in
// Message and Stack.
//
// It is closed by ASKING WHICH FAMILY THE ROW IS rather than by bounding two more
// fields, because the fields were never the problem: an interaction is not a fault, and
// a `$click` carrying an exception is not a bounded version of a real thing — it is a
// row with a field that has no meaning on it. Bounding Message and Stack here would have
// kept the meaningless field and merely made it smaller, and would owe an explanation
// for why a click may carry a stack trace at all.
//
// On the error kind, Type is bounded and Message and Stack are deliberately left alone:
// Type is not free text — it lands in the fault's `class` column and is the first thing
// fingerprint() hashes into `issue`, which an issue list groups by — while Message
// and Stack ARE free text, a real stack is legitimately long, they are redacted by
// scrubException, and maxPublicBytes is the right bound for text nobody keys on.
//
// An over-long class is DROPPED, not clipped, and the exception still lands: fingerprint
// already falls back to the message's shape when it has no class, so grouping degrades
// to the designed fallback instead of grouping two unrelated failures under a shared
// prefix.
func publicException(kind string, e *Exception) *Exception {
	if e == nil || kind != "error" {
		return nil
	}
	if len(e.Type) <= maxClass {
		return e
	}
	c := *e
	c.Type = ""
	return &c
}

// anonymousSubject is the namespace an UNATTESTED subject is stored under, and maxSubject
// bounds one. The '$' is a reserved marker, and it holds by this argument: an identified
// subject is an IAM subject or the app's own person id, and
// neither is spelled with a leading '$', so a namespaced id lies outside the identified
// space and cannot collide with a person a real org knows.
//
// 256 bytes is far past any minted id (@hanzo/event's is a uuid, 36) and the value is
// keyed — uniqExact(distinct_id) is how every lens counts visitors — so an over-long one
// is not an id at all.
const (
	anonymousSubject = "$anon:"
	maxSubject       = 256
)

// publicSubject namespaces the ONE identity an anonymous caller supplies. NOBODY SIGNED
// FOR IT, so it may not be stored as a name that identifies a person.
//
// The signed lane's answer is attribute(): the token's own subject REPLACES whatever the
// caller sent, "so a `distinctId` in the body cannot pin events on a colleague". This
// lane has no token to substitute, and a bare drop is not the answer either — distinct_id
// is what uniqExact counts, so an empty one collapses every anonymous visitor into one.
// Namespacing keeps the count (one browser, one id, unchanged bytes after the prefix) and
// takes away the collision: `victim@corp.com` off the wire lands as `$anon:victim@corp.com`
// and joins nothing that org's identified rows hold.
//
// Empty in, empty out — an anonymous row legitimately carries no subject at all (a
// sendBeacon from a browser with no storage), and a bare prefix would be a subject that
// names nothing pretending to be one.
func publicSubject(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxSubject {
		return ""
	}
	return anonymousSubject + id
}

// admitPublic is the anonymous lane's WHOLE capability decision, and it is PURE over
// the decoded batch: it returns the events that may be stored and how many were
// dropped. It decides WHAT, never WHERE — it takes no *zip.Ctx AND no org, so neither
// a request field nor a caller argument can reach attribution through it. Where an
// a projected row lands is the ENDPOINT's decision (publicIngest's org), and the
// endpoint passes only a server-side value: the org the presented credential
// resolved to.
//
// Each admitted event is REBUILT from the allowlisted fields rather than edited, so a
// field this function does not name cannot reach the row. Every caller-controlled
// vocabulary comes back through a server-owned decision on the way in — the name from
// publicName, the property keys from publicProps, the subject from publicSubject — so
// none of them is copied across.
func admitPublic(evs []CaptureEvent) ([]CaptureEvent, int) {
	out := make([]CaptureEvent, 0, len(evs))
	dropped := 0
	for _, e := range evs {
		name, ok := publicName(e)
		if !ok {
			dropped++
			continue
		}
		// ONE canonical kind per row, read once: it is the stored Type AND the
		// question publicException answers, and computing it twice would let the
		// projection and the exception decision drift apart.
		kind := canonicalType(e.Type)
		out = append(out, CaptureEvent{
			MessageID:   e.MessageID,
			Type:        kind,
			Event:       name,
			Timestamp:   e.Timestamp,
			DistinctID:  publicSubject(e.DistinctID),
			AnonymousID: publicSubject(e.AnonymousID),
			SessionID:   e.SessionID,
			Product:     e.Product,
			URL:         e.URL,
			Path:        e.Path,
			Referrer:    e.Referrer,
			UTM:         e.UTM,
			LastUTM:     e.LastUTM,
			Library:     e.Library,
			LibraryVer:  e.LibraryVer,
			Error:       publicException(kind, e.Error),
			Properties:  publicProps(name, e.Properties),
		})
	}
	return out, dropped
}

// attribute stamps the SIGNED identity onto every admitted row, replacing whatever the
// caller sent. It runs AFTER admitPublic so the projection still decides which rows
// exist; this only decides who they belong to.
//
// DistinctID is the join key every person-level lens groups by, and AnonymousID is the
// pre-login alias that stitches to it — both are caller-supplied, so on a lane where a
// real org will read the rows, both have to come from the token instead. AnonymousID is
// CLEARED rather than overwritten: it exists to link an anonymous session to a person
// later, and there is nothing to link when the person is already known.
//
// Not addressed here, and named rather than hidden: Timestamp is still the caller's.
// clampTS only pulls the FUTURE back to now, so a reduced principal can back-date its
// own events within its own org. Clamping the past would break the SPA's legitimate
// batching and its retry queue, which is why it is left alone.
func attribute(evs []CaptureEvent, subject string) []CaptureEvent {
	for i := range evs {
		evs[i].DistinctID = subject
		evs[i].AnonymousID = ""
	}
	return evs
}

// publicIngest answers a CREDENTIAL-LESS POST on any endpoint: the request-scoped gates
// (capture flag, rate, size) then the pure decision (admitPublic) then the ONE
// write core. dec is the endpoint's wire; source stays the endpoint's origin tag.
//
// org is where this lane's PROJECTED rows land, and it is the caller's ONLY influence
// over the outcome. It is always a server-side value — the org the reduced principal's
// credential resolved to — never read from the request:
//
//   - handle reaches here only when the caller presented no credential at all; a
//     presented-but-unresolvable key is refused there rather than downgraded.
//   - the site-host carve reaches here unconditionally, because it runs BEFORE the
//     identity boundary and so has no credential it could trust (see event.go).
//
// subject, when non-empty, is the credential's OWN signed identity and REPLACES the
// caller-supplied one on every admitted row (see handle). It is variadic so the two
// genuinely anonymous callers — the credential-less lane and the site-host carve — stay
// exactly as they were: nobody signed for them, so there is no identity to substitute.
func publicIngest(c *zip.Ctx, dec decode, org, source string, subject ...string) error {
	body := c.Body()
	if len(body) > maxPublicBytes {
		return zip.Errorf(http.StatusRequestEntityTooLarge, "event payload too large")
	}
	evs, err := dec(body)
	if err != nil {
		return zip.ErrBadRequest("malformed event payload")
	}
	if len(evs) > maxPublicBatch {
		return zip.ErrBadRequest("batch too large")
	}
	// Rejoin the ONE pipeline: admission decided the projection, the endpoint decided the
	// tenant, and ingestDecoded (event.go) does the rest exactly as it does for a bearer.
	//
	// The projection's refusals travel WITH their reason (refusal), because this is the
	// only lane that has one: a caller here either presented nothing (401 — a key is the
	// fix) or presented a guest token that resolved (403 — a second key is not). The tail
	// answers with it when NOTHING else landed, which is what the anonymous lane's 200
	// used to hide.
	admitted, dropped := admitPublic(evs)
	signed := len(subject) > 0 && subject[0] != ""
	if signed {
		admitted = attribute(admitted, subject[0])
	}
	refused := refusal{n: dropped}
	if dropped > 0 {
		refused.why = cannotWrite(signed)
	}
	return ingestDecoded(c, org, source, admitted, refused)
}
