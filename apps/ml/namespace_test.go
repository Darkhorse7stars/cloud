package ml

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	luxlog "github.com/luxfi/log"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// mlNamespace is a namespace object; labels nil is one made before ensureNamespace
// stamped them.
func mlNamespace(name string, labels map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": meta}}
}

func scopeLabels(org, project string) map[string]any {
	l := map[string]any{managedByLabel: managedByValue, orgLabel: org}
	if project != "" {
		l[projectLabel] = project
	}
	return l
}

func isvc(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": modelKind.apiVersion, "kind": modelKind.kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
}

// servedApp mounts ml over dyn with the request on the context, as Serve does,
// so a typed op resolves its caller.
func servedApp(t *testing.T, dyn *dynamicfake.FakeDynamicClient) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("mltest"), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	mount(wireService(t, dyn), app)
	return app
}

func clusterOf(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		isvcGVR:        "InferenceServiceList",
		k8s.Namespaces: "NamespaceList",
	}, objs...)
}

// listAs lists models as one (org, project) scope and returns the status and the
// model names.
func listAs(t *testing.T, app *zip.App, org, project string) (int, []string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/v1/ml/models", nil)
	r.Header.Set("X-Org-Id", org)
	r.Header.Set("X-User-Id", "u_"+org)
	if project != "" {
		r.Header.Set("X-Project-Id", project)
	}
	resp, err := app.Test(r, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	var out struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	names := []string{}
	for _, it := range out.Items {
		names = append(names, it.Name)
	}
	return resp.StatusCode, names
}

func soleModel(t *testing.T, who string, code int, got []string, want string) {
	t.Helper()
	if code != http.StatusOK || len(got) != 1 || got[0] != want {
		t.Fatalf("%s listed %d %v, want only [%s]", who, code, got, want)
	}
}

// The collision pair: org acme's project foo and org acme-foo's default project
// were both ml-acme-foo. Each now has a namespace of its own and reads only its
// own models.
func TestTheCollisionPairReadsTwoNamespaces(t *testing.T) {
	app := servedApp(t, clusterOf(
		mlNamespace("ml-acme--foo", scopeLabels("acme", "foo")), isvc("ml-acme--foo", "acme-model"),
		mlNamespace("ml-acme-foo", scopeLabels("acme-foo", "")), isvc("ml-acme-foo", "acme-foo-model"),
	))
	code, got := listAs(t, app, "acme", "foo")
	soleModel(t, "acme/foo", code, got, "acme-model")
	code, got = listAs(t, app, "acme-foo", "")
	soleModel(t, "acme-foo", code, got, "acme-foo-model")
}

// A namespace made under the old name keeps serving the scope its labels name, so
// no live model moves — and it serves no one else: the org whose default name it
// spells is refused rather than handed another org's models.
func TestALegacyProjectNamespaceKeepsServingOnlyItsScope(t *testing.T) {
	app := servedApp(t, clusterOf(
		mlNamespace("ml-acme-foo", scopeLabels("acme", "foo")), isvc("ml-acme-foo", "live-model"),
	))
	code, got := listAs(t, app, "acme", "foo")
	soleModel(t, "acme/foo", code, got, "live-model")
	if code, got := listAs(t, app, "acme-foo", ""); code != http.StatusConflict {
		t.Fatalf("acme-foo listed %d %v, want 409: its derived name is held by acme/foo", code, got)
	}
}

// The other order: the legacy name is acme-foo's own default, and acme's project
// foo moves to the derived name rather than into acme-foo's namespace.
func TestAProjectNeverReadsAnotherOrgsDefault(t *testing.T) {
	for _, labels := range []map[string]any{scopeLabels("acme-foo", ""), nil} {
		app := servedApp(t, clusterOf(
			mlNamespace("ml-acme-foo", labels), isvc("ml-acme-foo", "acme-foo-model"),
		))
		if code, got := listAs(t, app, "acme", "foo"); code != http.StatusOK || len(got) != 0 {
			t.Fatalf("acme/foo listed %d %v (labels %v), want an empty list of its own", code, got, labels)
		}
		code, got := listAs(t, app, "acme-foo", "")
		soleModel(t, "acme-foo", code, got, "acme-foo-model")
	}
}

// An org whose name holds the delimiter keeps the default namespace it already
// has, gets no new one, and the project namespace its name spells is refused to
// the org that would otherwise derive it.
func TestADelimiterOrgKeepsOnlyWhatItHolds(t *testing.T) {
	app := servedApp(t, clusterOf(
		mlNamespace("ml-acme--foo", scopeLabels("acme--foo", "")), isvc("ml-acme--foo", "theirs"),
	))
	code, got := listAs(t, app, "acme--foo", "")
	soleModel(t, "acme--foo", code, got, "theirs")
	if code, got := listAs(t, app, "acme", "foo"); code != http.StatusConflict {
		t.Fatalf("acme/foo listed %d %v, want 409: ml-acme--foo is held by acme--foo", code, got)
	}
	if code, _ := listAs(t, app, "other--org", ""); code != http.StatusForbidden {
		t.Fatalf("a new delimiter org listed %d, want 403: it derives no namespace", code)
	}
}

// The write path asks again at the moment it writes: a namespace another scope
// holds is never written into, whatever bind saw.
func TestEnsureNamespaceRefusesAHeldNamespace(t *testing.T) {
	dyn := clusterOf(mlNamespace("ml-acme-foo", scopeLabels("acme", "foo")))
	s := wireService(t, dyn)
	if err := ensureNamespace(s, t.Context(), "ml-acme-foo", "acme-foo", "default"); err != errHeld {
		t.Fatalf("ensureNamespace into acme/foo's namespace as acme-foo = %v, want errHeld", err)
	}
	if err := ensureNamespace(s, t.Context(), "ml-acme-foo", "acme", "foo"); err != nil {
		t.Fatalf("ensureNamespace as its holder = %v", err)
	}
	if err := ensureNamespace(s, t.Context(), "ml-acme--bar", "acme", "bar"); err != nil {
		t.Fatalf("ensureNamespace of a new derived namespace = %v", err)
	}
	ns, err := dyn.Resource(k8s.Namespaces).Get(t.Context(), "ml-acme--bar", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("created namespace: %v", err)
	}
	if got := holderOf(ns); got != (held{"acme", "bar"}) {
		t.Fatalf("created namespace is held by %+v, want acme/bar", got)
	}
}

// bind reads who holds a derived namespace from one List shared by every tenant,
// not one read per request, and confirms a legacy name live: three rounds over
// two derived scopes and one legacy scope list the namespaces once and get only
// the legacy name, once per request on it.
func TestBindListsNamespacesOncePerTTL(t *testing.T) {
	dyn := clusterOf(
		mlNamespace("ml-acme", scopeLabels("acme", "")), isvc("ml-acme", "a"),
		mlNamespace("ml-globex", scopeLabels("globex", "")), isvc("ml-globex", "g"),
		mlNamespace("ml-acme-foo", scopeLabels("acme", "foo")), isvc("ml-acme-foo", "f"),
	)
	app := servedApp(t, dyn)
	for range 3 {
		for _, sc := range [][2]string{{"acme", ""}, {"globex", ""}, {"acme", "foo"}} {
			if code, _ := listAs(t, app, sc[0], sc[1]); code != http.StatusOK {
				t.Fatalf("%v listed %d", sc, code)
			}
		}
	}
	var lists, gets int
	for _, a := range dyn.Actions() {
		if a.GetResource().Resource != "namespaces" {
			continue
		}
		switch a.GetVerb() {
		case "list":
			lists++
		case "get":
			gets++
		}
	}
	if lists != 1 || gets != 3 {
		t.Fatalf("nine requests read namespaces with %d lists and %d gets, want 1 list and 3 gets (the legacy scope's)", lists, gets)
	}
}

// A legacy name the scope does not derive is confirmed live before bind serves
// it: once ml-acme-foo leaves acme/foo and acme-foo recreates it as its default,
// acme/foo lists nothing and cannot delete acme-foo's model, inside nsListTTL.
func TestBindConfirmsALegacyHolderLive(t *testing.T) {
	dyn := clusterOf(mlNamespace("ml-acme-foo", scopeLabels("acme", "foo")), isvc("ml-acme-foo", "mine"))
	app := servedApp(t, dyn)
	code, got := listAs(t, app, "acme", "foo")
	soleModel(t, "acme/foo before the move", code, got, "mine")

	ctx := t.Context()
	if err := dyn.Resource(k8s.Namespaces).Delete(ctx, "ml-acme-foo", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(k8s.Namespaces).Create(ctx, mlNamespace("ml-acme-foo", scopeLabels("acme-foo", "")), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(isvcGVR).Namespace("ml-acme-foo").Create(ctx, isvc("ml-acme-foo", "theirs"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if code, got = listAs(t, app, "acme", "foo"); code != http.StatusOK || len(got) != 0 {
		t.Fatalf("acme/foo lists %d %v after the move, want 200 []", code, got)
	}
	r := httptest.NewRequest(http.MethodDelete, "/v1/ml/models/theirs", nil)
	r.Header.Set("X-Org-Id", "acme")
	r.Header.Set("X-User-Id", "u_acme")
	r.Header.Set("X-Project-Id", "foo")
	resp, err := app.Test(r, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("acme/foo DELETE acme-foo's model = %d, want 404", resp.StatusCode)
	}
	if _, err := dyn.Resource(isvcGVR).Namespace("ml-acme-foo").Get(ctx, "theirs", metav1.GetOptions{}); err != nil {
		t.Fatalf("acme-foo's model is gone: %v", err)
	}
}
