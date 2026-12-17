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

package o11y

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/spec"
)

const (
	// alertsReminderEnv configures the bounded reminder interval for unresolved
	// critical incidents. Defaults to 4h so ongoing incidents never spam an inbox.
	alertsReminderEnv       = "CLOUD_ALERTS_REMINDER_INTERVAL"
	defaultReminderInterval = 4 * time.Hour
	maxIncidents            = 500
	maxIncidentHistory      = 20
	crossPeerDedupWindow    = 5 * time.Minute
	inboxSyncTimeout        = 3 * time.Second
)

func init() {
	spec.Describe("/v1/o11y/incidents", http.MethodGet,
		"List aggregated observability incidents and failure history",
		"Returns the active and recently resolved observability incidents aggregated "+
			"by unique failure fingerprint and correlated by dependency. Each incident "+
			"records its occurrence count, severity, responsible service agent, "+
			"bounded transition history, and linked Hanzo Inbox card when routed.")
}

// IncidentEvent records one state transition or notable observation in an
// incident's bounded history ring.
type IncidentEvent struct {
	// At is the UTC timestamp when this incident observation or transition occurred.
	At time.Time `json:"at"`
	// Action names the transition (open, escalated, reminder, duplicate, resolved, or reopened).
	Action string `json:"action"`
	// Severity is the alert severity carried by this observation.
	Severity string `json:"severity"`
	// Receiver is the Alertmanager receiver that delivered the observation.
	Receiver string `json:"receiver,omitempty"`
	// Summary is the human-readable alert summary attached to this observation.
	Summary string `json:"summary,omitempty"`
}

// Incident aggregates recurring alert observations for one unique failure
// fingerprint across peers so an ongoing incident never floods humans while
// preserving occurrence counts, dependency correlation, and audit history.
type Incident struct {
	// Fingerprint is the stable SHA-256 prefix uniquely identifying this failure signature.
	Fingerprint string `json:"fingerprint"`
	// AlertName is the Alertmanager rule name that triggered the incident.
	AlertName string `json:"alertName"`
	// Dependency is the correlated root-cause dependency or subsystem name.
	Dependency string `json:"dependency"`
	// Agent names the responsible service agent assigned to remediate this dependency.
	Agent string `json:"agent"`
	// State is the current lifecycle state of the incident ("firing" or "resolved").
	State string `json:"state"`
	// Severity is the current severity level of the incident.
	Severity string `json:"severity"`
	// MaxSeverity is the highest severity reached during this incident's lifetime.
	MaxSeverity string `json:"maxSeverity"`
	// Summary is the most recent human-readable description of the failure.
	Summary string `json:"summary,omitempty"`
	// Occurrences is the total number of firing observations folded into this incident.
	Occurrences int `json:"occurrences"`
	// FirstSeen is the UTC timestamp when this failure fingerprint was first observed.
	FirstSeen time.Time `json:"firstSeen"`
	// LastSeen is the UTC timestamp of the most recent observation for this incident.
	LastSeen time.Time `json:"lastSeen"`
	// LastNotified is the UTC timestamp when an external notification was last delivered.
	LastNotified time.Time `json:"lastNotified,omitempty"`
	// ResolvedAt is the UTC timestamp when the incident transitioned to verified resolution.
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
	// InboxCardID is the linked Hanzo Inbox to-do card identifier when routed.
	InboxCardID string `json:"inboxCardId,omitempty"`
	// InboxStatus is the latest status reported by Hanzo Inbox for the linked card.
	InboxStatus string `json:"inboxStatus,omitempty"`
	// History is the bounded ring of recent transitions and observations for this incident.
	History        []IncidentEvent `json:"history"`
	notifyPath     string
	openGeneration int
}

// IncidentsOut is the response shape for GET /v1/o11y/incidents.
type IncidentsOut struct {
	// Active is the number of currently firing incidents.
	Active int `json:"active"`
	// Total is the total number of tracked incidents (active and recently resolved).
	Total int `json:"total"`
	// Incidents is the list of aggregated incidents ordered active-first by recency.
	Incidents []Incident `json:"incidents"`
}

type incidentStore struct {
	mu    sync.Mutex
	items map[string]*Incident
	order []string
}

var (
	incidents   = newIncidentStore()
	incidentNow = time.Now
	inboxSyncFn = func(ctx context.Context, in *client.InboxTodoSyncIn) (*client.InboxTodoSyncOut, error) {
		return autopeer.AutoInboxTodoSync(ctx, in)
	}
	crossPeerOnceFn = func(ctx context.Context, key string, ttl time.Duration) (bool, error) {
		c := coord.Default()
		if c == nil || !c.Shared() {
			return true, nil
		}
		return c.Once(ctx, "o11y-incident-notify", key, ttl)
	}
)

func newIncidentStore() *incidentStore {
	return &incidentStore{items: make(map[string]*Incident)}
}

func resetIncidents() {
	incidents.mu.Lock()
	incidents.items = make(map[string]*Incident)
	incidents.order = nil
	incidents.mu.Unlock()
}

func reminderInterval() time.Duration {
	if raw := strings.TrimSpace(env.Or(alertsReminderEnv, "")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return defaultReminderInterval
}

func severityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical", "page", "fatal", "emergency":
		return 3
	case "warning", "warn", "high":
		return 2
	case "info", "low":
		return 1
	default:
		return 0
	}
}

// incidentDependency derives the canonical dependency/root-cause correlation
// key from Alertmanager labels so related alerts (e.g. BackupFailed and
// CronScheduleFailing on cron-sql-backup) correlate under one dependency.
func incidentDependency(a alert) string {
	for _, k := range []string{"entry", "service", "product", "dependency", "network", "instance"} {
		if v := strings.TrimSpace(a.Labels[k]); v != "" {
			return strings.ToLower(v)
		}
	}
	if name := strings.TrimSpace(a.Labels["alertname"]); name != "" {
		return strings.ToLower(name)
	}
	return "platform"
}

// incidentAgent maps a correlated dependency to the responsible service agent
// for Hanzo Inbox remediation routing.
func incidentAgent(dep string) string {
	d := strings.ToLower(dep)
	switch {
	case strings.Contains(d, "sql") || strings.Contains(d, "pg"):
		return "o11y/sql"
	case strings.Contains(d, "s3") || strings.Contains(d, "storage") || strings.Contains(d, "disk") || strings.Contains(d, "kv") || strings.Contains(d, "datastore"):
		return "o11y/storage"
	case strings.Contains(d, "event") || strings.Contains(d, "ingest") || strings.Contains(d, "replay"):
		return "o11y/event"
	case strings.Contains(d, "cron") || strings.Contains(d, "backup") || strings.Contains(d, "reconcile"):
		return "o11y/cron"
	case strings.Contains(d, "iam") || strings.Contains(d, "kms") || strings.Contains(d, "auth"):
		return "o11y/security"
	case strings.Contains(d, "billing") || strings.Contains(d, "commerce"):
		return "o11y/commerce"
	default:
		return "o11y/platform"
	}
}

// incidentFingerprint produces a stable fingerprint for one unique failure.
// Ephemeral per-peer labels (service.instance.id, pod, host, replica) are
// excluded so replicas evaluating the same rule collapse to one incident.
func incidentFingerprint(path string, a alert) string {
	alertName := strings.TrimSpace(a.Labels["alertname"])
	dep := incidentDependency(a)
	var b strings.Builder
	b.WriteString(path)
	b.WriteByte('|')
	b.WriteString(strings.ToLower(alertName))
	b.WriteByte('|')
	b.WriteString(dep)
	for _, k := range []string{"entry", "service", "product", "network", "instance"} {
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.ToLower(strings.TrimSpace(a.Labels[k])))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

func appendHistory(inc *Incident, ev IncidentEvent) {
	inc.History = append(inc.History, ev)
	if n := len(inc.History) - maxIncidentHistory; n > 0 {
		inc.History = append(inc.History[:0], inc.History[n:]...)
	}
}

func cloneIncident(inc *Incident) Incident {
	cp := *inc
	if inc.ResolvedAt != nil {
		t := *inc.ResolvedAt
		cp.ResolvedAt = &t
	}
	cp.History = append([]IncidentEvent(nil), inc.History...)
	return cp
}

// evaluate folds one incoming alert into the incident store and reports
// whether an external notification should fire along with the transition name
// ("open", "escalated", "reminder", "resolved", "duplicate", "already_resolved",
// or "raw" for unparsed payloads without an alertname).
func (s *incidentStore) evaluate(path string, p *webhook, a alert) (Incident, bool, string) {
	alertName := strings.TrimSpace(a.Labels["alertname"])
	if alertName == "" {
		return Incident{}, true, "raw"
	}
	now := incidentNow().UTC()
	status := strings.ToLower(strings.TrimSpace(or(a.Status, p.Status)))
	if status == "" {
		status = "firing"
	}
	sev := strings.ToLower(strings.TrimSpace(or(a.Labels["severity"], "warning")))
	summary := strings.TrimSpace(or(a.Annotations["summary"], a.Annotations["description"]))
	dep := incidentDependency(a)
	fp := incidentFingerprint(path, a)

	s.mu.Lock()
	defer s.mu.Unlock()

	inc, exists := s.items[fp]
	if status == "resolved" {
		if !exists {
			inc = &Incident{
				Fingerprint: fp,
				AlertName:   alertName,
				Dependency:  dep,
				Agent:       incidentAgent(dep),
				State:       "resolved",
				Severity:    sev,
				MaxSeverity: sev,
				Summary:     summary,
				Occurrences: 1,
				FirstSeen:   now,
				LastSeen:    now,
				ResolvedAt:  &now,
				notifyPath:  path,
			}
			appendHistory(inc, IncidentEvent{At: now, Action: "resolved", Severity: sev, Receiver: p.Receiver, Summary: summary})
			s.insertLocked(fp, inc)
			inc.LastNotified = now
			return cloneIncident(inc), true, "resolved"
		}
		inc.LastSeen = now
		if summary != "" {
			inc.Summary = summary
		}
		if inc.State == "resolved" {
			return cloneIncident(inc), false, "already_resolved"
		}
		inc.State = "resolved"
		inc.ResolvedAt = &now
		inc.LastNotified = now
		appendHistory(inc, IncidentEvent{At: now, Action: "resolved", Severity: sev, Receiver: p.Receiver, Summary: summary})
		return cloneIncident(inc), true, "resolved"
	}

	// Firing path.
	if !exists {
		inc = &Incident{
			Fingerprint:    fp,
			AlertName:      alertName,
			Dependency:     dep,
			Agent:          incidentAgent(dep),
			State:          "firing",
			Severity:       sev,
			MaxSeverity:    sev,
			Summary:        summary,
			Occurrences:    1,
			FirstSeen:      now,
			LastSeen:       now,
			LastNotified:   now,
			notifyPath:     path,
			openGeneration: 1,
		}
		appendHistory(inc, IncidentEvent{At: now, Action: "open", Severity: sev, Receiver: p.Receiver, Summary: summary})
		s.insertLocked(fp, inc)
		return cloneIncident(inc), true, "open"
	}

	inc.LastSeen = now
	inc.Occurrences++
	if summary != "" {
		inc.Summary = summary
	}

	if inc.State == "resolved" {
		inc.State = "firing"
		inc.ResolvedAt = nil
		inc.Severity = sev
		if severityRank(sev) > severityRank(inc.MaxSeverity) {
			inc.MaxSeverity = sev
		}
		inc.LastNotified = now
		inc.openGeneration++
		appendHistory(inc, IncidentEvent{At: now, Action: "reopened", Severity: sev, Receiver: p.Receiver, Summary: summary})
		return cloneIncident(inc), true, "open"
	}

	if severityRank(sev) > severityRank(inc.Severity) {
		inc.Severity = sev
		if severityRank(sev) > severityRank(inc.MaxSeverity) {
			inc.MaxSeverity = sev
		}
		inc.LastNotified = now
		appendHistory(inc, IncidentEvent{At: now, Action: "escalated", Severity: sev, Receiver: p.Receiver, Summary: summary})
		return cloneIncident(inc), true, "escalated"
	}

	if severityRank(inc.Severity) >= severityRank("critical") && now.Sub(inc.LastNotified) >= reminderInterval() {
		inc.LastNotified = now
		appendHistory(inc, IncidentEvent{At: now, Action: "reminder", Severity: inc.Severity, Receiver: p.Receiver, Summary: summary})
		return cloneIncident(inc), true, "reminder"
	}

	appendHistory(inc, IncidentEvent{At: now, Action: "duplicate", Severity: sev, Receiver: p.Receiver, Summary: summary})
	return cloneIncident(inc), false, "duplicate"
}

func (s *incidentStore) insertLocked(fp string, inc *Incident) {
	s.items[fp] = inc
	s.order = append(s.order, fp)
	for len(s.order) > maxIncidents {
		evict := s.order[0]
		s.order = s.order[1:]
		delete(s.items, evict)
	}
}

func (s *incidentStore) recordInbox(fp, cardID, status string) {
	if fp == "" || (cardID == "" && status == "") {
		return
	}
	s.mu.Lock()
	if inc, ok := s.items[fp]; ok {
		if cardID != "" {
			inc.InboxCardID = cardID
		}
		if status != "" {
			inc.InboxStatus = status
		}
	}
	s.mu.Unlock()
}

func (s *incidentStore) list() IncidentsOut {
	s.mu.Lock()
	out := make([]Incident, 0, len(s.items))
	active := 0
	for _, inc := range s.items {
		if inc.State == "firing" {
			active++
		}
		out = append(out, cloneIncident(inc))
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].State != out[j].State {
			return out[i].State == "firing"
		}
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	return IncidentsOut{Active: active, Total: len(out), Incidents: out}
}

// claimCrossPeerNotify prevents multiple Cloud replicas evaluating the same
// alert rule from emitting duplicate external pages for the same transition.
//
// Both "open" and "reminder" share one cluster-wide firing budget sized to
// reminderInterval() (default 4h) and omit the process-local openGeneration,
// so HA replicas restarting or rolling across a 5-minute clock boundary never
// storm external channels for an already-firing alert. "resolved" and
// "escalated" stay on crossPeerDedupWindow so recoveries and escalations are
// never suppressed by a prior "open".
func claimCrossPeerNotify(ctx context.Context, path string, inc Incident, transition string) bool {
	if inc.Fingerprint == "" || transition == "raw" {
		return true
	}
	var (
		win time.Duration
		key string
	)
	switch transition {
	case "open", "reminder":
		win = reminderInterval()
		bucket := incidentNow().UTC().Truncate(win).Unix()
		key = fmt.Sprintf("%s:%s:firing:%d", path, inc.Fingerprint, bucket)
	default:
		win = crossPeerDedupWindow
		bucket := incidentNow().UTC().Truncate(win).Unix()
		key = fmt.Sprintf("%s:%s:%s:%d:%d", path, inc.Fingerprint, transition, inc.openGeneration, bucket)
	}
	won, err := crossPeerOnceFn(ctx, key, win)
	if err != nil {
		// Fail-open on KV outage so genuine alerts are never silently dropped.
		return true
	}
	return won
}

// syncIncidentInbox routes actionable incidents into Hanzo Inbox (creating or
// updating one deduplicated to-do card assigned to the responsible service
// agent) and auto-resolves it on verified recovery. Fail-open: Inbox outages
// must never block external alert delivery.
func syncIncidentInbox(ctx context.Context, inc Incident, transition string) {
	if inc.Fingerprint == "" || transition == "raw" || transition == "duplicate" || transition == "already_resolved" {
		return
	}
	if severityRank(inc.Severity) < severityRank("warning") && transition != "resolved" {
		return
	}
	org := env.Or(alertsOrgEnv, "")
	if org == "" {
		org = defaultAlertsOrg
	}
	sctx, cancel := context.WithTimeout(ctx, inboxSyncTimeout)
	defer cancel()
	resolved := transition == "resolved"
	in := &client.InboxTodoSyncIn{
		DedupeKey: "o11y-incident:" + inc.Fingerprint,
		Scope:     "o11y.remediate." + inc.Dependency,
		Title:     fmt.Sprintf("[%s] %s (%s)", strings.ToUpper(inc.Severity), inc.AlertName, inc.Dependency),
		Summary:   or(inc.Summary, fmt.Sprintf("Alert %s on %s (%d occurrence(s))", inc.AlertName, inc.Dependency, inc.Occurrences)),
		Why:       fmt.Sprintf("Correlated dependency %q requires verified remediation before closing incident %s.", inc.Dependency, inc.Fingerprint),
		Agent:     inc.Agent,
		Resolved:  resolved,
	}
	out, err := inboxSyncFn(cloud.For(sctx, org), in)
	if err != nil || out == nil {
		return
	}
	incidents.recordInbox(inc.Fingerprint, out.CardID, out.Status)
}

// handleIncidents returns active and recently resolved aggregated observability
// incidents grouped by unique failure fingerprint and correlated by dependency.
//
// Example: {}
func handleIncidents(ctx context.Context, _ *cloud.Unit) (*IncidentsOut, error) {
	if err := platformOnly(ctx); err != nil {
		return nil, err
	}
	res := incidents.list()
	return &res, nil
}
