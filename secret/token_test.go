package secret

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
)

const (
	buildScope = "read:repository read:package"
	forge      = "https://git.hanzo.ai"
)

// grants is an IAM double for the workload grant: it admits the projected
// assertion, records the form asked, and answers with the scope it grants.
func grants(t *testing.T, ttl int, granted string, asked *url.Values) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("assertion") != "assertion.jwt" {
			t.Error("wrong workload assertion")
		}
		*asked = r.Form
		answer := map[string]any{"access_token": "eyNative.e30.signature", "expires_in": ttl}
		if granted != "" {
			answer["scope"] = granted
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func noKMS(t *testing.T) http.HandlerFunc {
	return func(http.ResponseWriter, *http.Request) { t.Error("token exchange must not use KMS") }
}

func TestWorkloadTokenFileNeverContainsAssertionAndRefusesShortExpiry(t *testing.T) {
	for _, ttl := range []int{3600, 60} {
		t.Run(strconv.Itoa(ttl), func(t *testing.T) {
			var asked url.Values
			stand(t, grants(t, ttl, buildScope, &asked), noKMS(t))
			path := t.TempDir() + "/token"
			err := Run(t.Context(), []string{"token", "--out", path, "--scope", buildScope, "--resource", forge})
			if asked.Get("scope") != buildScope || asked.Get("resource") != forge {
				t.Fatalf("asked scope %q resource %q, want %q for %q", asked.Get("scope"), asked.Get("resource"), buildScope, forge)
			}
			if ttl < 1800 {
				if err == nil {
					t.Fatal("short expiry admitted")
				}
				if _, e := os.Stat(path); !os.IsNotExist(e) {
					t.Fatal("refused token reached a file")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, e := os.ReadFile(path)
			if e != nil || string(b) != "eyNative.e30.signature" || strings.Contains(string(b), "assertion") {
				t.Fatal("wrong token file")
			}
			st, _ := os.Stat(path)
			if st.Mode().Perm() != 0400 {
				t.Fatal("token file must be owner read only")
			}
		})
	}
}

// IAM drops a scope the application does not declare rather than refusing the
// request. A token missing one, or missing all of them (which a forge reads as an
// unscoped token, wider than read-only), is refused and never written.
func TestWorkloadTokenRejectsAScopeIAMDidNotGrant(t *testing.T) {
	for name, granted := range map[string]string{
		"none":   "",
		"narrow": "read:repository",
		"other":  "openid write:repository",
	} {
		t.Run(name, func(t *testing.T) {
			var asked url.Values
			stand(t, grants(t, 3600, granted, &asked), noKMS(t))
			path := t.TempDir() + "/token"
			err := Run(t.Context(), []string{"token", "--out", path, "--scope", buildScope, "--resource", forge})
			if !errors.Is(err, ErrScope) {
				t.Fatalf("err = %v, want ErrScope", err)
			}
			if _, e := os.Stat(path); !os.IsNotExist(e) {
				t.Fatal("an under-granted token reached a file")
			}
		})
	}
}

func TestWorkloadTokenRequiresScopeAndResourceAndRejectsUnknownFlags(t *testing.T) {
	var asked url.Values
	stand(t, grants(t, 3600, buildScope, &asked), noKMS(t))
	for name, args := range map[string][]string{
		"no scope":            {"token", "--out", "OUT"},
		"blank scope":         {"token", "--out", "OUT", "--scope", "  "},
		"unknown flag":        {"token", "--out", "OUT", "--scope", buildScope, "--role", "reader"},
		"cleartext resource":  {"token", "--out", "OUT", "--scope", buildScope, "--resource", "http://git.hanzo.ai"},
		"resource with path":  {"token", "--out", "OUT", "--scope", buildScope, "--resource", forge + "/hanzoai/cloud"},
		"bare host resource":  {"token", "--out", "OUT", "--scope", buildScope, "--resource", "git.hanzo.ai"},
		"no resource":         {"token", "--out", "OUT", "--scope", buildScope},
		"empty resource":      {"token", "--out", "OUT", "--scope", buildScope, "--resource", ""},
		"empty docker-config": {"token", "--out", "OUT", "--scope", buildScope, "--resource", forge, "--docker-config", ""},
		"url docker-config":   {"token", "--out", "OUT", "--scope", buildScope, "--resource", forge, "--docker-config", "https://oci.hanzo.ai"},
		"path docker-config":  {"token", "--out", "OUT", "--scope", buildScope, "--resource", forge, "--docker-config", "oci.hanzo.ai/hanzoai"},
	} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir() + "/token"
			for i, a := range args {
				if a == "OUT" {
					args[i] = path
				}
			}
			if err := Run(t.Context(), args); err == nil {
				t.Fatal("refused invocation succeeded")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("token file must not be written when the invocation is refused")
			}
		})
	}
	if asked != nil {
		t.Fatal("a refused invocation reached IAM")
	}
}

func TestWorkloadTokenDockerConfigWritesBasicAuthJSON(t *testing.T) {
	var asked url.Values
	stand(t, grants(t, 3600, "write:package", &asked), noKMS(t))
	path := t.TempDir() + "/config.json"
	err := Run(t.Context(), []string{"token", "--out", path, "--scope", "write:package", "--resource", forge, "--docker-config", "oci.hanzo.ai"})
	if err != nil {
		t.Fatal(err)
	}
	if asked.Get("scope") != "write:package" || asked.Get("resource") != forge {
		t.Fatalf("asked scope %q resource %q, want write:package for %q", asked.Get("scope"), asked.Get("resource"), forge)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "assertion") {
		t.Fatal("docker config leaked workload assertion")
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("invalid docker config json %q: %v", raw, err)
	}
	entry, ok := cfg.Auths["oci.hanzo.ai"]
	if !ok || len(cfg.Auths) != 1 {
		t.Fatalf("auths = %+v, want single oci.hanzo.ai entry", cfg.Auths)
	}
	decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
	if err != nil || string(decoded) != "hanzo:eyNative.e30.signature" {
		t.Fatalf("decoded auth = %q (err=%v), want hanzo:eyNative.e30.signature", decoded, err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0400 {
		t.Fatalf("docker config mode = %o, want 0400", st.Mode().Perm())
	}
}
