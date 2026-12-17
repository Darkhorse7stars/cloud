package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// linked stands in for the device registry: the devices each (org, person)
// linked. ownsDevice answers from it, and asked records each question.
type linked struct {
	devices map[[2]string][]string
	down    bool
	asked   [][3]string
}

func (l *linked) owns(_ context.Context, org, subject, id string) error {
	l.asked = append(l.asked, [3]string{org, subject, id})
	if l.down {
		return zip.Errorf(http.StatusServiceUnavailable, "device registry: %v", errors.New("unreachable"))
	}
	for _, d := range l.devices[[2]string{org, subject}] {
		if d == id {
			return nil
		}
	}
	return zip.ErrForbidden("deviceId names no device you linked")
}

// machineField reads one string field a machine lists with.
func machineField(t *testing.T, list []byte, id, field string) string {
	t.Helper()
	var out struct {
		Targets []map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(list, &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, m := range out.Targets {
		if m["id"] == id {
			s, _ := m[field].(string)
			return s
		}
	}
	t.Fatalf("%s is not listed: %s", id, list)
	return ""
}

func TestHeartbeatDeviceIDIsTheCallersOwnDevice(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		reg := &linked{devices: map[[2]string][]string{
			{"acme", "ada"}:   {"dev_ada", "dev_ada2"},
			{"acme", "grace"}: {"dev_grace"},
		}}
		prev := ownsDevice
		ownsDevice = reg.owns
		t.Cleanup(func() { ownsDevice = prev })

		app := mountApp(t, &fakeAI{content: "x"})
		register := func(user string, body map[string]any) (int, []byte) {
			return reqAs(t, app, http.MethodPost, "/v1/agent/targets", "acme", user, false, "", body)
		}
		patch := func(id string, body map[string]any) (int, []byte) {
			return reqAs(t, app, http.MethodPatch, "/v1/agent/targets/"+id, "acme", "ada", false, "", body)
		}
		field := func(id, name string) string {
			_, b := reqAs(t, app, http.MethodGet, "/v1/agent/targets", "acme", "ada", false, "", nil)
			return machineField(t, b, id, name)
		}
		deviceOn := func(id string) string { return field(id, "deviceId") }
		beat := map[string]any{"load1": 0.5}

		// A heartbeat naming the caller's own device records it and returns it.
		code, b := register("ada", map[string]any{"label": "dbc", "host": "dbc", "metrics": beat, "deviceId": "dev_ada"})
		var made struct {
			ID       string `json:"id"`
			DeviceID string `json:"deviceId"`
		}
		if code != http.StatusCreated || json.Unmarshal(b, &made) != nil || made.ID == "" {
			t.Fatalf("register want 201, got %d (%s)", code, b)
		}
		if made.DeviceID != "dev_ada" {
			t.Fatalf("register answered deviceId %q, want dev_ada", made.DeviceID)
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("list shows deviceId %q, want dev_ada", got)
		}
		if want := [3]string{"acme", "ada", "dev_ada"}; len(reg.asked) != 1 || reg.asked[0] != want {
			t.Fatalf("registry asked %v, want [%v]", reg.asked, want)
		}

		// Another person's device, or one nobody linked, is refused, on register
		// and on a beat, and nothing is written.
		if code, b := register("ada", map[string]any{"label": "x", "host": "x", "metrics": beat, "deviceId": "dev_grace"}); code != http.StatusForbidden {
			t.Fatalf("register with another's device want 403, got %d (%s)", code, b)
		}
		_, b = reqAs(t, app, http.MethodGet, "/v1/agent/targets", "acme", "ada", false, "", nil)
		var all struct {
			Targets []map[string]any `json:"targets"`
		}
		if json.Unmarshal(b, &all) != nil || len(all.Targets) != 1 {
			t.Fatalf("a refused register created a row: %s", b)
		}
		for _, id := range []string{"dev_grace", "dev_nobody"} {
			if code, b := patch(made.ID, map[string]any{"metrics": beat, "deviceId": id}); code != http.StatusForbidden {
				t.Fatalf("beat with %s want 403, got %d (%s)", id, code, b)
			}
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("a refused beat changed deviceId to %q", got)
		}

		// A beat that names none leaves it; an over-long one is a 400; "" clears it.
		if code, _ := patch(made.ID, map[string]any{"metrics": beat}); code != http.StatusOK {
			t.Fatalf("beat want 200, got %d", code)
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("a beat with no deviceId wiped it: %q", got)
		}
		long := make([]byte, maxTargetID+1)
		for i := range long {
			long[i] = 'd'
		}
		if code, _ := patch(made.ID, map[string]any{"deviceId": string(long)}); code != http.StatusBadRequest {
			t.Fatalf("over-long deviceId want 400, got %d", code)
		}
		if code, _ := patch(made.ID, map[string]any{"deviceId": ""}); code != http.StatusOK {
			t.Fatalf("clear want 200, got %d", code)
		}
		if got := deviceOn(made.ID); got != "" {
			t.Fatalf(`deviceId "" did not clear: %q`, got)
		}

		// A beat re-names it, and a re-link carrying it keeps the one row.
		if code, b := patch(made.ID, map[string]any{"metrics": beat, "deviceId": "dev_ada"}); code != http.StatusOK {
			t.Fatalf("beat with own device want 200, got %d (%s)", code, b)
		}
		code, b = register("ada", map[string]any{"label": "dbc", "host": "dbc", "metrics": beat, "deviceId": "dev_ada"})
		var again struct {
			ID       string `json:"id"`
			DeviceID string `json:"deviceId"`
		}
		if code != http.StatusOK || json.Unmarshal(b, &again) != nil || again.ID != made.ID || again.DeviceID != "dev_ada" {
			t.Fatalf("re-link want 200 on %s with dev_ada, got %d (%s)", made.ID, code, b)
		}

		// An org admin manages ada's machine but names no device on it, not even
		// one the admin linked; the admin may clear it.
		admin := func(body map[string]any) (int, []byte) {
			return reqAs(t, app, http.MethodPatch, "/v1/agent/targets/"+made.ID, "acme", "grace", true, "", body)
		}
		if code, b := admin(map[string]any{"deviceId": "dev_grace"}); code != http.StatusForbidden {
			t.Fatalf("admin naming their own device on a member's machine want 403, got %d (%s)", code, b)
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("a refused admin patch changed deviceId to %q", got)
		}
		if code, b := admin(map[string]any{"status": "online", "deviceId": "dev_ada"}); code != http.StatusOK {
			t.Fatalf("admin restating the recorded device want 200, got %d (%s)", code, b)
		}
		if code, b := admin(map[string]any{"deviceId": ""}); code != http.StatusOK {
			t.Fatalf("admin clearing want 200, got %d (%s)", code, b)
		}
		if got := deviceOn(made.ID); got != "" {
			t.Fatalf("admin clear left %q", got)
		}
		if code, b := patch(made.ID, map[string]any{"deviceId": "dev_ada"}); code != http.StatusOK {
			t.Fatalf("owner re-naming want 200, got %d (%s)", code, b)
		}

		// While the registry cannot be asked, a beat restating the recorded device
		// lands whole without asking it; only a CHANGE fails, rather than recording
		// an unchecked id.
		reg.down = true
		asked := len(reg.asked)
		if code, b := patch(made.ID, map[string]any{"metrics": beat, "status": "draining", "deviceId": "dev_ada"}); code != http.StatusOK {
			t.Fatalf("unchanged device, registry down: want 200, got %d (%s)", code, b)
		}
		if got := field(made.ID, "status"); got != "draining" {
			t.Fatalf("the beat did not land: status %q", got)
		}
		code, b = register("ada", map[string]any{"label": "dbc", "host": "dbc", "metrics": beat, "deviceId": "dev_ada"})
		if code != http.StatusOK {
			t.Fatalf("re-link with unchanged device, registry down: want 200, got %d (%s)", code, b)
		}
		if len(reg.asked) != asked {
			t.Fatalf("the registry was asked about an unchanged device: %v", reg.asked[asked:])
		}
		if code, _ := patch(made.ID, map[string]any{"metrics": beat, "status": "offline", "deviceId": "dev_ada2"}); code != http.StatusServiceUnavailable {
			t.Fatalf("changed device, registry down: want 503, got %d", code)
		}
		if code, _ := register("ada", map[string]any{"label": "dbc", "host": "dbc", "deviceId": "dev_ada2"}); code != http.StatusServiceUnavailable {
			t.Fatalf("re-link changing device, registry down: want 503, got %d", code)
		}
		// The re-link above set it online; neither refused change wrote.
		if got, st := deviceOn(made.ID), field(made.ID, "status"); got != "dev_ada" || st != "online" {
			t.Fatalf("a refused change wrote: deviceId %q status %q", got, st)
		}
	})
}
