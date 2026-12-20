package workflow

// reservation_gate.go — enforces active exclusive fleet machine reservations on
// BOTH gpu-jobs enqueue (POST /v1/workflow/namespaces/gpu-jobs/activities) and
// worker claim (POST /v1/workflow/namespaces/gpu-jobs/activities/claim).
//
// Asks compute over the internal ZAP plane (client/compute.ComputeReservationCheck),
// which runs the single shared checkJobAdmission predicate used by /v1/fleet/jobs.
// Thus pre-queued shared or lower-priority jobs can never start on a reserved
// machine and contaminate an exclusive window.
//
// A reservation holds a device, by the id the registry issued it, and the id is read off
// the queue the work is for: no registry is asked, so a registry that cannot answer
// cannot let work through to a reserved machine. A claim on the shared lane is the
// machine's own when its worker names the device it holds the key of (the proof header).
// An answer the check cannot give, for work that names a device or asks to wait for
// an idle fleet, is a refusal, never a pass.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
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
		isClaim, isEnqueue := reservable(r)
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
			refuse(w, refused(http.StatusBadRequest, "the body could not be read"))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))

		in, ref := buildReservationCheckIn(r, org, raw, isClaim)
		if ref != nil {
			refuse(w, ref)
			return
		}
		if in.Target == "" && !in.WhenIdleOnly {
			next.ServeHTTP(w, r)
			return
		}

		out, err := computepeer.ComputeReservationCheck(cloud.For(r.Context(), org), in)
		if errors.Is(err, cloud.ErrNoPeer) {
			next.ServeHTTP(w, r)
			return
		}
		if err != nil {
			refuse(w, refused(http.StatusServiceUnavailable, "the fleet's reservations cannot be read"))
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

// reservable says whether r is an activity start or a claim on the shared lane's
// namespace, as guarded reads the address.
func reservable(r *http.Request) (isClaim, isEnqueue bool) {
	if r.Method != http.MethodPost {
		return false, false
	}
	p, ok := route(r.URL.Path)
	if !ok || !strings.EqualFold(p.ns, laneNS) || p.kind != "activities" {
		return false, false
	}
	return slices.Equal(p.rest, []string{"claim"}), len(p.rest) == 0
}

func buildReservationCheckIn(r *http.Request, org string, raw []byte, isClaim bool) (*client.FleetReservationCheckIn, *refusal) {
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
		target := reservedDevice(body.TaskQueue)
		if target == "" {
			var ref *refusal
			if target, ref = claimedBy(r.Context(), org, user, body.Identity); ref != nil {
				return nil, ref
			}
		}
		return &client.FleetReservationCheckIn{
			Target:        target,
			ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), hdrResID),
			CallerUser:    user,
			IsSuper:       isSuper,
		}, nil
	}

	var body struct {
		TaskQueue     string `json:"taskQueue"`
		ReservationID string `json:"reservation_id"`
		WhenIdleOnly  bool   `json:"when_idle_only"`
		Input         struct {
			ReservationID string `json:"reservation_id"`
			WhenIdleOnly  bool   `json:"when_idle_only"`
		} `json:"input"`
	}
	_ = json.Unmarshal(raw, &body)
	return &client.FleetReservationCheckIn{
		Target:        reservedDevice(body.TaskQueue),
		ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), strings.TrimSpace(body.Input.ReservationID), hdrResID),
		CallerUser:    user,
		IsSuper:       isSuper,
		WhenIdleOnly:  body.WhenIdleOnly || body.Input.WhenIdleOnly,
	}, nil
}

// reservedDevice is the device a queue's work is for, the id a reservation holds it by:
// the one the queue names, and "" for the shared lane and for a name that is no queue.
//
//   - "gpu:dev_…"       -> dev_…
//   - "queue:dev_….p2"  -> dev_…
//   - "queue:any.p2"    -> ""
//   - "gpu-jobs"        -> ""
func reservedDevice(taskQueue string) string {
	if q, ok := classify(taskQueue); ok && q.shape == shapeHost {
		return q.device
	}
	return ""
}

// claimedBy is the device a worker claiming the shared lane is, so that a machine under an
// exclusive reservation takes no shared work: the one device of its token's owner that goes
// by the name it claims under, and "" when the owner holds none. A name is only how a
// worker is found among its owner's own machines. Two of them may carry one, and a claim
// that could be either is refused, so a reservation is never applied to the wrong machine
// nor skipped for the right one, and a registry that cannot answer refuses too.
func claimedBy(ctx context.Context, org, user, identity string) (string, *refusal) {
	name := strings.ToLower(strings.TrimSpace(identity))
	if name == "" || user == "" {
		return "", nil
	}
	devs, err := hostsOf(ctx, org, user, "", user)
	if err != nil {
		return "", refused(http.StatusServiceUnavailable, "the device registry cannot be reached")
	}
	id := ""
	for _, d := range devs {
		switch {
		case d.Name != name:
		case id != "":
			return "", refused(http.StatusConflict, "two of your machines go by that name: rename one")
		default:
			id = d.ID
		}
	}
	return id, nil
}
