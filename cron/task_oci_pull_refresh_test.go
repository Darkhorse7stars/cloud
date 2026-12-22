// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	luxlog "lux.network/log"
)

func seedPullRefreshCluster(t *testing.T, tokenToReturn string) *fake.Clientset {
	t.Helper()
	ghcrDoc := `{"auths":{"ghcr.io":{"username":"bot","password":"ghp_old","auth":"Ym90OmdocF9vbGQ="},"oci.hanzo.ai":{"username":"hanzo","password":"expired","auth":"aGFuem86ZXhwaXJlZA=="}}}`
	objs := make([]runtime.Object, 0, len(defaultOCIPullTargets))
	for _, tgt := range defaultOCIPullTargets {
		ns, name, _ := strings.Cut(tgt, ":")
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{".dockerconfigjson": []byte(ghcrDoc)},
		})
	}
	cs := fake.NewClientset(objs...)
	cs.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, &authenticationv1.TokenRequest{
			Status: authenticationv1.TokenRequestStatus{Token: tokenToReturn},
		}, nil
	})
	return cs
}

func TestOCIPullRefreshPatchesAllSecretsAndPreservesGHCR(t *testing.T) {
	const saJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6aGFuem8tYnVpbGQ6aGFuem8tcHVzaGVyIn0.sig1"
	const iamJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJoYW56by1wdXNoZXIiLCJzY29wZSI6InJlYWQ6cGFja2FnZSJ9.sig2"

	var gotGrant, gotScope, gotResource, gotAssertion string
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotGrant = r.FormValue("grant_type")
		gotScope = r.FormValue("scope")
		gotResource = r.FormValue("resource")
		gotAssertion = r.FormValue("assertion")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + iamJWT + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer iamSrv.Close()

	var forgeUser, forgePass string
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forgeUser, forgePass, _ = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"registry-tok"}`))
	}))
	defer forgeSrv.Close()

	cs := seedPullRefreshCluster(t, saJWT)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:        iamSrv.URL,
		ForgeTokenURL: forgeSrv.URL,
	})
	summary, err := runOCIPullRefresh(context.Background(), params)
	if err != nil {
		t.Fatalf("runOCIPullRefresh: %v", err)
	}
	if !strings.Contains(summary, "refreshed 6 secrets") || !strings.Contains(summary, "preserved ghcr.io on 6/6") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if gotGrant != "urn:ietf:params:oauth:grant-type:jwt-bearer" || gotScope != "read:package" || gotResource != "https://factory.hanzo.ai" || gotAssertion != saJWT {
		t.Fatalf("IAM form mismatch: grant=%q scope=%q resource=%q", gotGrant, gotScope, gotResource)
	}
	if forgeUser != "hanzo" || forgePass != iamJWT {
		t.Fatalf("Forge BasicAuth mismatch: user=%q", forgeUser)
	}

	// Verify every target Secret has the new oci.hanzo.ai JWT AND preserved ghcr.io.
	for _, tgt := range defaultOCIPullTargets {
		ns, name, _ := strings.Cut(tgt, ":")
		sec, err := cs.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get %s/%s: %v", ns, name, err)
		}
		var doc struct {
			Auths map[string]dockerAuthEntry `json:"auths"`
		}
		if err := json.Unmarshal(sec.Data[".dockerconfigjson"], &doc); err != nil {
			t.Fatalf("decode %s/%s .dockerconfigjson: %v", ns, name, err)
		}
		if doc.Auths["oci.hanzo.ai"].Password != iamJWT {
			t.Errorf("%s/%s: oci.hanzo.ai password not updated", ns, name)
		}
		if doc.Auths["ghcr.io"].Password != "ghp_old" {
			t.Errorf("%s/%s: ghcr.io credential was not preserved", ns, name)
		}
	}
}

func TestOCIPullRefreshFailsClosedOnForgeReject(t *testing.T) {
	const saJWT = "a.b.c"
	const iamJWT = "x.y.z"

	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"` + iamJWT + `"}`))
	}))
	defer iamSrv.Close()

	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer forgeSrv.Close()

	cs := seedPullRefreshCluster(t, saJWT)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:        iamSrv.URL,
		ForgeTokenURL: forgeSrv.URL,
	})
	if _, err := runOCIPullRefresh(context.Background(), params); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 fail-closed error, got %v", err)
	}

	// Ensure zero secrets were mutated when Forge rejected pre-flight.
	sec, err := cs.CoreV1().Secrets("hanzo").Get(context.Background(), "ghcr-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get hanzo/ghcr-secret: %v", err)
	}
	if strings.Contains(string(sec.Data[".dockerconfigjson"]), iamJWT) {
		t.Fatal("secret was patched despite Forge pre-flight rejection")
	}
}
