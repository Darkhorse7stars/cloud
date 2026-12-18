package ml

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestTenantNS(t *testing.T) {
	// A max-length org (42, orgRE) + a 20-char project composes to
	// len("ml-")+42+len("--")+20 = 67 > 63 — proving the composed-length guard fires
	// even though each component is individually valid.
	longOrg := strings.Repeat("a", 42)     // valid orgRE (max)
	longProject := strings.Repeat("p", 20) // valid projectRE; overflows only when combined
	cases := []struct {
		name        string
		org         string
		project     string
		admin       bool
		wantNS      string
		wantLegacy  string
		wantOrg     string
		wantProject string
		wantError   bool
	}{
		// Default project (empty or literal "default") keeps the per-org namespace.
		{"plain org", "acme", "", false, "ml-acme", "ml-acme", "acme", "default", false},
		{"uppercase org refused, never lowered onto acme", "ACME", "", false, "", "", "", "", true},
		{"padded org refused, never trimmed onto acme", "  acme  ", "", false, "", "", "", "", true},
		{"hyphenated org", "acme-corp", "", false, "ml-acme-corp", "ml-acme-corp", "acme-corp", "default", false},
		{"literal default project", "acme", "default", false, "ml-acme", "ml-acme", "acme", "default", false},
		{"empty + admin -> admin bucket", "", "", true, "ml-admin", "ml-admin", "admin", "default", false},
		// A non-default project is delimited by "--"; the legacy name is what it was.
		{"non-default project", "acme", "research", false, "ml-acme--research", "ml-acme-research", "acme", "research", false},
		{"uppercase project refused, never lowered", "acme", "Research", false, "", "", "", "", true},
		{"padded project refused, never trimmed", "acme", "  research  ", false, "", "", "", "", true},
		{"admin bucket + project", "", "ops", true, "ml-admin--ops", "ml-admin-ops", "admin", "ops", false},
		// An org holding the delimiter derives no namespace; only a legacy one it holds can serve it.
		{"delimiter org", "acme--foo", "", false, "", "ml-acme--foo", "acme--foo", "default", false},
		// Over the label limit: no derived name, and no legacy one could exist.
		{"org+project over 63 chars", longOrg, longProject, false, "", "", longOrg, longProject, false},
		// Rejections.
		{"empty + non-admin -> 403", "", "", false, "", "", "", "", true},
		{"underscore org rejected", "acme_corp", "", false, "", "", "", "", true},
		{"bang org rejected", "acme!", "", false, "", "", "", "", true},
		{"leading hyphen org rejected", "-acme", "", false, "", "", "", "", true},
		{"trailing hyphen org rejected", "acme-", "", false, "", "", "", "", true},
		{"underscore project rejected", "acme", "my_proj", false, "", "", "", "", true},
		{"opaque id project rejected", "acme", "proj_ab12", false, "", "", "", "", true},
		{"trailing hyphen project rejected", "acme", "proj-", false, "", "", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, err := tenantNS(tc.org, tc.project, tc.admin)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error for org=%q project=%q admin=%v", tc.org, tc.project, tc.admin)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if sc.ns != tc.wantNS || sc.legacy != tc.wantLegacy || sc.org != tc.wantOrg || sc.project != tc.wantProject {
				t.Fatalf("tenantNS(%q,%q,%v) = %+v, want ns %q legacy %q org %q project %q",
					tc.org, tc.project, tc.admin, sc, tc.wantNS, tc.wantLegacy, tc.wantOrg, tc.wantProject)
			}
			if (sc.ns == "") != (sc.why != nil) {
				t.Fatalf("ns %q with why %v: a scope with no derived namespace must say why", sc.ns, sc.why)
			}
			if len(sc.ns) > 63 {
				t.Fatalf("namespace %q exceeds the 63-char DNS-1123 label limit", sc.ns)
			}
		})
	}
}

// TestTenantNSInjective is the cross-tenant fold guard: distinct scopes map to
// distinct namespaces across BOTH dimensions — org and project — so no two
// tenants share one.
func TestTenantNSInjective(t *testing.T) {
	scopes := [][2]string{
		{"a-b", ""}, {"a", "b"}, // the cross-dimension pair the single hyphen folded
		{"acme-foo", ""}, {"acme", "foo"},
		{"acme", "a-b"}, {"acme", "a--b"}, {"acme-a", "b"}, {"acme", ""},
	}
	seen := map[string][2]string{}
	for _, sc := range scopes {
		got, err := tenantNS(sc[0], sc[1], false)
		if err != nil || got.ns == "" {
			t.Fatalf("tenantNS(%q, %q) = %+v, %v", sc[0], sc[1], got, err)
		}
		if prev, dup := seen[got.ns]; dup {
			t.Fatalf("scopes %v and %v both map to %q", prev, sc, got.ns)
		}
		seen[got.ns] = sc
	}
}

func TestNameRE(t *testing.T) {
	valid := []string{"a", "foo", "foo-bar", "model-1", "abc123", "a-b-c-d"}
	invalid := []string{"", "-foo", "foo-", "Foo", "foo_bar", "a.b", "foo bar",
		"this-name-is-way-too-long-to-be-a-valid-dns-1123-label-because-it-exceeds-the-sixty-three-character-limit"}
	for _, v := range valid {
		if !nameRE.MatchString(v) {
			t.Errorf("expected %q valid", v)
		}
	}
	for _, v := range invalid {
		if nameRE.MatchString(v) {
			t.Errorf("expected %q invalid", v)
		}
	}
}

// TestLabelsForTenantBoundary proves a caller cannot override the tenant org
// label or the managed-by marker via user-supplied labels, and that the project
// label is stamped for a non-default project (non-overridable) but absent for the
// default one (backward-compatible single-project shape).
func TestLabelsForTenantBoundary(t *testing.T) {
	// Default project: org + managed-by non-overridable; NO project label stamped.
	got := labelsFor("acme", "default", map[string]string{
		"team":         "ml",
		orgLabel:       "evil-tenant", // attempted override
		managedByLabel: "attacker",    // attempted override
	})
	if got[orgLabel] != "acme" {
		t.Fatalf("org label override leaked: %v", got[orgLabel])
	}
	if got[managedByLabel] != managedByValue {
		t.Fatalf("managed-by override leaked: %v", got[managedByLabel])
	}
	if got["team"] != "ml" {
		t.Fatalf("benign user label dropped: %v", got["team"])
	}
	if _, ok := got[projectLabel]; ok {
		t.Fatalf("default project must stamp no project label, got %v", got[projectLabel])
	}

	// Non-default project: the project label is stamped and non-overridable.
	got = labelsFor("acme", "research", map[string]string{
		projectLabel: "evil-project", // attempted override
	})
	if got[projectLabel] != "research" {
		t.Fatalf("project label override leaked: %v", got[projectLabel])
	}
	if got[orgLabel] != "acme" {
		t.Fatalf("org label wrong for non-default project: %v", got[orgLabel])
	}
}

func TestView(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.kserve.io/v1beta1",
		"kind":       "InferenceService",
		"metadata":   map[string]any{"name": "m1", "namespace": "ml-acme"},
		"spec":       map[string]any{"predictor": map[string]any{"model": map[string]any{"runtime": "x"}}},
		"status":     map[string]any{"url": "http://m1.ml-acme.svc.cluster.local"},
	}}

	// Asserted on the BYTES, not on Go field access: view returns the mlResource
	// the typed ops publish where it used to return a map[string]any, and the whole
	// requirement of that change is that the wire did not move. encoding/json sorts
	// a map's keys and marshals a struct's fields in declaration order, so this is
	// also the gate on mlResource's alphabetical field order.
	noSpec, err := json.Marshal(view(obj, false))
	if err != nil {
		t.Fatalf("marshal list view: %v", err)
	}
	const wantList = `{"createdAt":"0001-01-01T00:00:00Z","name":"m1",` +
		`"status":{"url":"http://m1.ml-acme.svc.cluster.local"}}`
	if string(noSpec) != wantList {
		t.Fatalf("list view = %s\nwant       %s", noSpec, wantList)
	}

	withSpec, err := json.Marshal(view(obj, true))
	if err != nil {
		t.Fatalf("marshal object view: %v", err)
	}
	const wantObject = `{"createdAt":"0001-01-01T00:00:00Z","name":"m1",` +
		`"spec":{"predictor":{"model":{"runtime":"x"}}},` +
		`"status":{"url":"http://m1.ml-acme.svc.cluster.local"}}`
	if string(withSpec) != wantObject {
		t.Fatalf("object view = %s\nwant         %s", withSpec, wantObject)
	}
}

// A CR that carries an EMPTY spec or status object still says so on the wire:
// `{}` is present, and only an ABSENT key is omitted. That distinction is why
// mlResource holds *map[string]any rather than a map with `omitempty` — the map
// form would drop a `{}` this route has always sent.
func TestViewKeepsAnEmptyObjectAndOmitsAnAbsentOne(t *testing.T) {
	empty := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "m1"},
		"spec":     map[string]any{},
		"status":   map[string]any{},
	}}
	got, err := json.Marshal(view(empty, true))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"createdAt":"0001-01-01T00:00:00Z","name":"m1","spec":{},"status":{}}`
	if string(got) != want {
		t.Fatalf("empty spec/status = %s\nwant                 %s", got, want)
	}

	absent := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "m1"},
	}}
	got, err = json.Marshal(view(absent, true))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const wantAbsent = `{"createdAt":"0001-01-01T00:00:00Z","name":"m1"}`
	if string(got) != wantAbsent {
		t.Fatalf("absent spec/status = %s\nwant                  %s", got, wantAbsent)
	}
}

func TestInternalURL(t *testing.T) {
	// address.url (internal) wins over url (external).
	both := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"url":     "http://external.example.com",
		"address": map[string]any{"url": "http://m1.ml-acme.svc.cluster.local"},
	}}}
	if got := internalURL(both); got != "http://m1.ml-acme.svc.cluster.local" {
		t.Fatalf("address.url should win, got %q", got)
	}
	// falls back to url.
	only := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"url": "http://external.example.com",
	}}}
	if got := internalURL(only); got != "http://external.example.com" {
		t.Fatalf("should fall back to url, got %q", got)
	}
	// empty when not ready.
	none := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{}}}
	if got := internalURL(none); got != "" {
		t.Fatalf("unready model should have no address, got %q", got)
	}
}

// TestGVRs pins the wire identity of every managed resource — a typo here
// silently breaks every call against that CRD.
func TestGVRs(t *testing.T) {
	cases := []struct {
		name            string
		group, ver, res string
		got             [3]string
	}{
		{"InferenceService", "serving.kserve.io", "v1beta1", "inferenceservices",
			[3]string{isvcGVR.Group, isvcGVR.Version, isvcGVR.Resource}},
		// v1alpha1, not the InferenceService's v1beta1 — kserve serves the runtime
		// kinds at a different version, and reading the wrong one comes back "the
		// server doesn't have a resource type", which the capacity clause would
		// report as a broken probe forever.
		{"ClusterServingRuntime", "serving.kserve.io", "v1alpha1", "clusterservingruntimes",
			[3]string{runtimeGVR.Group, runtimeGVR.Version, runtimeGVR.Resource}},
	}
	for _, tc := range cases {
		want := [3]string{tc.group, tc.ver, tc.res}
		if tc.got != want {
			t.Errorf("%s GVR = %v, want %v", tc.name, tc.got, want)
		}
	}
	// the create kind must carry apiVersion = group/version and the right kind.
	if modelKind.apiVersion != "serving.kserve.io/v1beta1" || modelKind.kind != "InferenceService" {
		t.Errorf("modelKind wrong: %+v", modelKind)
	}
}
