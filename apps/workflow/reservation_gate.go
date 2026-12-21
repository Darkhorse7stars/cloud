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
// cannot let work through to a reserved machine. A claim on the shared lane names its
// machine by the id the registry issued it, which the token's owner must own, and an
// owner with a linked machine claims under no other (claimedBy).
// An answer the check cannot give, for work that names a device or asks to wait for
// an idle fleet, is a refusal, never a pass: a deployment with no compute peer included.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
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
	gpuActivitiesPath     = "/v1/workflow/namespaces/gpu/activities"
	gpuClaimPath          = "/v1/workflow/namespaces/gpu/activities/claim"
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
// namespace ("gpu" or legacy "gpu-jobs"), as guarded reads the address.
func reservable(r *http.Request) (isClaim, isEnqueue bool) {
	if r.Method != http.MethodPost {
		return false, false
	}
	p, ok := route(r.URL.Path)
	if !ok || !isLaneNS(p.ns) || p.kind != "activities" {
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
		q, _ := classify(body.TaskQueue)
		target := reservedDevice(body.TaskQueue)
		if target == "" {
			var ref *refusal
			if target, ref = claimedBy(r.Context(), org, user, body.Identity, q.shape == shapeLane); ref != nil {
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
// exclusive reservation takes no shared work. A worker claims under the id the registry
// issued its machine, once it has one; that id is the machine, and it must be the token
// owner's: an id the registry does not know, or one that is another person's, is refused
// and never passed, and a registry that cannot answer refuses too. A worker that claims
// under anything else has no id yet: it is a machine nobody linked, and nothing holds it,
// unless its token's owner has a linked machine. An owner with one has no machine without
// an id, so a claim on the shared lane from such an owner that is not a device id is
// refused, never passed: a name is no way past a reservation. A claim that is not for the
// lane takes nothing a reservation holds, and the guard answers for it.
func claimedBy(ctx context.Context, org, user, identity string, lane bool) (string, *refusal) {
	id := strings.TrimSpace(identity)
	if !deviceID.MatchString(id) {
		if !lane || user == "" {
			return "", nil
		}
		devs, err := hostsOf(ctx, org, user, "", user)
		if err != nil {
			return "", refused(http.StatusServiceUnavailable, "the device registry cannot be reached")
		}
		if slices.ContainsFunc(devs, func(d client.HostDevice) bool { return d.Owner == user }) {
			return "", refused(http.StatusForbidden, "a machine of yours is linked: claim under its device id")
		}
		return "", nil
	}
	devs, err := hostsOf(ctx, org, user, id, "")
	if err != nil {
		return "", refused(http.StatusServiceUnavailable, "the device registry cannot be reached")
	}
	if !slices.ContainsFunc(devs, func(d client.HostDevice) bool { return d.ID == id && user != "" && d.Owner == user }) {
		return "", refused(http.StatusForbidden, noHost)
	}
	return id, nil
}
