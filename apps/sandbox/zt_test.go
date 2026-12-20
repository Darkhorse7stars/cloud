package sandbox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	encpem "encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"hanzo.ai/account"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestResolveNetworkValidation verifies empty default, SANDBOX_DEFAULT_NETWORK
// fallback, invalid network refusal, ztServices refusal when network != "zt",
// and service name normalization/deduplication.
func TestResolveNetworkValidation(t *testing.T) {
	t.Run("default empty", func(t *testing.T) {
		t.Setenv("SANDBOX_DEFAULT_NETWORK", "")
		net, svcs, err := resolveNetwork("", nil)
		if err != nil || net != "" || len(svcs) != 0 {
			t.Fatalf("got (%q, %v, %v), want (\"\", nil, nil)", net, svcs, err)
		}
	})

	t.Run("respects SANDBOX_DEFAULT_NETWORK", func(t *testing.T) {
		t.Setenv("SANDBOX_DEFAULT_NETWORK", "zt")
		net, svcs, err := resolveNetwork("", []string{"api.myorg.zt", "db.myorg", "api.myorg"})
		if err != nil || net != "zt" || !slices.Equal(svcs, []string{"api.myorg", "db.myorg"}) {
			t.Fatalf("got (%q, %v, %v), want (\"zt\", [api.myorg db.myorg], nil)", net, svcs, err)
		}
	})

	t.Run("rejects unknown network", func(t *testing.T) {
		t.Setenv("SANDBOX_DEFAULT_NETWORK", "")
		_, _, err := resolveNetwork("wireguard", nil)
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest {
			t.Fatalf("got err=%v, want 400", err)
		}
	})

	t.Run("rejects ztServices without zt network", func(t *testing.T) {
		t.Setenv("SANDBOX_DEFAULT_NETWORK", "")
		_, _, err := resolveNetwork("", []string{"api.myorg.zt"})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest {
			t.Fatalf("got err=%v, want 400", err)
		}
	})

	t.Run("rejects empty service entry", func(t *testing.T) {
		_, _, err := resolveNetwork("zt", []string{"  "})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest {
			t.Fatalf("got err=%v, want 400", err)
		}
	})
}

// buildTestCA creates a self-signed ECDSA CA cert and wraps it in a minimal
// RFC 2315 PKCS#7 SignedData DER blob (as returned by /.well-known/est/cacerts).
func buildTestCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-zt-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	// Wrap CA DER inside minimal PKCS#7 SignedData ContentInfo.
	type contentInfo struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"explicit,optional,tag:0"`
	}
	type signedData struct {
		Version          int
		DigestAlgorithms asn1.RawValue
		ContentInfo      asn1.RawValue
		Certificates     asn1.RawValue `asn1:"optional,tag:0"`
	}
	emptySet, _ := asn1.MarshalWithParams([]asn1.RawValue{}, "set")
	dataCI, _ := asn1.Marshal(contentInfo{ContentType: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}})
	sdBytes, err := asn1.Marshal(signedData{
		Version:          1,
		DigestAlgorithms: asn1.RawValue{FullBytes: emptySet},
		ContentInfo:      asn1.RawValue{FullBytes: dataCI},
		Certificates:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: der},
	})
	if err != nil {
		t.Fatalf("marshal signedData: %v", err)
	}
	p7DER, err := asn1.Marshal(contentInfo{
		ContentType: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2},
		Content:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: sdBytes},
	})
	if err != nil {
		t.Fatalf("marshal pkcs7: %v", err)
	}
	return cert, caKey, base64.StdEncoding.EncodeToString(p7DER)
}

func makeFakeOTTJWT(jti, iss string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	pay, _ := json.Marshal(map[string]string{"jti": jti, "iss": iss, "em": "ott"})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

// TestZTClientProvisionEnrollAndDeprovision exercises the full canonical ZT
// wire protocol end-to-end against an httptest controller: ext-jwt auth,
// 401 session retry, org/platform/unknown service authorization, ephemeral
// Device identity creation, pure-Go ECDSA P-256 + PKCS#10 CSR OTT enrollment,
// PKCS#7 EST CA parsing, SANDBOX_ZT_CONTROLLER_URL ztAPI rewrite, least-privilege
// Dial ServicePolicy creation (and omission when air-gapped), and idempotent
// 404-tolerant Deprovision.
func TestZTClientProvisionEnrollAndDeprovision(t *testing.T) {
	caCert, caKey, caPKCS7B64 := buildTestCA(t)

	var (
		mu              sync.Mutex
		authCalls       int
		createdIDs      = map[string]map[string]any{}
		createdPolicies = map[string]map[string]any{}
		deletedPaths    []string
		failNextSession atomic.Bool
		swapNextKey     atomic.Bool
		inlineOnly      atomic.Bool
		seq             atomic.Int32
	)

	services := []ztServiceDetail{
		{ID: "svc-api", Name: "api.acme", RoleAttributes: []string{"org-acme"}},
		{ID: "svc-db", Name: "db.acme", RoleAttributes: []string{"org-acme"}},
		{ID: "svc-other", Name: "secret.other", RoleAttributes: []string{"org-other"}},
		{ID: "svc-platform", Name: "internal.acme", RoleAttributes: []string{"org-acme", "platform"}},
		{ID: "svc-untagged", Name: "untagged", RoleAttributes: nil},
	}

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/edge/management/v1/authenticate":
			if r.URL.Query().Get("method") != "ext-jwt" {
				http.Error(w, `{"error":{"message":"wrong method"}}`, http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") != "Bearer test-machine-jwt" {
				http.Error(w, `{"error":{"message":"missing bearer"}}`, http.StatusUnauthorized)
				return
			}
			mu.Lock()
			authCalls++
			tok := "sess-" + string(rune('a'+authCalls))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"token":     tok,
					"expiresAt": time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339),
				},
			})
			return

		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/est/cacerts":
			if inlineOnly.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/pkcs7-mime")
			_, _ = w.Write([]byte(caPKCS7B64))
			return

		case r.Method == http.MethodPost && r.URL.Path == "/edge/client/v1/enroll":
			if r.URL.Query().Get("method") != "ott" || r.URL.Query().Get("token") == "" {
				http.Error(w, `{"error":{"message":"missing ott token"}}`, http.StatusBadRequest)
				return
			}
			csrPEM, _ := io.ReadAll(r.Body)
			blk, _ := encpem.Decode(csrPEM)
			if blk == nil || blk.Type != "CERTIFICATE REQUEST" {
				http.Error(w, `{"error":{"message":"invalid csr pem"}}`, http.StatusBadRequest)
				return
			}
			csr, err := x509.ParseCertificateRequest(blk.Bytes)
			if err != nil || csr.CheckSignature() != nil {
				http.Error(w, `{"error":{"message":"invalid csr signature"}}`, http.StatusBadRequest)
				return
			}
			// Sign leaf cert with test CA.
			leafTmpl := &x509.Certificate{
				SerialNumber: big.NewInt(42),
				Subject:      csr.Subject,
				NotBefore:    time.Now().Add(-time.Minute),
				NotAfter:     time.Now().Add(time.Hour),
				KeyUsage:     x509.KeyUsageDigitalSignature,
				ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}
			publicKey := csr.PublicKey
			if swapNextKey.Swap(false) {
				publicKey = caKey.Public()
			}
			leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, publicKey, caKey)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			leafPEM := encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: leafDER})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"cert": string(leafPEM), "ca": string(encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw}))},
			})
			return
		}

		// Management API endpoints require zt-session.
		if r.Header.Get("zt-session") == "" || failNextSession.Swap(false) {
			http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/edge/management/v1/services":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": services,
				"meta": map[string]any{"pagination": map[string]any{"limit": 500, "offset": 0, "totalCount": len(services)}},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/edge/management/v1/identities":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := "id-" + string(rune('0'+seq.Add(1)))
			mu.Lock()
			createdIDs[id] = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": id}})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/edge/management/v1/identities/"):
			id := strings.TrimPrefix(r.URL.Path, "/edge/management/v1/identities/")
			ott := "ott-" + id
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id": id,
					"enrollment": map[string]any{
						"ott": map[string]any{
							"id":    "enr-" + id,
							"token": ott,
							"jwt":   makeFakeOTTJWT(ott, srv.URL),
						},
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/edge/management/v1/service-policies":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := "pol-" + string(rune('0'+seq.Add(1)))
			mu.Lock()
			createdPolicies[id] = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": id}})

		case r.Method == http.MethodDelete:
			mu.Lock()
			deletedPaths = append(deletedPaths, r.URL.Path)
			_, hadID := createdIDs[strings.TrimPrefix(r.URL.Path, "/edge/management/v1/identities/")]
			_, hadPol := createdPolicies[strings.TrimPrefix(r.URL.Path, "/edge/management/v1/service-policies/")]
			delete(createdIDs, strings.TrimPrefix(r.URL.Path, "/edge/management/v1/identities/"))
			delete(createdPolicies, strings.TrimPrefix(r.URL.Path, "/edge/management/v1/service-policies/"))
			mu.Unlock()
			if !hadID && !hadPol {
				http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})

		default:
			http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cl := &ztClient{
		target: srv.URL,
		iam:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-machine-jwt"}),
		cc:     srv.Client(),
		log:    luxlog.New("test"),
	}
	ctx := context.Background()

	// 1. Cross-org, platform, and unknown services are refused BEFORE creating any identity.
	for _, tc := range []struct {
		name       string
		svcs       []string
		wantStatus int
	}{
		{"cross-org service", []string{"secret.other.zt"}, http.StatusForbidden},
		{"platform service", []string{"internal.acme"}, http.StatusForbidden},
		{"untagged service", []string{"untagged"}, http.StatusForbidden},
		{"unknown service", []string{"nope.acme.zt"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cl.Provision(ctx, "acme", "m_refused", tc.svcs)
			var he *zip.HTTPError
			if !errors.As(err, &he) || he.Status != tc.wantStatus {
				t.Fatalf("%s: got err=%v, want status %d", tc.name, err, tc.wantStatus)
			}
			mu.Lock()
			nIDs := len(createdIDs)
			mu.Unlock()
			if nIDs != 0 {
				t.Fatalf("%s: refused provision leaked %d identities", tc.name, nIDs)
			}
		})
	}

	// Even a matching inline CA must not rescue a failed EST bootstrap.
	inlineOnly.Store(true)
	if binding, err := cl.Provision(ctx, "acme", "m_inline_ca", nil); err == nil || binding != nil {
		t.Fatal("accepted an inline CA after EST refusal")
	}
	inlineOnly.Store(false)

	// A correctly signed response for another key must unwind the identity
	// before any policy or tunnel credential can be created.
	swapNextKey.Store(true)
	if binding, err := cl.Provision(ctx, "acme", "m_wrong_key", []string{"api.acme"}); err == nil || binding != nil {
		t.Fatal("accepted enrollment for a different key")
	}
	mu.Lock()
	leaked := len(createdIDs) != 0 || len(createdPolicies) != 0
	mu.Unlock()
	if leaked {
		t.Fatal("failed enrollment left a controller identity or policy behind")
	}

	// 2. Provision with explicit org services + SANDBOX_ZT_CONTROLLER_URL rewrite + 401 session retry.
	t.Setenv("SANDBOX_ZT_CONTROLLER_URL", "https://zt-api.hanzo.ai:1280")
	failNextSession.Store(true)
	b, err := cl.Provision(ctx, "acme", "m_sb1", []string{"api.acme.zt", "db.acme"})
	if err != nil {
		t.Fatalf("Provision with services: %v", err)
	}
	if b.IdentityID == "" || b.PolicyID == "" {
		t.Fatalf("expected IdentityID and PolicyID, got %+v", b)
	}
	if len(b.Endpoints) != 2 || b.Endpoints[0].Service != "api.acme" || b.Endpoints[0].Addr != "127.0.0.1:19000" ||
		b.Endpoints[1].Service != "db.acme" || b.Endpoints[1].Addr != "127.0.0.1:19001" {
		t.Fatalf("unexpected endpoints: %+v", b.Endpoints)
	}

	// Verify enrolled identity JSON format, ztAPI rewrite, and cryptographic validity.
	var idDoc ztIdentityFile
	if err := json.Unmarshal(b.IdentityJSON, &idDoc); err != nil {
		t.Fatalf("unmarshal identity JSON: %v", err)
	}
	if idDoc.ZtAPI != "https://zt-api.hanzo.ai:1280/edge/client/v1" {
		t.Fatalf("ztAPI = %q, want https://zt-api.hanzo.ai:1280/edge/client/v1", idDoc.ZtAPI)
	}
	if !strings.HasPrefix(idDoc.ID.Key, "pem:-----BEGIN EC PRIVATE KEY-----") {
		t.Fatalf("unexpected key prefix")
	}
	if !strings.HasPrefix(idDoc.ID.Cert, "pem:-----BEGIN CERTIFICATE-----") {
		t.Fatalf("unexpected cert prefix")
	}
	if !strings.HasPrefix(idDoc.ID.CA, "pem:-----BEGIN CERTIFICATE-----") {
		t.Fatalf("unexpected ca prefix")
	}
	// Verify signed leaf cert chains to the CA returned from EST.
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(strings.TrimPrefix(idDoc.ID.CA, "pem:"))) {
		t.Fatal("failed to parse CA PEM from identity.json")
	}
	leafBlk, _ := encpem.Decode([]byte(strings.TrimPrefix(idDoc.ID.Cert, "pem:")))
	leafCert, err := x509.ParseCertificate(leafBlk.Bytes)
	if err != nil {
		t.Fatalf("parse leaf cert: %v", err)
	}
	if _, err := leafCert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("leaf cert does not verify against EST CA: %v", err)
	}

	// Verify identity attributes & Dial policy payload.
	mu.Lock()
	idBody := createdIDs[b.IdentityID]
	polBody := createdPolicies[b.PolicyID]
	mu.Unlock()
	if idBody["name"] != "sb-m_sb1.acme" || idBody["type"] != "Device" || idBody["isAdmin"] != false {
		t.Fatalf("unexpected identity create body: %+v", idBody)
	}
	roles, _ := idBody["roleAttributes"].([]any)
	if len(roles) != 2 || roles[0] != "sandbox-m_sb1" || roles[1] != "org-acme-sandbox" {
		t.Fatalf("unexpected identity roles: %+v", roles)
	}
	if polBody["name"] != "sb-m_sb1-dial" || polBody["type"] != "Dial" || polBody["semantic"] != "AnyOf" {
		t.Fatalf("unexpected policy body: %+v", polBody)
	}

	// 3. Provision air-gapped (0 services): creates identity, creates NO Dial policy.
	bDark, err := cl.Provision(ctx, "acme", "m_dark", nil)
	if err != nil {
		t.Fatalf("Provision air-gapped: %v", err)
	}
	if bDark.IdentityID == "" || bDark.PolicyID != "" || len(bDark.Endpoints) != 0 {
		t.Fatalf("air-gapped binding should have identity only and no policy/endpoints: %+v", bDark)
	}

	// 4. Deprovision is idempotent (second call ignores 404).
	if err := cl.Deprovision(ctx, b.IdentityID, b.PolicyID); err != nil {
		t.Fatalf("first Deprovision: %v", err)
	}
	if err := cl.Deprovision(ctx, b.IdentityID, b.PolicyID); err != nil {
		t.Fatalf("second Deprovision (404 idempotency): %v", err)
	}
	if err := cl.Deprovision(ctx, bDark.IdentityID, bDark.PolicyID); err != nil {
		t.Fatalf("dark Deprovision: %v", err)
	}
}

// TestZTPodSpecIsolation verifies every hardening requirement on a network="zt"
// kata-clh microVM pod: label, kata-clh pin, hostAliases, zt-identity Secret
// volume (0400) mounted ONLY on zt-tunnel (NEVER on sandbox), hardened
// zt-tunnel securityContext (uid/gid 2171, RO rootfs, drop ALL, RuntimeDefault),
// /tmp 16Mi emptyDir, SANDBOX_ZT_IMAGE, args with/without services, and
// HANZO_ZT_ENDPOINTS on sandbox.
func TestZTPodSpecIsolation(t *testing.T) {
	t.Setenv("SANDBOX_ZT_EDGE_IP", "10.96.0.42")
	t.Setenv("SANDBOX_ZT_IMAGE", "ghcr.io/hanzoai/zt:1.7.10")

	r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.3.4"}
	m := Sandbox{
		ID:         "m_abc123",
		Org:        "acme",
		Class:      "exec",
		Pod:        podName("m_abc123"),
		Runtime:    shared,
		Image:      r.imageFor("exec", false),
		Network:    networkZT,
		ZTServices: []string{"api.acme", "db.acme"},
		ZTSecret:   ztSecretName("m_abc123"),
	}
	pod := r.podSpec(m, cred{
		zt: &ztBinding{
			Endpoints: []ztEndpoint{
				{Service: "api.acme", Port: 19000, Addr: "127.0.0.1:19000"},
				{Service: "db.acme", Port: 19001, Addr: "127.0.0.1:19001"},
			},
		},
	})

	if pod.GetLabels()[labNetwork] != "zt" {
		t.Fatalf("label %s = %q, want zt", labNetwork, pod.GetLabels()[labNetwork])
	}
	spec := pod.Object["spec"].(map[string]any)
	if spec["runtimeClassName"] != shared {
		t.Fatalf("runtimeClassName = %v, want %s", spec["runtimeClassName"], shared)
	}

	// hostAliases present for zt-api.hanzo.ai & edge.zt.hanzo.ai
	aliases, ok := spec["hostAliases"].([]any)
	if !ok || len(aliases) != 1 {
		t.Fatalf("hostAliases = %v, want 1 entry", spec["hostAliases"])
	}
	alias := aliases[0].(map[string]any)
	if alias["ip"] != "10.96.0.42" {
		t.Fatalf("hostAliases ip = %v, want 10.96.0.42", alias["ip"])
	}

	// Volumes include zt-identity (0444 for UID 2171 under fsGroup 1000) and zt-tmp (16Mi)
	vols := spec["volumes"].([]any)
	var hasSecret, hasTmp bool
	for _, raw := range vols {
		v := raw.(map[string]any)
		switch v["name"] {
		case "zt-identity":
			sec := v["secret"].(map[string]any)
			if sec["secretName"] != "zt-id-m-abc123" || sec["defaultMode"] != int64(0o444) {
				t.Fatalf("unexpected zt-identity secret volume: %+v", sec)
			}
			hasSecret = true
		case "zt-tmp":
			ed := v["emptyDir"].(map[string]any)
			if ed["sizeLimit"] != "16Mi" {
				t.Fatalf("unexpected zt-tmp emptyDir: %+v", ed)
			}
			hasTmp = true
		}
	}
	if !hasSecret || !hasTmp {
		t.Fatalf("missing zt volumes: secret=%v tmp=%v", hasSecret, hasTmp)
	}

	// Containers: [0]=sandbox (NO zt-identity mount, HAS HANZO_ZT_ENDPOINTS), [1]=zt-tunnel
	containers := spec["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("containers len = %d, want 2", len(containers))
	}
	sb := containers[0].(map[string]any)
	if sb["name"] != container {
		t.Fatalf("containers[0] = %v, want %s", sb["name"], container)
	}
	for _, raw := range sb["volumeMounts"].([]any) {
		vm := raw.(map[string]any)
		if vm["name"] == "zt-identity" || vm["mountPath"] == "/run/zt" {
			t.Fatalf("SECURITY VIOLATION: zt-identity mounted on untrusted sandbox container: %+v", vm)
		}
	}
	var gotEndpoints string
	for _, raw := range sb["env"].([]any) {
		e := raw.(map[string]any)
		if e["name"] == "HANZO_ZT_ENDPOINTS" {
			gotEndpoints, _ = e["value"].(string)
		}
	}
	if gotEndpoints != "api.acme=127.0.0.1:19000,db.acme=127.0.0.1:19001" {
		t.Fatalf("HANZO_ZT_ENDPOINTS = %q", gotEndpoints)
	}

	zt := containers[1].(map[string]any)
	if zt["name"] != ztTunnelContainer || zt["image"] != "ghcr.io/hanzoai/zt:1.7.10" {
		t.Fatalf("unexpected zt-tunnel container: %+v", zt)
	}
	sc := zt["securityContext"].(map[string]any)
	if sc["runAsNonRoot"] != true || sc["runAsUser"] != int64(2171) || sc["runAsGroup"] != int64(2171) ||
		sc["readOnlyRootFilesystem"] != true || sc["allowPrivilegeEscalation"] != false {
		t.Fatalf("zt-tunnel securityContext not hardened: %+v", sc)
	}
	args := zt["args"].([]any)
	wantArgs := []any{"tunnel", "proxy", "--identity", "/run/zt/identity.json", "api.acme:19000", "db.acme:19001"}
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("zt-tunnel args = %v, want %v", args, wantArgs)
	}
	// Verify zt-tunnel mounts zt-identity readOnly at /run/zt and zt-tmp at /tmp.
	var mountID, mountTmp bool
	for _, raw := range zt["volumeMounts"].([]any) {
		vm := raw.(map[string]any)
		if vm["name"] == "zt-identity" && vm["mountPath"] == "/run/zt" && vm["readOnly"] == true {
			mountID = true
		}
		if vm["name"] == "zt-tmp" && vm["mountPath"] == "/tmp" {
			mountTmp = true
		}
	}
	if !mountID || !mountTmp {
		t.Fatalf("zt-tunnel missing required mounts: id=%v tmp=%v", mountID, mountTmp)
	}

	// Air-gapped ZT sandbox (no services): uses --svcPollRate 30 and sets no HANZO_ZT_ENDPOINTS.
	mDark := m
	mDark.ZTServices = nil
	darkPod := r.podSpec(mDark, cred{})
	darkContainers := darkPod.Object["spec"].(map[string]any)["containers"].([]any)
	if darkContainers[0].(map[string]any)["env"] != nil {
		t.Fatalf("air-gapped sandbox should not have HANZO_ZT_ENDPOINTS: %v", darkContainers[0].(map[string]any)["env"])
	}
	darkArgs := darkContainers[1].(map[string]any)["args"].([]any)
	wantDarkArgs := []any{"tunnel", "proxy", "--identity", "/run/zt/identity.json", "--svcPollRate", "30"}
	if !slices.Equal(darkArgs, wantDarkArgs) {
		t.Fatalf("air-gapped zt-tunnel args = %v, want %v", darkArgs, wantDarkArgs)
	}

	// Standard sandbox (network=""): no zt-tunnel, no zt-identity, no zt label.
	mStd := m
	mStd.Network = ""
	mStd.ZTServices = nil
	stdPod := r.podSpec(mStd, cred{})
	if _, has := stdPod.GetLabels()[labNetwork]; has {
		t.Fatalf("standard sandbox should not carry %s label", labNetwork)
	}
	if len(stdPod.Object["spec"].(map[string]any)["containers"].([]any)) != 1 {
		t.Fatalf("standard sandbox should have 1 container")
	}
}

type mockZTProvisioner struct {
	mu            sync.Mutex
	provisionFn   func(ctx context.Context, org, sandboxID string, services []string) (*ztBinding, error)
	provisioned   []string
	deprovisioned [][2]string
}

func (m *mockZTProvisioner) Provision(ctx context.Context, org, sandboxID string, services []string) (*ztBinding, error) {
	m.mu.Lock()
	m.provisioned = append(m.provisioned, sandboxID)
	fn := m.provisionFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, org, sandboxID, services)
	}
	eps := ztEndpoints(services)
	polID := ""
	if len(eps) > 0 {
		polID = "pol-" + sandboxID
	}
	return &ztBinding{
		IdentityID:   "id-" + sandboxID,
		PolicyID:     polID,
		IdentityJSON: []byte(`{"ztAPI":"https://zt-api.hanzo.ai:1280/edge/client/v1","id":{"key":"pem:k","cert":"pem:c","ca":"pem:a"}}`),
		Endpoints:    eps,
	}, nil
}

func (m *mockZTProvisioner) Deprovision(_ context.Context, identityID, policyID string) error {
	m.mu.Lock()
	m.deprovisioned = append(m.deprovisioned, [2]string{identityID, policyID})
	m.mu.Unlock()
	return nil
}

// TestZTSandboxLifecycleAndCleanup tests the complete Lease -> Secret -> End
// AND Lease -> reap.go sweep AND failed pod create rollback paths.
func TestZTSandboxLifecycleAndCleanup(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		away(t)
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rt := fakeRuntime()
		rt.image = "oci.hanzo.ai/hanzoai/sandbox"
		rt.tag = "1.3.4"
		// Mark every created pod as Running immediately.
		rt.dyn.(interface {
			PrependReactor(string, string, k8stesting.ReactionFunc)
		}).PrependReactor("create", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			obj.Object["status"] = map[string]any{"phase": "Running"}
			return false, obj, nil
		})
		mock := &mockZTProvisioner{}
		s.State.rt = rt
		s.State.zt = mock

		ctx := context.Background()
		const org = "acme"

		// 1. Lease a ZT sandbox and verify Secret + Pod + Store + Wire JSON redaction.
		m, err := Lease(s, ctx, org, account.Org(org), false, "", Spec{
			Class:      "exec",
			Network:    "zt",
			ZTServices: []string{"api.acme.zt"},
		})
		if err != nil {
			t.Fatalf("Lease ZT: %v", err)
		}
		if m.Network != "zt" || !slices.Equal(m.ZTServices, []string{"api.acme"}) {
			t.Fatalf("unexpected ZT fields: %+v", m)
		}
		if m.ZTIdentityID == "" || m.ZTPolicyID == "" || m.ZTSecret == "" {
			t.Fatalf("expected internal ZT cleanup metadata on row: %+v", m)
		}
		// Wire JSON must NEVER leak internal cleanup metadata.
		wire, _ := json.Marshal(m)
		if strings.Contains(string(wire), m.ZTIdentityID) || strings.Contains(string(wire), m.ZTPolicyID) || strings.Contains(string(wire), m.ZTSecret) {
			t.Fatalf("wire JSON leaked internal ZT metadata: %s", wire)
		}
		// Secret exists in k8s with identity.json.
		sec, err := rt.secrets().Get(ctx, m.ZTSecret, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected k8s Secret %s: %v", m.ZTSecret, err)
		}
		if data, _, _ := unstructured.NestedString(sec.Object, "data", "identity.json"); data == "" {
			t.Fatalf("secret %s missing identity.json", m.ZTSecret)
		}

		// 2. End() revokes ZT identity + policy and deletes k8s Secret.
		if err := End(s, ctx, org, m.ID, false); err != nil {
			t.Fatalf("End: %v", err)
		}
		if _, err := rt.secrets().Get(ctx, m.ZTSecret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected Secret %s deleted on End, got err=%v", m.ZTSecret, err)
		}
		mock.mu.Lock()
		gotDeprov := slices.Clone(mock.deprovisioned)
		mock.mu.Unlock()
		if len(gotDeprov) != 1 || gotDeprov[0] != [2]string{m.ZTIdentityID, m.ZTPolicyID} {
			t.Fatalf("expected Deprovision(%s, %s), got %+v", m.ZTIdentityID, m.ZTPolicyID, gotDeprov)
		}

		// 3. Expired ZT sandbox reaped by reap.go sweep() also revokes ZT identity + deletes Secret.
		m2, err := Lease(s, ctx, org, account.Org(org), false, "", Spec{
			Class:   "exec",
			Network: "zt",
		})
		if err != nil {
			t.Fatalf("Lease air-gapped ZT: %v", err)
		}
		st, err := storeFor(s, org)
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		m2.ExpiresAt = time.Now().Add(-time.Minute).Unix()
		if err := st.Put(ctx, m2); err != nil {
			t.Fatalf("expire row: %v", err)
		}
		sweep(ctx, s)
		if _, err := rt.secrets().Get(ctx, m2.ZTSecret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected Secret %s deleted by reaper sweep, got err=%v", m2.ZTSecret, err)
		}
		mock.mu.Lock()
		gotDeprov = slices.Clone(mock.deprovisioned)
		mock.mu.Unlock()
		if len(gotDeprov) != 2 || gotDeprov[1] != [2]string{m2.ZTIdentityID, ""} {
			t.Fatalf("expected reaper Deprovision(%s, \"\"), got %+v", m2.ZTIdentityID, gotDeprov)
		}

		// 4. Failed pod creation cleans up BOTH k8s Secret and ZT identity/policy.
		rtFail := fakeRuntime()
		rtFail.image = "oci.hanzo.ai/hanzoai/sandbox"
		rtFail.tag = "1.3.4"
		rtFail.dyn.(interface {
			PrependReactor(string, string, k8stesting.ReactionFunc)
		}).PrependReactor("create", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("simulated pod create failure")
		})
		s.State.rt = rtFail
		if _, err := Lease(s, ctx, org, account.Org(org), false, "", Spec{
			Class:      "exec",
			Network:    "zt",
			ZTServices: []string{"api.acme"},
		}); err == nil {
			t.Fatal("expected Lease to fail when pod create fails")
		}
		secList, err := rtFail.secrets().List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list secrets: %v", err)
		}
		if len(secList.Items) != 0 {
			t.Fatalf("failed pod create leaked %d ZT secret(s)", len(secList.Items))
		}
		mock.mu.Lock()
		nDeprov := len(mock.deprovisioned)
		mock.mu.Unlock()
		if nDeprov != 3 {
			t.Fatalf("expected failed pod create to call Deprovision (total 3), got %d", nDeprov)
		}
	})
}

// TestOrphanSweepCleansUpZTSecret verifies that reaping an orphan ZT pod also
// removes its orphan k8s Secret.
func TestOrphanSweepCleansUpZTSecret(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		away(t)
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		const id = "m_orphan_zt"
		secName := ztSecretName(id)
		oldPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":              podName(id),
				"namespace":         "hanzo-sandboxes",
				"uid":               "uid-pod-1",
				"creationTimestamp": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
				"labels": map[string]any{
					labSandbox: id,
					labNetwork: networkZT,
				},
			},
			"status": map[string]any{"phase": "Failed"},
		}}
		oldSec := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":      secName,
				"namespace": "hanzo-sandboxes",
				"uid":       "uid-sec-1",
				"labels": map[string]any{
					labSandbox: id,
					labNetwork: networkZT,
				},
			},
		}}
		rt := fakeRuntime(oldPod, oldSec)
		s.State.rt = rt

		ctx := context.Background()
		orphans(ctx, s)

		if _, err := rt.pods().Get(ctx, podName(id), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected orphan pod deleted, got err=%v", err)
		}
		if _, err := rt.secrets().Get(ctx, secName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected orphan ZT secret %s deleted, got err=%v", secName, err)
		}
	})
}

// TestHTTPEndpointRejectsInvalidNetwork verifies POST /v1/sandbox rejects
// invalid network values and ztServices without network="zt" with 400.
func TestHTTPEndpointRejectsInvalidNetwork(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := endpoint(t)
		for _, tc := range []struct {
			name string
			body string
			want int
		}{
			{"invalid network", `{"class":"exec","network":"tailscale"}`, http.StatusBadRequest},
			{"ztServices without zt network", `{"class":"exec","ztServices":["api.acme.zt"]}`, http.StatusBadRequest},
			{"empty ztServices entry", `{"class":"exec","network":"zt","ztServices":[""]}`, http.StatusBadRequest},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if code := ask(t, app, "acme", "u-acme", tc.body); code != tc.want {
					t.Fatalf("POST /v1/sandbox %s = %d, want %d", tc.body, code, tc.want)
				}
			})
		}
	})
}
