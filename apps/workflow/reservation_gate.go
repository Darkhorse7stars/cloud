package workflow

// reservation_gate.go — enforces active exclusive fleet machine reservations on
// BOTH gpu-jobs enqueue (POST /v1/workflow/namespaces/gpu-jobs/activities) and
// worker claim (POST /v1/workflow/namespaces/gpu-jobs/activities/claim).
//
// Asks compute over the internal ZAP plane (client/compute.ComputeReservationCheck),
// which runs the single shared checkJobAdmission predicate used by /v1/fleet/jobs.
// Thus pre-queued shared or lower-priority jobs can never start on a reserved
// machine and contaminate an exclusive window.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"hanzo.ai/cloud/client"
	computepeer "hanzo.ai/cloud/client/compute"
	"hanzo.ai/cloud/sdk"
	tasksauth "hanzo.ai/tasks/pkg/auth"
)

const (
	gpuJobsActivitiesPath = "/v1/workflow/namespaces/gpu-jobs/activities"
	gpuJobsClaimPath      = "/v1/workflow/namespaces/gpu-jobs/activities/claim"
)

func reservationGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		isClaim := r.URL.Path == gpuJobsClaimPath
		isEnqueue := r.URL.Path == gpuJobsActivitiesPath
		if !isClaim && !isEnqueue {
			next.ServeHTTP(w, r)
			return
		}
		org := tasksauth.OrgID(r.Context())
		if org == "" {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxInput+1))
		_ = r.Body.Close()
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))

		in := buildReservationCheckIn(r, raw, isClaim)
		if in.Target == "" && !in.WhenIdleOnly {
			next.ServeHTTP(w, r)
			return
		}

		out, err := computepeer.ComputeReservationCheck(cloud.For(r.Context(), org), in)
		if err != nil {
			if errors.Is(err, cloud.ErrNoPeer) {
				next.ServeHTTP(w, r)
				return
			}
			// Fail-soft on transient plane transport issues only when no active
			// reservation could be read; never crash worker poll loops.
			next.ServeHTTP(w, r)
			return
		}
		if out == nil || !out.Reserved {
			next.ServeHTTP(w, r)
			return
		}

		if out.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(out.RetryAfterSeconds))
		}
		if len(out.BlockingIDs) > 0 {
			w.Header().Set("X-Fleet-Reservation-Id", strings.Join(out.BlockingIDs, ","))
		}
		if out.EarliestAvailableAt != "" {
			w.Header().Set("X-Fleet-Reserved-Until", out.EarliestAvailableAt)
		}
		if isClaim {
			// 204 No Content is the standard worker poll answer meaning "no
			// claimable job for you right now" — keeps workers cleanly idle
			// until the active exclusive reservation expires or is released.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                     http.StatusConflict,
			"error":                    "target_reserved",
			"blocking_reservation_ids": out.BlockingIDs,
			"conflicting_targets":      out.Targets,
			"earliest_available_at":    out.EarliestAvailableAt,
			"retry_after_seconds":      out.RetryAfterSeconds,
		})
	})
}

func buildReservationCheckIn(r *http.Request, raw []byte, isClaim bool) *client.FleetReservationCheckIn {
	user := tasksauth.UserID(r.Context())
	isSuper := strings.EqualFold(strings.TrimSpace(r.Header.Get("X-User-IsAdmin")), "true")
	hdrResID := strings.TrimSpace(r.Header.Get("X-Fleet-Reservation-Id"))

	if isClaim {
		var body struct {
			TaskQueue     string `json:"taskQueue"`
			Identity      string `json:"identity"`
			ReservationID string `json:"reservation_id"`
		}
		_ = json.Unmarshal(raw, &body)
		target := parseQueueNode(body.TaskQueue)
		if target == "" {
			target = normalizeNodeName(body.Identity)
		}
		return &client.FleetReservationCheckIn{
			Target:        target,
			ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), hdrResID),
			CallerUser:    user,
			IsSuper:       isSuper,
		}
	}

	var body struct {
		TaskQueue     string `json:"taskQueue"`
		ReservationID string `json:"reservation_id"`
		WhenIdleOnly  bool   `json:"when_idle_only"`
		Input         struct {
			Target        string `json:"target"`
			ReservationID string `json:"reservation_id"`
			WhenIdleOnly  bool   `json:"when_idle_only"`
		} `json:"input"`
	}
	_ = json.Unmarshal(raw, &body)
	target := parseQueueNode(body.TaskQueue)
	if target == "" {
		target = normalizeNodeName(body.Input.Target)
	}
	return &client.FleetReservationCheckIn{
		Target:        target,
		ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), strings.TrimSpace(body.Input.ReservationID), hdrResID),
		CallerUser:    user,
		IsSuper:       isSuper,
		WhenIdleOnly:  body.WhenIdleOnly || body.Input.WhenIdleOnly,
	}
}

// parseQueueNode extracts a specific machine name from gpu-jobs task queues:
//   - "gpu:dgx"       -> "dgx"
//   - "queue:dgx.p2"  -> "dgx"
//   - "queue:any.p2"  -> ""
//   - "gpu-jobs"      -> ""
func parseQueueNode(taskQueue string) string {
	q := strings.ToLower(strings.TrimSpace(taskQueue))
	if q == "" || q == laneNS || q == "shared" {
		return ""
	}
	if node, ok := strings.CutPrefix(q, "gpu:"); ok {
		return normalizeNodeName(node)
	}
	if rest, ok := strings.CutPrefix(q, "queue:"); ok {
		node, _, _ := strings.Cut(rest, ".")
		return normalizeNodeName(node)
	}
	return ""
}

func normalizeNodeName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "gpu:")
	if s == "" || s == "any" || s == "shared" || s == laneNS {
		return ""
	}
	return s
}
