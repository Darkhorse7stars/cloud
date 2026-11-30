package social

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/secret"
	luxlog "github.com/luxfi/log"
	"github.com/zap-proto/zip"
)

var errOrgKMSDenied = errors.New("kms: org admission denied")

// orgScopedKMS simulates KMS tenant admission: every call MUST carry the org
// whose namespace is being accessed via cloud.Who(ctx).Org (failing closed on
// context.Background() just like production KMSPeer).
type orgScopedKMS struct {
	mu   sync.Mutex
	vals map[string][]byte
}

func (k *orgScopedKMS) checkOrg(ctx context.Context, ref string) error {
	org := cloud.Who(ctx).Org
	if org == "" {
		return errOrgKMSDenied
	}
	if !strings.Contains(ref, "/"+org+"/") && !strings.HasPrefix(ref, org+"/") {
		return errOrgKMSDenied
	}
	return nil
}

func (k *orgScopedKMS) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	if err := k.checkOrg(ctx, ref); err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.vals[ref]
	if !ok {
		return nil, secret.ErrNone
	}
	return append([]byte(nil), v...), nil
}

func (k *orgScopedKMS) PutSecret(ctx context.Context, ref string, value []byte) error {
	if err := k.checkOrg(ctx, ref); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.vals == nil {
		k.vals = map[string][]byte{}
	}
	k.vals[ref] = append([]byte(nil), value...)
	return nil
}

func (k *orgScopedKMS) DeleteSecret(ctx context.Context, ref string) error {
	if err := k.checkOrg(ctx, ref); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.vals, ref)
	return nil
}

func (k *orgScopedKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, secret.ErrNone
}

func TestSocialProvidersReflectOrgSealedMetaCredentials(t *testing.T) {
	_ = Shutdown() // reset process-global state between tests
	t.Setenv("FACEBOOK_CLIENT_ID", "")
	t.Setenv("FACEBOOK_CLIENT_SECRET", "")
	t.Setenv("FACEBOOK_APP_ID", "")
	t.Setenv("FACEBOOK_APP_SECRET", "")
	t.Setenv("INSTAGRAM_CLIENT_ID", "")
	t.Setenv("INSTAGRAM_CLIENT_SECRET", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	kmsStore := &orgScopedKMS{}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{KMS: kmsStore}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	do := func(method, path, org, body string) (int, []byte) {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("X-Org-Id", org)
		r.Header.Set("X-User-Id", "u-"+org)
		resp, err := app.Test(r, zip.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out json.RawMessage
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Before sealing: facebook & instagram report credentialsConfigured=false
	code, raw := do(http.MethodGet, "/v1/social/providers", "carbondistrict", "")
	if code != http.StatusOK {
		t.Fatalf("GET providers = %d %s", code, raw)
	}
	var before socialProviders
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatalf("decode before: %v", err)
	}
	byProv := func(list []socialProvider) map[string]socialProvider {
		m := map[string]socialProvider{}
		for _, p := range list {
			m[p.Provider] = p
		}
		return m
	}
	if m := byProv(before.Data); m["facebook"].CredentialsConfigured || m["instagram"].CredentialsConfigured {
		t.Fatalf("expected unconfigured before sealing, got fb=%+v ig=%+v", m["facebook"], m["instagram"])
	}

	// Seal org's Meta Facebook app via PUT /v1/social/credentials
	code, raw = do(http.MethodPut, "/v1/social/credentials", "carbondistrict", `{"apps":[{"provider":"facebook","clientId":"1234567890","clientSecret":"fb_secret_val"}]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT credentials = %d %s", code, raw)
	}

	// After sealing: BOTH facebook AND instagram flip credentialsConfigured=true for carbondistrict
	code, raw = do(http.MethodGet, "/v1/social/providers", "carbondistrict", "")
	if code != http.StatusOK {
		t.Fatalf("GET providers after = %d %s", code, raw)
	}
	var after socialProviders
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	m := byProv(after.Data)
	if !m["facebook"].CredentialsConfigured || len(m["facebook"].MissingCredentials) != 0 {
		t.Fatalf("facebook should be configured after org seal: %+v", m["facebook"])
	}
	if !m["instagram"].CredentialsConfigured || len(m["instagram"].MissingCredentials) != 0 {
		t.Fatalf("instagram should inherit org-sealed facebook Meta app: %+v", m["instagram"])
	}

	// Tenant isolation: another org still sees credentialsConfigured=false
	code, raw = do(http.MethodGet, "/v1/social/providers", "otherorg", "")
	if code != http.StatusOK {
		t.Fatalf("GET providers otherorg = %d %s", code, raw)
	}
	var other socialProviders
	_ = json.Unmarshal(raw, &other)
	om := byProv(other.Data)
	if om["facebook"].CredentialsConfigured || om["instagram"].CredentialsConfigured {
		t.Fatalf("otherorg must not see carbondistrict's sealed Meta app: fb=%+v ig=%+v", om["facebook"], om["instagram"])
	}
}
