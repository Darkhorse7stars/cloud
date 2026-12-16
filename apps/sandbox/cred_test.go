package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/iam"
	"zap-proto.io/zip"
)

// podWith renders the object this package would actually send to the apiserver,
// and hands back both halves a reader cares about. Rendering the real thing is
// the point — a test against the map literal in podSpec would pass while the
// container it built carried something else.
func podWith(t *testing.T, class string, cr cred) (spec, container map[string]any) {
	t.Helper()
	r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox"}
	u := r.podSpec(Sandbox{ID: "m_1", Class: class, Pod: "m-1", Org: "acme", Image: "img"}, cr)
	spec, ok := u.Object["spec"].(map[string]any)
	if !ok {
		t.Fatalf("%s: no spec", class)
	}
	cs, ok := spec["containers"].([]any)
	if !ok || len(cs) != 1 {
		t.Fatalf("%s: want one container, got %v", class, spec["containers"])
	}
	container, ok = cs[0].(map[string]any)
	if !ok {
		t.Fatalf("%s: container is not an object", class)
	}
	return spec, container
}

func TestOnlyASuperAdminsDevSandboxIsAdmin(t *testing.T) {
	for _, c := range []struct {
		class string
		super bool
		want  bool
	}{
		{"dev", true, true},
		{"dev", false, false},
		{"exec", true, false},
		{"exec", false, false},
		{"desktop", true, false},
		{"desktop", false, false},
		// A class this package does not serve is not admin either. Lease refuses
		// these before the predicate is ever asked, but a predicate that answers
		// true for a word nobody validated is one refactor from being the only
		// check left.
		{"", true, false},
		{"admin", true, false},
	} {
		if got := admin(c.class, c.super); got != c.want {
			t.Fatalf("admin(%q, super=%v) = %v, want %v", c.class, c.super, got, c.want)
		}
	}
}

func TestAnOrdinarySandboxIsHandedNothing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, class := range []string{"exec", "dev", "desktop", "browser", "android"} {
			_, c := podWith(t, class, cred{})
			if env, stated := c["env"]; stated {
				t.Fatalf("%s: unexpected environment %v", class, env)
			}
		}
	})
}

// TestNoCredentialSurvivesAFalseSuper walks the path a request actually takes —
// predicate, then image, then pod — with super=false, and refuses to find any
// trace of the admin arrangement in any of the three.
//
// The three are checked TOGETHER on purpose. Each is individually covered
// elsewhere; what this states is that they agree, because the failure that would
// hurt is one of them saying yes while the others say no.
func TestNoCredentialSurvivesAFalseSuper(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.1.0"}
		for _, class := range []string{"exec", "dev", "desktop", "browser", "android"} {
			if admin(class, false) {
				t.Fatalf("%s: admin(super=false) is true", class)
			}
			if img := r.imageFor(class, false); strings.Contains(img, "admin") {
				t.Fatalf("%s: a non-super lease resolved the admin image %q", class, img)
			}
			// And the belt-and-braces case: even if a cred were somehow built for a
			// non-super lease, nothing in Lease would pass it — but assert the shape
			// the caller relies on rather than the accident that protects it.
			_, c := podWith(t, class, cred{})
			if _, stated := c["env"]; stated {
				t.Fatalf("%s: non-super pod states env", class)
			}
		}
	})
}

func TestOperatorSessionIsNotExchanged(t *testing.T) {
	t.Setenv("IAM_SANDBOX_CLIENT_ID", "sandbox")
	t.Setenv("IAM_SANDBOX_CLIENT_SECRET", "test")
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "operator", Admin: true})
	s, err := sessionFor(ctx, "test-bearer", time.Minute)
	if err != nil || s.Token != "" {
		t.Fatal("an operator bearer must never enter the sandbox exchange")
	}
}

func TestOperatorPodCarriesNoClusterCredentials(t *testing.T) {
	r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.1.0"}
	spec := r.podSpec(Sandbox{ID: "m_dev", Org: "acme", Class: "dev", Pod: "m-dev", Runtime: shared, Image: r.imageFor("dev", true)}, cred{}).Object["spec"].(map[string]any)
	raw := renderedText(t, spec)
	for _, field := range []string{"KUBECONFIG", ".kube/config", "serviceAccountToken"} {
		if strings.Contains(raw, field) {
			t.Fatalf("operator pod includes %s", field)
		}
	}
	if spec["automountServiceAccountToken"] != false {
		t.Fatal("operator pod may receive a service account token")
	}
}

func TestAdminSandboxKeepsEveryOtherRefusal(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, cr := range []cred{{}, {session: iam.Session{Token: "ordinary-session"}}} {
			spec, c := podWith(t, "dev", cr)
			if spec["automountServiceAccountToken"] != false {
				t.Fatalf("automountServiceAccountToken = %v, want false — a token minted "+
					"by Kubernetes is refused for every pod, including this one",
					spec["automountServiceAccountToken"])
			}
			if spec["enableServiceLinks"] != false {
				t.Fatalf("enableServiceLinks = %v, want false", spec["enableServiceLinks"])
			}
			sc, ok := spec["securityContext"].(map[string]any)
			if !ok || sc["runAsNonRoot"] != true || sc["runAsUser"] != int64(1000) {
				t.Fatalf("pod securityContext relaxed: %v", spec["securityContext"])
			}
			csc, ok := c["securityContext"].(map[string]any)
			if !ok || csc["allowPrivilegeEscalation"] != false {
				t.Fatalf("container securityContext relaxed: %v", c["securityContext"])
			}
			// No projected token by another name, either.
			if strings.Contains(renderedText(t, spec), "serviceAccountToken") {
				t.Fatal("the pod projects a service-account token")
			}
		}
	})
}

// renderedText flattens the object to text so a test can ask whether a value
// appears ANYWHERE in it, rather than in the one field the author thought of.
func renderedText(t *testing.T, v any) string {
	t.Helper()
	var b strings.Builder
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, vv := range t {
				b.WriteString(k)
				b.WriteByte('\n')
				walk(vv)
			}
		case []any:
			for _, vv := range t {
				walk(vv)
			}
		default:
			b.WriteString(fmt.Sprint(x))
			b.WriteByte('\n')
		}
	}
	walk(v)
	return b.String()
}

// ── the owner's own session ──────────────────────────────────────────────────

// A lease with no bearer to exchange gets no session and no error. An API key is
// not a relayable bearer and a plane lease carries a user token only when a sibling
// relays one, so "nothing to exchange" is an ordinary outcome and must not fail a lease.
func TestNoBearerIsNoSessionAndNoError(t *testing.T) {
	t.Setenv("IAM_SANDBOX_CLIENT_ID", "hanzo-sandbox")
	t.Setenv("IAM_SANDBOX_CLIENT_SECRET", "secret")
	for _, bearer := range []string{"", "   "} {
		s, err := sessionFor(context.Background(), bearer, time.Hour)
		if err != nil {
			t.Fatalf("bearer %q: %v", bearer, err)
		}
		if s.Token != "" {
			t.Fatalf("bearer %q produced a token", bearer)
		}
	}
}

// A deployment that wires no sandbox client mints nothing — and says so by handing
// back an empty session rather than by failing every lease on the fleet.
func TestNoSandboxClientIsNoSession(t *testing.T) {
	t.Setenv("IAM_SANDBOX_CLIENT_ID", "")
	t.Setenv("IAM_SANDBOX_CLIENT_SECRET", "")
	s, err := sessionFor(context.Background(), "a.b.c", time.Hour)
	if err != nil || s.Token != "" {
		t.Fatalf("session=%q err=%v; want neither", s.Token, err)
	}
}

// THE CONSOLE CLIENT IS NOT A FALLBACK. Both credentials sit in this process, and
// the console's may act for a reserved-org subject where this one may not — so a
// sandbox that reached for it when its own was unset would hand a pod exactly the
// credential the separate client exists to keep out, and would do it precisely
// when the deployment was misconfigured. Unset means no session.
func TestTheConsoleClientIsNeverBorrowed(t *testing.T) {
	t.Setenv("IAM_SANDBOX_CLIENT_ID", "")
	t.Setenv("IAM_SANDBOX_CLIENT_SECRET", "")
	t.Setenv("IAM_MINT_CLIENT_ID", "hanzo-console")
	t.Setenv("IAM_MINT_CLIENT_SECRET", "secret")
	t.Setenv("IAM_URL", "http://127.0.0.1:1") // any exchange attempt would fail loudly here
	s, err := sessionFor(context.Background(), "a.b.c", time.Hour)
	if err != nil || s.Token != "" {
		t.Fatalf("the console credential was borrowed: session=%q err=%v", s.Token, err)
	}
}

// THE TOKEN IS NOT IN THE SCRIPT. It goes in on stdin, because a value in argv is
// published by `ps` and by /proc to every process in the pod — which is exactly
// the population this credential is scoped against.
func TestTheTokenNeverAppearsInTheScript(t *testing.T) {
	s := iam.Session{Token: "header.payload.signature", Email: "a@hanzo.ai", Display: "A"}
	if got := script(s, "hanzo"); strings.Contains(got, s.Token) {
		t.Fatalf("the script carries the token:\n%s", got)
	}
}

// The credential is offered to the FORGE and to nothing else. A bare
// `credential.helper` would hand the owner's platform token to github.com — or to
// whatever host a checkout inside the sandbox points at — on the first fetch.
func TestTheGitCredentialIsScopedToTheForge(t *testing.T) {
	for brandID, host := range map[string]string{"hanzo": "git.hanzo.ai", "lux": "git.lux.network", "zoo": "git.zoo.ngo"} {
		got := script(iam.Session{Token: "t"}, brandID)
		want := "'credential.https://" + host + ".helper'"
		if !strings.Contains(got, want) {
			t.Fatalf("%s: script does not scope the helper to %s:\n%s", brandID, host, got)
		}
		for _, loose := range []string{"git config --global credential.helper ", "--global credential.helper="} {
			if strings.Contains(got, loose) {
				t.Fatalf("%s: script sets an unscoped credential helper:\n%s", brandID, got)
			}
		}
	}
}

// An identity is DATA, and a display name is whatever IAM holds for a user. Every
// value crossing into the script is quoted, so a name that looks like a command is
// a name.
func TestAnIdentityCannotBecomeACommand(t *testing.T) {
	got := script(iam.Session{
		Token:   "t",
		Display: "'; touch /tmp/pwned; echo '",
		Email:   "$(touch /tmp/pwned)@hanzo.ai",
	}, "hanzo")
	for _, bad := range []string{"; touch /tmp/pwned; echo ", "$(touch"} {
		// The bytes may appear INSIDE a quoted word; what must not appear is an
		// unquoted one. Both values are wrapped, so the shell sees literals.
		if strings.Contains(got, bad) && !strings.Contains(got, shellQuote("'; touch /tmp/pwned; echo '")) &&
			!strings.Contains(got, shellQuote("$(touch /tmp/pwned)@hanzo.ai")) {
			t.Fatalf("an identity escaped its quotes:\n%s", got)
		}
	}
	if !strings.Contains(got, `export HOME="${HOME:-`+home+`}"`) {
		t.Fatalf("the script does not settle HOME:\n%s", got)
	}
}

// An identity IAM did not state is not invented. A session with no email leaves
// git's identity unset rather than writing an empty one, which git reports
// honestly the first time somebody commits.
func TestAnAbsentIdentityIsNotWritten(t *testing.T) {
	got := script(iam.Session{Token: "t"}, "hanzo")
	for _, k := range []string{"user.name", "user.email"} {
		if strings.Contains(got, k) {
			t.Fatalf("script writes %s from an empty claim:\n%s", k, got)
		}
	}
}

// The session is a credential and belongs nowhere near the Pod spec: a value there
// is a value in etcd and in every `kubectl describe` of that pod.
func TestTheSessionIsNeverInTheKubernetesObject(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		spec, c := podWith(t, "dev", cred{session: iam.Session{Token: "header.payload.signature"}})
		for _, m := range []map[string]any{spec, c} {
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "header.payload.signature") {
				t.Fatalf("the session token is in the Kubernetes object: %s", raw)
			}
		}
		if _, stated := c["env"]; stated {
			t.Fatalf("a session-bearing ordinary sandbox states env %v", c["env"])
		}
	})
}

// A caller may name its own image. One without git has nothing to configure and
// one without hanzo has nothing to sign in, so each half asks before it acts —
// a lease is not failed over a credential its image could not have spent.
func TestAnImageWithoutTheToolsIsNotAFailedLease(t *testing.T) {
	got := script(iam.Session{Token: "t", Email: "a@hanzo.ai"}, "hanzo")
	for _, tool := range []string{"git", "hanzo"} {
		if !strings.Contains(got, "if command -v "+tool+" >/dev/null; then") {
			t.Fatalf("the script runs %s without asking whether it is there:\n%s", tool, got)
		}
	}
}

// AN IDENTITY OUTAGE IS NOT A SANDBOX OUTAGE. When the exchange cannot be made,
// the lease still happens and the pod holds nothing — which is the sandbox
// everybody had before any of this existed. The alternative would have let one
// unreachable dependency stop every sandbox on the fleet, and it would have
// denied nothing that is not already denied.
func TestAnIdentityOutageStillLeases(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("IAM_SANDBOX_CLIENT_ID", "hanzo-sandbox")
		t.Setenv("IAM_SANDBOX_CLIENT_SECRET", "secret")
		t.Setenv("IAM_URL", "http://127.0.0.1:1") // nothing answers here
		s, err := sessionFor(context.Background(), "a.b.c", time.Minute)
		if err == nil {
			t.Fatal("an unreachable IAM was reported as success")
		}
		if s.Token != "" {
			t.Fatal("an unreachable IAM produced a token")
		}
		// And the pod that gets that zero session is the one this package has always
		// built: no env, nothing to deliver.
		_, c := podWith(t, "exec", cred{session: s})
		if _, stated := c["env"]; stated {
			t.Fatalf("a session-less sandbox states env %v", c["env"])
		}
	})
}
