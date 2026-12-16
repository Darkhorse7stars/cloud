package sandbox

// zt.go — native Hanzo Zero Trust (hanzozt) networking isolation for kata-clh
// microVM sandboxes.
//
// A sandbox leased with network="zt" runs as a dark microVM: the untrusted
// sandbox container gets no ZT credentials and no direct cluster/internet path
// beyond what the pod's hardened zt-tunnel sidecar mediates over loopback.
//
// AUTH & WIRE CONTRACT (one rule, shared with apps/network/client.go):
//   - Base URL: cloud.ZTBase()
//   - Login:    POST /edge/management/v1/authenticate?method=ext-jwt with
//               iam.Machine() bearer token; session rides in `zt-session`
//   - Enroll:   POST /edge/client/v1/enroll?method=ott&token=<jti> with an
//               in-memory ECDSA P-256 keypair and PKCS#10 CSR (pure Go stdlib,
//               no external Ziti SDK bloat)
//   - Tenancy:  every requested service must exist on the controller, carry
//               "org-<org>", and never carry "platform". Ephemeral identities
//               receive "org-<org>-sandbox" (never "org-<org>") so a sandbox
//               has zero implicit dial rights outside its explicit Dial policy.

import (
	"bytes"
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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	luxlog "github.com/luxfi/log"
	"golang.org/x/oauth2"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
	sdktext "hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

const (
	// networkZT selects native Hanzo Zero Trust microVM isolation.
	networkZT = "zt"

	// labNetwork labels sandbox pods and secrets that run under ZT isolation.
	labNetwork = "hanzo.ai/sandbox-network"

	// ztTunnelContainer is the hardened sidecar container name inside ZT pods.
	ztTunnelContainer = "zt-tunnel"

	// defaultZTImage is the pinned Hanzo Zero Trust tunneler image when
	// SANDBOX_ZT_IMAGE is unset.
	defaultZTImage = "ghcr.io/hanzoai/zt:1.7.10"

	// ztTunnelUID / ztTunnelGID pin the zt-tunnel sidecar to a dedicated
	// non-root UID/GID distinct from the untrusted sandbox container (1000).
	ztTunnelUID int64 = 2171
	ztTunnelGID int64 = 2171

	// ztBasePort is the first loopback port bound by zt-tunnel for authorized
	// services (127.0.0.1:19000, 19001, ...).
	ztBasePort = 19000

	// Management and Client REST API roots on the hanzozt controller.
	ztMgmtBase      = "/edge/management/v1"
	ztClientBase    = "/edge/client/v1"
	ztSessionHeader = "zt-session"
	ztMaxBody       = 8 << 20
	ztPerPage       = 500
	ztMaxPages      = 40
	ztTokenSkew     = 30 * time.Second
	ztDNSSuffix     = ".zt"
	ztPlatformRole  = "platform"
	ztOrgRolePrefix = "org-"
)

// ztEndpoint maps one authorized ZT service to its loopback proxy endpoint
// inside the microVM pod.
type ztEndpoint struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
	Addr    string `json:"addr"`
}

// ztBinding is the ephemeral ZT identity, optional Dial policy, enrolled
// identity JSON, and loopback endpoint map minted for one ZT sandbox lease.
// IdentityJSON holds the private key in memory only — it is written into the
// per-sandbox Kubernetes Secret and never persisted to the sandbox store.
type ztBinding struct {
	IdentityID   string
	PolicyID     string
	IdentityJSON []byte
	Endpoints    []ztEndpoint
}

// ztProvisioner provisions and revokes per-sandbox ephemeral ZT identities and
// least-privilege Dial policies. Injectable in tests.
type ztProvisioner interface {
	Provision(ctx context.Context, org, sandboxID string, services []string) (*ztBinding, error)
	Deprovision(ctx context.Context, identityID, policyID string) error
}

// resolveNetwork validates and normalizes a sandbox lease's networking request.
// Empty network falls back to SANDBOX_DEFAULT_NETWORK; anything other than ""
// or "zt" is rejected 400, and ztServices is rejected 400 when network != "zt".
func resolveNetwork(rawNet string, rawSvcs []string) (string, []string, error) {
	net := strings.ToLower(strings.TrimSpace(rawNet))
	if net == "" {
		net = strings.ToLower(strings.TrimSpace(env.Or("SANDBOX_DEFAULT_NETWORK", "")))
	}
	if net != "" && net != networkZT {
		return "", nil, zip.ErrBadRequest("network must be empty or \"zt\"")
	}
	if len(rawSvcs) > 0 && net != networkZT {
		return "", nil, zip.ErrBadRequest("ztServices requires network \"zt\"")
	}
	if len(rawSvcs) == 0 {
		return net, nil, nil
	}
	seen := make(map[string]bool, len(rawSvcs))
	out := make([]string, 0, len(rawSvcs))
	for _, raw := range rawSvcs {
		name := normalizeZTService(raw)
		if name == "" {
			return "", nil, zip.ErrBadRequest("ztServices entries must not be empty")
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return net, out, nil
}

// normalizeZTService turns a caller-supplied service name (e.g. "api.myorg" or
// "api.myorg.zt") into its fabric service name ("api.myorg").
func normalizeZTService(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > len(ztDNSSuffix) && strings.EqualFold(s[len(s)-len(ztDNSSuffix):], ztDNSSuffix) {
		s = s[:len(s)-len(ztDNSSuffix)]
	}
	return strings.TrimSpace(s)
}

// ztSecretName is the Kubernetes Secret name holding a ZT sandbox's enrolled
// identity.json. Underscores in sandbox IDs ("m_...") are folded to hyphens so
// the name is always a valid RFC 1123 subdomain label in Kubernetes.
func ztSecretName(sandboxID string) string {
	return "zt-id-" + strings.ReplaceAll(strings.ToLower(strings.TrimSpace(sandboxID)), "_", "-")
}

// ztEndpoints derives the deterministic loopback proxy bindings for an ordered
// list of authorized ZT services.
func ztEndpoints(services []string) []ztEndpoint {
	if len(services) == 0 {
		return nil
	}
	out := make([]ztEndpoint, 0, len(services))
	for i, raw := range services {
		svc := normalizeZTService(raw)
		if svc == "" {
			continue
		}
		port := ztBasePort + i
		out = append(out, ztEndpoint{
			Service: svc,
			Port:    port,
			Addr:    fmt.Sprintf("127.0.0.1:%d", port),
		})
	}
	return out
}

// formatZTEndpoints formats endpoints for the sandbox container's
// HANZO_ZT_ENDPOINTS env var: "svc1=127.0.0.1:19000,svc2=127.0.0.1:19001".
func formatZTEndpoints(eps []ztEndpoint) string {
	if len(eps) == 0 {
		return ""
	}
	parts := make([]string, len(eps))
	for i, ep := range eps {
		parts[i] = ep.Service + "=" + ep.Addr
	}
	return strings.Join(parts, ",")
}

// ztClientAPIURL normalizes a controller base URL into an Edge Client API URL
// ending in /edge/client/v1.
func ztClientAPIURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	if strings.HasSuffix(base, ztClientBase) {
		return base
	}
	return base + ztClientBase
}

// ztClient is the canonical HTTP provisioner speaking to the hanzozt controller
// with the cloud's own IAM machine identity (matching apps/network/client.go).
type ztClient struct {
	target string
	iam    oauth2.TokenSource
	cc     *http.Client
	log    luxlog.Logger

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

func newZTClient(log luxlog.Logger) *ztClient {
	return &ztClient{
		target: cloud.ZTBase(),
		iam:    iam.Machine(),
		cc:     &http.Client{Timeout: 30 * time.Second},
		log:    log,
	}
}

// ---- controller wire envelopes ----

type ztPage[T any] struct {
	Data []T `json:"data"`
	Meta struct {
		Pagination struct {
			Limit      int `json:"limit"`
			Offset     int `json:"offset"`
			TotalCount int `json:"totalCount"`
		} `json:"pagination"`
	} `json:"meta"`
}

type ztAuthResp struct {
	Data struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expiresAt"`
	} `json:"data"`
}

type ztCreatedResp struct {
	Data struct {
		ID string `json:"id"`
	} `json:"data"`
}

type ztServiceDetail struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	RoleAttributes []string `json:"roleAttributes"`
}

type ztIdentityDetailResp struct {
	Data struct {
		ID         string `json:"id"`
		Enrollment struct {
			OTT *struct {
				ID    string `json:"id"`
				Token string `json:"token"`
				JWT   string `json:"jwt"`
			} `json:"ott"`
		} `json:"enrollment"`
	} `json:"data"`
}

type ztErrorEnvelope struct {
	Error struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Cause   json.RawMessage `json:"cause"`
	} `json:"error"`
}

// ztIdentityFile is the standard ZT identity JSON consumed by `zt tunnel proxy`.
type ztIdentityFile struct {
	ZtAPI string `json:"ztAPI"`
	ID    struct {
		Key  string `json:"key"`
		Cert string `json:"cert"`
		CA   string `json:"ca,omitempty"`
	} `json:"id"`
}

// ---- auth & HTTP ----

func (cl *ztClient) ensureToken(ctx context.Context, force bool) (string, error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if force {
		cl.token = ""
	}
	if cl.token != "" && time.Now().Before(cl.tokenExp.Add(-ztTokenSkew)) {
		return cl.token, nil
	}
	return cl.authenticate(ctx)
}

func (cl *ztClient) authenticate(ctx context.Context) (string, error) {
	if cl.iam == nil {
		return "", zip.Errorf(http.StatusServiceUnavailable, "zt: zero-trust controller auth is not configured")
	}
	bearer, err := cl.iam.Token()
	if err != nil {
		return "", zip.Errorf(http.StatusBadGateway, "zt: mint IAM token: %v", err)
	}
	u := strings.TrimRight(cl.target, "/") + ztMgmtBase + "/authenticate?method=ext-jwt"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader("{}"))
	if err != nil {
		return "", zip.Errorf(http.StatusInternalServerError, "zt: build auth request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer.AccessToken)

	resp, err := cl.cc.Do(req)
	if err != nil {
		return "", zip.Errorf(http.StatusBadGateway, "zt: controller unreachable: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, ztMaxBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", zip.Errorf(http.StatusBadGateway, "zt: authenticate %d: %s", resp.StatusCode, ztErrMsg(raw))
	}
	var auth ztAuthResp
	if err := json.Unmarshal(raw, &auth); err != nil || auth.Data.Token == "" {
		return "", zip.Errorf(http.StatusBadGateway, "zt: authenticate returned no session token")
	}
	cl.token = auth.Data.Token
	cl.tokenExp = time.Now().Add(20 * time.Minute)
	if t, perr := time.Parse(time.RFC3339, auth.Data.ExpiresAt); perr == nil && t.After(time.Now()) {
		cl.tokenExp = t
	}
	return cl.token, nil
}

func (cl *ztClient) call(ctx context.Context, method, path, query string, body any) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "zt: encode %s body: %v", path, err)
		}
	}
	raw, status, err := cl.do(ctx, method, path, query, payload, false)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		if raw, status, err = cl.do(ctx, method, path, query, payload, true); err != nil {
			return nil, err
		}
	}
	if status < 200 || status >= 300 {
		return nil, zip.Errorf(status, "zt: upstream %d: %s", status, ztErrMsg(raw))
	}
	return raw, nil
}

func (cl *ztClient) do(ctx context.Context, method, path, query string, payload []byte, forceAuth bool) ([]byte, int, error) {
	token, err := cl.ensureToken(ctx, forceAuth)
	if err != nil {
		return nil, 0, err
	}
	u := strings.TrimRight(cl.target, "/") + ztMgmtBase + path
	if query != "" {
		u += "?" + query
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, 0, zip.Errorf(http.StatusInternalServerError, "zt: build request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(ztSessionHeader, token)

	resp, err := cl.cc.Do(req)
	if err != nil {
		return nil, 0, zip.Errorf(http.StatusBadGateway, "zt: controller unreachable: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, ztMaxBody))
	return raw, resp.StatusCode, nil
}

func (cl *ztClient) listServices(ctx context.Context) ([]ztServiceDetail, error) {
	var out []ztServiceDetail
	for page := range ztMaxPages {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(ztPerPage))
		q.Set("offset", strconv.Itoa(page*ztPerPage))
		raw, err := cl.call(ctx, http.MethodGet, "/services", q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var pg ztPage[ztServiceDetail]
		if err := json.Unmarshal(raw, &pg); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "zt: decode /services: %v", err)
		}
		out = append(out, pg.Data...)
		total := pg.Meta.Pagination.TotalCount
		if len(pg.Data) < ztPerPage || (total > 0 && len(out) >= total) {
			break
		}
	}
	return out, nil
}

// ---- Provision & Deprovision ----

// Provision validates every requested service belongs to org (and is not a
// platform service), creates an ephemeral Device identity for the sandbox,
// enrolls it in-memory via pure-Go ECDSA P-256 + PKCS#10 CSR OTT enrollment,
// and creates a least-privilege Dial ServicePolicy when services are requested.
func (cl *ztClient) Provision(ctx context.Context, org, sandboxID string, services []string) (*ztBinding, error) {
	if cl.iam == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "zt: zero-trust controller auth is not configured")
	}
	org = strings.TrimSpace(org)
	sandboxID = strings.TrimSpace(sandboxID)
	if org == "" || sandboxID == "" {
		return nil, zip.ErrBadRequest("zt: org and sandboxID required")
	}

	// Validate every requested service BEFORE creating any fabric objects so a
	// cross-org, platform, or unknown service leaves nothing behind.
	var resolved []ztServiceDetail
	if len(services) > 0 {
		all, err := cl.listServices(ctx)
		if err != nil {
			return nil, err
		}
		byName := make(map[string]ztServiceDetail, len(all))
		for _, sv := range all {
			byName[sv.Name] = sv
		}
		wantOrgRole := ztOrgRolePrefix + org
		seen := make(map[string]bool, len(services))
		for _, raw := range services {
			name := normalizeZTService(raw)
			if name == "" {
				return nil, zip.ErrBadRequest("ztServices entries must not be empty")
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			sv, ok := byName[name]
			if !ok {
				return nil, zip.Errorf(http.StatusBadRequest, "zt service %q not found", name)
			}
			if slices.Contains(sv.RoleAttributes, ztPlatformRole) {
				return nil, zip.Errorf(http.StatusForbidden, "zt service %q is a platform service and cannot be dialed from a sandbox", name)
			}
			if !slices.Contains(sv.RoleAttributes, wantOrgRole) {
				return nil, zip.Errorf(http.StatusForbidden, "zt service %q does not belong to org %q", name, org)
			}
			resolved = append(resolved, sv)
		}
	}

	// Create ephemeral per-sandbox ZT identity. Note "org-<org>-sandbox" (never
	// "org-<org>") so org-wide dial policies never grant implicit access.
	rawCreate, err := cl.call(ctx, http.MethodPost, "/identities", "", map[string]any{
		"name":           fmt.Sprintf("sb-%s.%s", sandboxID, org),
		"type":           "Device",
		"isAdmin":        false,
		"enrollment":     map[string]any{"ott": true},
		"roleAttributes": []string{"sandbox-" + sandboxID, ztOrgRolePrefix + org + "-sandbox"},
	})
	if err != nil {
		return nil, err
	}
	var created ztCreatedResp
	if err := json.Unmarshal(rawCreate, &created); err != nil || created.Data.ID == "" {
		return nil, zip.Errorf(http.StatusBadGateway, "zt: create identity returned no id")
	}
	identityID := created.Data.ID

	var policyID string
	unwind := func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = cl.Deprovision(uctx, identityID, policyID)
	}

	// Fetch the OTT enrollment JWT from the newly created identity.
	rawDetail, err := cl.call(ctx, http.MethodGet, "/identities/"+url.PathEscape(identityID), "", nil)
	if err != nil {
		unwind()
		return nil, err
	}
	var detail ztIdentityDetailResp
	if err := json.Unmarshal(rawDetail, &detail); err != nil || detail.Data.Enrollment.OTT == nil {
		unwind()
		return nil, zip.Errorf(http.StatusBadGateway, "zt: identity %s returned no OTT enrollment", identityID)
	}
	ottToken := strings.TrimSpace(detail.Data.Enrollment.OTT.Token)
	ottJWT := strings.TrimSpace(detail.Data.Enrollment.OTT.JWT)
	jwtJTI, jwtIss := parseJWTClaims(ottJWT)
	if ottToken == "" {
		ottToken = jwtJTI
	}
	if ottToken == "" {
		unwind()
		return nil, zip.Errorf(http.StatusBadGateway, "zt: identity %s OTT enrollment has no token", identityID)
	}

	// Enroll in-memory using pure Go ECDSA P-256 + PKCS#10 CSR.
	identityJSON, err := cl.enrollOTT(ctx, identityID, ottToken, jwtIss)
	if err != nil {
		unwind()
		return nil, err
	}

	// Create least-privilege Dial ServicePolicy ONLY when services are requested.
	// Zero services => zero Dial policy => 100% air-gapped dark microVM.
	var endpoints []ztEndpoint
	if len(resolved) > 0 {
		svcRoles := make([]string, len(resolved))
		endpoints = make([]ztEndpoint, len(resolved))
		for i, sv := range resolved {
			svcRoles[i] = "@" + sv.ID
			port := ztBasePort + i
			endpoints[i] = ztEndpoint{
				Service: sv.Name,
				Port:    port,
				Addr:    fmt.Sprintf("127.0.0.1:%d", port),
			}
		}
		rawPol, err := cl.call(ctx, http.MethodPost, "/service-policies", "", map[string]any{
			"name":          fmt.Sprintf("sb-%s-dial", sandboxID),
			"type":          "Dial",
			"semantic":      "AnyOf",
			"identityRoles": []string{"@" + identityID},
			"serviceRoles":  svcRoles,
		})
		if err != nil {
			unwind()
			return nil, err
		}
		var polCreated ztCreatedResp
		if err := json.Unmarshal(rawPol, &polCreated); err != nil || polCreated.Data.ID == "" {
			unwind()
			return nil, zip.Errorf(http.StatusBadGateway, "zt: create dial policy returned no id")
		}
		policyID = polCreated.Data.ID
	}

	return &ztBinding{
		IdentityID:   identityID,
		PolicyID:     policyID,
		IdentityJSON: identityJSON,
		Endpoints:    endpoints,
	}, nil
}

// enrollOTT generates an in-memory ECDSA P-256 keypair and PKCS#10 CSR, posts
// the CSR to /edge/client/v1/enroll?method=ott&token=<ottToken>, fetches the
// controller's CA bundle, and emits standard ZT identity JSON.
func (cl *ztClient) enrollOTT(ctx context.Context, identityID, ottToken, jwtIssuer string) ([]byte, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zt: generate ECDSA key: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zt: marshal ECDSA key: %v", err)
	}
	keyPEM := encpem.EncodeToMemory(&encpem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: identityID},
	}, priv)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zt: create CSR: %v", err)
	}
	csrPEM := encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	base := strings.TrimRight(cl.target, "/")
	q := url.Values{}
	q.Set("method", "ott")
	q.Set("token", ottToken)
	enrollURL := base + ztClientBase + "/enroll?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, enrollURL, bytes.NewReader(csrPEM))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zt: build enroll request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-pem-file")
	req.Header.Set("Accept", "application/json")

	resp, err := cl.cc.Do(req)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "zt: enroll unreachable: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, ztMaxBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, zip.Errorf(http.StatusBadGateway, "zt: enroll %d: %s", resp.StatusCode, ztErrMsg(raw))
	}

	certPEM, inlineCA, err := extractEnrollCert(resp.Header.Get("Content-Type"), raw)
	if err != nil {
		return nil, err
	}

	caPEM, err := cl.fetchCABundle(ctx)
	if err != nil || caPEM == "" {
		if inlineCA != "" {
			caPEM = inlineCA
		} else if err != nil {
			return nil, err
		}
	}

	ztAPI := ztClientAPIURL(cl.target)
	if jwtIssuer != "" {
		ztAPI = ztClientAPIURL(jwtIssuer)
	}
	if override := strings.TrimSpace(env.Or("SANDBOX_ZT_CONTROLLER_URL", "")); override != "" {
		ztAPI = ztClientAPIURL(override)
	}

	var doc ztIdentityFile
	doc.ZtAPI = ztAPI
	doc.ID.Key = "pem:" + string(keyPEM)
	doc.ID.Cert = "pem:" + certPEM
	if caPEM != "" {
		doc.ID.CA = "pem:" + caPEM
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zt: marshal identity JSON: %v", err)
	}
	return out, nil
}

// extractEnrollCert reads the signed certificate PEM from an OTT enroll
// response — either JSON `{"data":{"cert":"..."}}` or raw PEM bytes.
func extractEnrollCert(contentType string, raw []byte) (certPEM, caPEM string, err error) {
	trimmed := bytes.TrimSpace(raw)
	if strings.Contains(strings.ToLower(contentType), "application/json") || (len(trimmed) > 0 && trimmed[0] == '{') {
		var envlp struct {
			Data struct {
				Cert string `json:"cert"`
				CA   string `json:"ca"`
			} `json:"data"`
		}
		if jerr := json.Unmarshal(trimmed, &envlp); jerr != nil {
			return "", "", zip.Errorf(http.StatusBadGateway, "zt: decode enroll JSON: %v", jerr)
		}
		if strings.TrimSpace(envlp.Data.Cert) == "" {
			return "", "", zip.Errorf(http.StatusBadGateway, "zt: enroll response contained no cert")
		}
		return envlp.Data.Cert, envlp.Data.CA, nil
	}
	if bytes.Contains(trimmed, []byte("BEGIN CERTIFICATE")) {
		return string(trimmed), "", nil
	}
	return "", "", zip.Errorf(http.StatusBadGateway, "zt: enroll returned unrecognized body")
}

// fetchCABundle retrieves the controller's trust roots from its EST well-known
// endpoint (/.well-known/est/cacerts), decoding either RFC 7030 base64 PKCS#7
// SignedData DER or raw PEM into concatenated PEM certificates.
func (cl *ztClient) fetchCABundle(ctx context.Context) (string, error) {
	base := strings.TrimRight(cl.target, "/")
	endpoints := []string{
		base + "/.well-known/est/cacerts",
		base + ztClientBase + "/.well-known/est/cacerts",
	}
	var lastErr error
	for _, u := range endpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := cl.cc.Do(req)
		if err != nil {
			lastErr = zip.Errorf(http.StatusBadGateway, "zt: fetch CA bundle: %v", err)
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, ztMaxBody))
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = zip.Errorf(http.StatusBadGateway, "zt: fetch CA bundle %d", resp.StatusCode)
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}
		if bytes.Contains(trimmed, []byte("BEGIN CERTIFICATE")) {
			return string(trimmed), nil
		}
		// Strip whitespace before base64 decoding (EST wraps at 64/76 chars).
		cleaned := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(trimmed))
		der, derr := base64.StdEncoding.DecodeString(cleaned)
		if derr != nil {
			lastErr = zip.Errorf(http.StatusBadGateway, "zt: decode CA bundle base64: %v", derr)
			continue
		}
		certs, perr := parsePKCS7Certs(der)
		if perr != nil || len(certs) == 0 {
			lastErr = zip.Errorf(http.StatusBadGateway, "zt: parse CA bundle PKCS7: %v", perr)
			continue
		}
		var buf bytes.Buffer
		for _, c := range certs {
			_ = encpem.Encode(&buf, &encpem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
		}
		return buf.String(), nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", zip.Errorf(http.StatusBadGateway, "zt: controller returned empty CA bundle")
}

// parsePKCS7Certs extracts the embedded X.509 certificates from a DER-encoded
// PKCS#7 SignedData ContentInfo (RFC 2315 / RFC 5652) using pure Go stdlib.
func parsePKCS7Certs(der []byte) ([]*x509.Certificate, error) {
	var ci struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"explicit,optional,tag:0"`
	}
	if _, err := asn1.Unmarshal(der, &ci); err != nil {
		return nil, err
	}
	var sd struct {
		Version          int
		DigestAlgorithms asn1.RawValue
		ContentInfo      asn1.RawValue
		Certificates     asn1.RawValue `asn1:"optional,tag:0"`
	}
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		return nil, err
	}
	if len(sd.Certificates.Bytes) == 0 {
		return nil, errors.New("no certificates in PKCS7 SignedData")
	}
	return x509.ParseCertificates(sd.Certificates.Bytes)
}

// parseJWTClaims extracts `jti` and `iss` from an OTT JWT payload without
// external JWT dependencies. The JWT was retrieved directly over HTTPS from
// the authenticated management API.
func parseJWTClaims(jwtStr string) (jti, iss string) {
	parts := strings.Split(jwtStr, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		JTI string `json:"jti"`
		ISS string `json:"iss"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", ""
	}
	return strings.TrimSpace(claims.JTI), strings.TrimSpace(claims.ISS)
}

// Deprovision idempotently revokes a sandbox's Dial ServicePolicy and deletes
// its ephemeral ZT identity, ignoring 404 responses so repeated cleanup passes
// always converge cleanly.
func (cl *ztClient) Deprovision(ctx context.Context, identityID, policyID string) error {
	identityID = strings.TrimSpace(identityID)
	policyID = strings.TrimSpace(policyID)
	if identityID == "" && policyID == "" {
		return nil
	}
	if cl.iam == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "zt: zero-trust controller auth is not configured")
	}
	var errs []error
	if policyID != "" {
		if _, err := cl.call(ctx, http.MethodDelete, "/service-policies/"+url.PathEscape(policyID), "", nil); err != nil && !isZTNotFound(err) {
			errs = append(errs, fmt.Errorf("delete policy %s: %w", policyID, err))
		}
	}
	if identityID != "" {
		if _, err := cl.call(ctx, http.MethodDelete, "/identities/"+url.PathEscape(identityID), "", nil); err != nil && !isZTNotFound(err) {
			errs = append(errs, fmt.Errorf("delete identity %s: %w", identityID, err))
		}
	}
	return errors.Join(errs...)
}

func isZTNotFound(err error) bool {
	var he *zip.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusNotFound
}

func ztErrMsg(raw []byte) string {
	var e ztErrorEnvelope
	if json.Unmarshal(raw, &e) != nil || strings.TrimSpace(e.Error.Message) == "" {
		return sdktext.Cut(strings.TrimSpace(string(raw)), 200)
	}
	msg := strings.TrimSpace(e.Error.Message)
	var c struct {
		Field  string `json:"field"`
		Reason string `json:"reason"`
	}
	switch {
	case len(e.Error.Cause) == 0 || string(e.Error.Cause) == "null":
	case json.Unmarshal(e.Error.Cause, &c) == nil && c.Reason != "":
		msg += ": " + c.Reason
	default:
		msg += ": " + sdktext.Cut(string(e.Error.Cause), 200)
	}
	return msg
}

// cleanupZT revokes a sandbox's ephemeral ZT identity/policy and deletes its
// Kubernetes Secret. Best-effort and idempotent: errors are logged, never fatal
// to lease retirement.
func cleanupZT(s *Service, ctx context.Context, m Sandbox) {
	if m.Network != networkZT && m.ZTIdentityID == "" && m.ZTPolicyID == "" && m.ZTSecret == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if (m.ZTIdentityID != "" || m.ZTPolicyID != "") && s.State.zt != nil {
		if err := s.State.zt.Deprovision(cctx, m.ZTIdentityID, m.ZTPolicyID); err != nil {
			s.Log.Warn("zt: deprovision sandbox identity", "sandbox", m.ID, "org", m.Org, "err", err)
		}
	}
	if m.ZTSecret != "" || m.Network == networkZT {
		if err := s.State.rt.deleteZTSecret(cctx, m); err != nil {
			s.Log.Warn("zt: delete sandbox secret", "sandbox", m.ID, "org", m.Org, "err", err)
		}
	}
}
