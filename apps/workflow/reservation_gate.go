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
	"context"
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

		in := buildReservationCheckIn(r, org, raw, isClaim)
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

func buildReservationCheckIn(r *http.Request, org string, raw []byte, isClaim bool) *client.FleetReservationCheckIn {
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
		target := reservedNode(r.Context(), org, user, body.TaskQueue)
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
	target := reservedNode(r.Context(), org, user, body.TaskQueue)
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

// reservedNode is the fleet machine a queue's work is for, spelled as the fleet's
// reservations spell a machine: its name. A queue names a device by its id, which a
// reservation does not know, so the registry is asked what the device is called. A
// name is only how the reservation finds the machine; who may use it is decided
// from the id, behind this. It is "" for the shared lane, for a queue that names
// no device of the org, and when the registry cannot answer: the decision behind
// refuses what the registry cannot vouch for.
//
//   - "gpu:dev_…"       -> the device's name
//   - "queue:dev_….p2"  -> the device's name
//   - "queue:any.p2"    -> ""
//   - "gpu-jobs"        -> ""
func reservedNode(ctx context.Context, org, user, taskQueue string) string {
	q, ok := classify(taskQueue)
	if !ok || q.shape != shapeHost {
		return ""
	}
	devs, err := hostsOf(ctx, org, user, q.device, "")
	if err != nil || len(devs) != 1 {
		return ""
	}
	return normalizeNodeName(devs[0].Name)
}

func normalizeNodeName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "gpu:")
	if s == "" || s == "any" || s == "shared" || s == laneNS {
		return ""
	}
	return s
}
