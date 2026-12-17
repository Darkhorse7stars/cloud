package deploy

import (
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// cdAppIn is a CD Application that deploys into ns under the AppProject project.
func cdAppIn(name, ns, project string) *unstructured.Unstructured {
	cr := cdApp(name, "https://git.hanzo.ai/hanzoai/universe", "3af69f9d", "Synced", "Healthy", nil)
	spec := cr.Object["spec"].(map[string]any)
	spec["project"] = project
	spec["destination"] = map[string]any{"server": "https://kubernetes.default.svc", "namespace": ns}
	return cr
}

// An org slugged `zen` is not the owner of the platform namespace zen. Every CD
// read the console offers an org (list, detail, gitops, live) shows it nothing
// there, however the platform's Application is named, fenced or labelled, and
// still shows it the namespace the platform derived for it, tenant-zen.
func TestAnOrgNamedLikeAPlatformNamespaceSeesNothingInIt(t *testing.T) {
	stubLabels(t, nil)
	platform := []*unstructured.Unstructured{
		cdAppIn("zen", "zen", "hanzo-platform"),               // the platform's zen service
		cdAppIn("zen-gateway", "zen", "zen"),                  // fenced under a project named zen
		cdAppIn("zen-engine", "zen-engine", "hanzo-platform"), // under a zen- prefix
	}
	labelled := cdAppIn("zen-api", "zen", "hanzo-platform")
	labelled.SetLabels(map[string]string{orgLabel: "zen"}) // a label is not a derivation
	own := cdAppIn("zen-site", "tenant-zen", "tenant-zen")

	s := fakeService(platform[0], platform[1], platform[2], labelled, own)
	zen := orgHeaders("zen")

	status, body := listApplicationsAs(t, s, zen)
	if status != http.StatusOK {
		t.Fatalf("list status = %d, want 200", status)
	}
	if names := itemNames(body); len(names) != 1 || names[0] != "zen-site" {
		t.Fatalf("org zen listed %v, want only its own [zen-site]", names)
	}

	for _, name := range []string{"zen", "zen-gateway", "zen-engine", "zen-api", "gateway", "engine"} {
		resp := getAs(t, s, "/v1/deploy/applications/"+name, zen)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("org zen GET /v1/deploy/applications/%s = %d, want 404", name, resp.StatusCode)
		}
	}

	for _, name := range []string{"zen-site", "site"} {
		resp := getAs(t, s, "/v1/deploy/applications/"+name, zen)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("org zen GET /v1/deploy/applications/%s = %d, want 200 for its own", name, resp.StatusCode)
		}
	}

	gitops := jsonBody(t, getAs(t, s, "/v1/deploy/gitops", zen))
	if apps, _ := gitops["applications"].([]any); len(apps) != 1 {
		t.Fatalf("org zen GET /v1/deploy/gitops = %v, want only its own application", apps)
	}

	live := decodeLive(t, getAs(t, s, "/v1/deploy/live", zen))
	if len(live.Services) != 1 || live.Services[0].Name != "zen-site" {
		t.Fatalf("org zen GET /v1/deploy/live = %+v, want only zen-site", live.Services)
	}

	// A SuperAdmin still sees the whole plane.
	status, body = listApplicationsAs(t, s, map[string]string{"X-User-IsAdmin": "true"})
	if status != http.StatusOK || len(itemNames(body)) != 5 {
		t.Fatalf("SuperAdmin list = %d %v, want all 5", status, itemNames(body))
	}
}

// The predicate itself: only a namespace or fence the platform derived for the
// org admits a CD Application, and a family prefix is never an org.
func TestAllowsCDAdmitsOnlyDerivedNamespaces(t *testing.T) {
	for _, c := range []struct {
		org, ns, project string
		want             bool
	}{
		{"acme", "tenant-acme", "tenant-acme", true},
		{"acme", "tenant-acme", "hanzo-platform", true},
		{"acme", "", "tenant-acme", true},
		{"acme", "ml-acme", "hanzo-platform", true},
		{"zen", "zen", "hanzo-platform", false},
		{"zoo", "zoo", "zoo", false},
		{"hanzo", "hanzo", "hanzo", false},
		{"team", "team-go", "hanzo-platform", false},
		{"tenant", "tenant-acme", "tenant-acme", false},
		{"ml", "ml-acme", "hanzo-platform", false},
		{"acme", "tenant-acme-foo", "tenant-acme-foo", false},
		{"acme", "ml-acme-foo", "hanzo-platform", false},
		// The ML collision pair: acme's project foo and acme-foo's default.
		{"acme", "ml-acme--foo", "hanzo-platform", true},
		{"acme-foo", "ml-acme--foo", "hanzo-platform", false},
		{"acme-foo", "ml-acme-foo", "hanzo-platform", true},
	} {
		cr := cdAppIn(c.org+"-app", c.ns, c.project)
		sc := scope{org: c.org}
		if got := sc.allowsCD(observeGitOpsApp(cr), cr); got != c.want {
			t.Errorf("org %q, destination %q, project %q: allowsCD = %v, want %v", c.org, c.ns, c.project, got, c.want)
		}
	}
}

// The console reads an ML namespace back to the one org it was derived for:
// org acme's project foo (ml-acme--foo) is acme's, and org acme-foo's default
// project (ml-acme-foo) is acme-foo's, though a single hyphen once spelled both.
func TestTheConsoleReadsTheMLCollisionPairApart(t *testing.T) {
	s := fakeService(
		cdAppIn("acme-trainer", "ml-acme--foo", "hanzo-platform"),
		cdAppIn("acme-foo-trainer", "ml-acme-foo", "hanzo-platform"),
	)
	for org, want := range map[string]string{"acme": "acme-trainer", "acme-foo": "acme-foo-trainer"} {
		status, body := listApplicationsAs(t, s, orgHeaders(org))
		if names := itemNames(body); status != http.StatusOK || len(names) != 1 || names[0] != want {
			t.Errorf("org %s listed %d %v, want only [%s]", org, status, names, want)
		}
	}
}
