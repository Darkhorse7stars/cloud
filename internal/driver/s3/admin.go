package s3

import (
	"fmt"
	"net"
	"os"
	"strings"

	hs3 "github.com/hanzos3/go"
	"github.com/hanzos3/go/pkg/credentials"
	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// Admin holds the shared S3 admin connection parameters, sourced once from the
// environment the operator injects (the k8s secret hanzo-s3 -> S3_ADMIN_*). It is a
// value: it holds no live connection, so it is safe to copy and to build clients
// from concurrently.
type Admin struct {
	// endpoint is the INTERNAL admin host:port used for control operations. Never
	// exposed to a tenant.
	endpoint string
	// zapEndpoint is the optional internal native ZAP S3 endpoint (:18901, e.g.
	// zt://s3 or zap+pq://s3.hanzo.svc:18901). When set, Open dials native ZAP
	// instead of HTTP, eliminating internal HTTP JSON/XML hops.
	zapEndpoint string
	// publicEndpoint is the browser-routable host used ONLY to sign presigned URLs.
	// Empty means presigning is disabled.
	publicEndpoint string
	ak             string
	sk             string
	// secure is TLS for the INTERNAL endpoint; publicSecure for the PUBLIC one (the
	// public host is almost always https even when the in-cluster hop is not).
	secure       bool
	publicSecure bool
	region       string
}

// publicHost is the browser-routable host, and the one setting here where SET AND
// EMPTY differs from ABSENT: an operator with no such host must be able to say so,
// and presigning then refuses honestly rather than signing URLs against a default
// nobody can reach.
func publicHost() string {
	if v, ok := os.LookupEnv("S3_PUBLIC_ENDPOINT"); ok {
		return strings.TrimSpace(v)
	}
	return "s3.hanzo.ai"
}

// New reads the shared S3 admin configuration from the environment.
//
//	S3_ADMIN_ENDPOINT      internal admin host:port (default s3.hanzo.svc:9000);
//	                       internal Hanzo S3 hosts (s3.hanzo.svc*, s3-ha.hanzo.svc*,
//	                       s3-archive.hanzo.svc*), ZAP ports (:18901/:18911), and
//	                       zt:// / zap+pq:// / zap+purepq:// schemes unconditionally
//	                       select Pure-PQ mTLS 1.3 ZAP (:18901 / :18911). External
//	                       BYO S3 hosts (e.g. s3.amazonaws.com) stay on the HTTP
//	                       S3 adapter.
//	S3_ZAP_ENDPOINT        native Pure-PQ ZAP S3 endpoint (e.g. zt://s3 or
//	                       zap+pq://s3.hanzo.svc.cluster.local:18901); takes
//	                       precedence over S3_ZAP_ADDR and S3_ADMIN_ENDPOINT.
//	S3_ZAP_ADDR            alias for S3_ZAP_ENDPOINT (e.g.
//	                       s3.hanzo.svc.cluster.local:18901).
//	S3_ADMIN_ACCESS_KEY    access key (no default; absence = not configured)
//	S3_ADMIN_SECRET_KEY    secret key (no default; absence = not configured)
//	S3_SECURE              TLS to an external BYO HTTP endpoint (default false)
//	S3_REGION              signing region (default us-east-1)
//	S3_PUBLIC_ENDPOINT     browser-routable host for presigned URLs
//	                       (default s3.hanzo.ai; strips any scheme; SET AND EMPTY
//	                       disables presigning)
//	S3_PUBLIC_SECURE       TLS for the public host (default true)
func New() Admin {
	explicitAdminEP := strings.TrimSpace(env.Or("S3_ADMIN_ENDPOINT", ""))
	ep := explicitAdminEP
	if ep == "" {
		ep = "s3.hanzo.svc:9000"
	}
	zapEP := env.First("S3_ZAP_ENDPOINT", "S3_ZAP_ADDR")
	if zapEP == "" {
		if explicitAdminEP == "" && cloudzt.InClusterMode() {
			zapEP = cloudzt.DefaultS3Endpoint
		} else if hasZAPScheme(ep) {
			zapEP = strings.TrimSpace(ep)
		} else if derived, ok := internalHanzoZAPEndpoint(ep); ok {
			zapEP = derived
		}
	}
	return Admin{
		endpoint:       ep,
		zapEndpoint:    zapEP,
		publicEndpoint: hostOnly(publicHost()),
		ak:             env.Or("S3_ADMIN_ACCESS_KEY", ""),
		sk:             env.Or("S3_ADMIN_SECRET_KEY", ""),
		secure:         env.Bool("S3_SECURE", false),
		publicSecure:   env.Bool("S3_PUBLIC_SECURE", true),
		region:         env.Or("S3_REGION", "us-east-1"),
	}
}

// InternalZAPEndpoint maps internal Hanzo S3 service endpoints (both *.zt
// fabric names like s3.zt / s3-http.zt / s3-ha.zt / s3-archive.zt and
// in-cluster s3*.hanzo.svc* hostnames, plus virtual-hosted <bucket>.<host>
// forms and ZAP object ports :18901/:18911) unconditionally to Pure-PQ mTLS
// 1.3 ZAP. External BYO S3 hosts (e.g. s3.amazonaws.com, customer MinIO/S3, or
// local HTTP test fixtures on arbitrary ports) return ("", false) and preserve
// the HTTP S3 adapter cleanly.
func InternalZAPEndpoint(raw string) (string, bool) {
	return internalHanzoZAPEndpoint(raw)
}

func internalHanzoZAPEndpoint(raw string) (string, bool) {
	if svc, ok := cloudzt.ServiceName(raw); ok {
		switch strings.ToLower(strings.TrimSpace(svc)) {
		case "s3", "s3-http", "s3-ha":
			return "zt://s3", true
		case "s3-archive":
			return "zt://s3-archive", true
		}
	}
	s := hostOnly(raw)
	if s == "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		host, port = s, ""
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", false
	}
	if _, base, ok := splitInternalS3Host(h); ok {
		switch base {
		case "s3.zt", "s3-http.zt", "s3-ha.zt":
			return "zt://s3", true
		case "s3-archive.zt":
			return "zt://s3-archive", true
		case "s3.hanzo.svc", "s3.hanzo.svc.cluster.local":
			if port == "" || port == "9000" {
				port = "18901"
			}
			return zapSchemePQ + net.JoinHostPort(base, port), true
		case "s3-ha.hanzo.svc", "s3-ha.hanzo.svc.cluster.local":
			// svc/s3-ha proxies HTTP :9005 -> :9000 only; Pure-PQ ZAP :18901 lives on svc/s3.
			target := "s3." + strings.TrimPrefix(base, "s3-ha.")
			return zapSchemePQ + net.JoinHostPort(target, "18901"), true
		case "s3-archive.hanzo.svc", "s3-archive.hanzo.svc.cluster.local":
			if port == "" || port == "9000" {
				port = "18911"
			}
			return zapSchemePQ + net.JoinHostPort(base, port), true
		}
	}
	if port == "18901" || port == "18911" {
		return zapSchemePQ + net.JoinHostPort(h, port), true
	}
	return "", false
}

// splitInternalS3Host checks whether h is a canonical internal Hanzo S3 host or
// a virtual-hosted "<bucket>.<internal-host>" form of one.
func splitInternalS3Host(h string) (bucket, base string, ok bool) {
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	for _, candidate := range []string{
		"s3-archive.hanzo.svc.cluster.local",
		"s3-ha.hanzo.svc.cluster.local",
		"s3.hanzo.svc.cluster.local",
		"s3-archive.hanzo.svc",
		"s3-ha.hanzo.svc",
		"s3.hanzo.svc",
		"s3-archive.zt",
		"s3-http.zt",
		"s3-ha.zt",
		"s3.zt",
	} {
		if h == candidate {
			return "", candidate, true
		}
		if strings.HasSuffix(h, "."+candidate) {
			prefix := strings.TrimSuffix(h, "."+candidate)
			if prefix != "" && !strings.Contains(prefix, ".") {
				return prefix, candidate, true
			}
		}
	}
	return "", "", false
}

// Configured reports whether admin credentials are present.
func (a Admin) Configured() bool { return a.ak != "" && a.sk != "" }

// ZAPConfigured reports whether native ZAP S3 transport is selected.
func (a Admin) ZAPConfigured() bool { return a.Configured() && a.zapEndpoint != "" }

// ZAPEndpoint returns the configured native ZAP S3 endpoint, if any.
func (a Admin) ZAPEndpoint() string { return a.zapEndpoint }

// Region is the signing region.
func (a Admin) Region() string { return a.region }

// Client builds a client bound to the INTERNAL admin endpoint.
// When native Pure-PQ ZAP is selected (every internal Hanzo S3 target), the
// client rides the in-process S3-to-ZAP bridge so zero internal HTTP S3 packets
// leave the pod — every wire byte travels over Pure-PQ mTLS 1.3 ZAP (zt://s3).
// External BYO S3 endpoints (e.g. s3.amazonaws.com) stay on HTTP(S).
func (a Admin) Client() (*hs3.Client, error) {
	if !a.Configured() {
		return nil, fmt.Errorf("s3: S3_ADMIN_ACCESS_KEY/SECRET_KEY not set")
	}
	if a.ZAPConfigured() {
		zs, err := openZAP(a)
		if err != nil {
			return nil, err
		}
		tr, err := hs3.DefaultTransport(false)
		if err != nil {
			return nil, fmt.Errorf("s3: transport: %w", err)
		}
		ep := "s3.zt:9005"
		if strings.Contains(strings.ToLower(a.zapEndpoint), "s3-archive") {
			ep = "s3-archive.zt:9005"
		}
		return hs3.New(ep, &hs3.Options{
			Creds:        credentials.NewStaticV4(a.ak, a.sk, ""),
			Secure:       false,
			Region:       a.region,
			BucketLookup: hs3.BucketLookupPath,
			Transport:    wrapHTTPTransportForStore(tr, zs),
		})
	}
	endpoint := hostOnly(a.endpoint)
	normEP, _, isZT := cloudzt.NormalizeURL(endpoint, "", "9005")
	if isZT {
		endpoint = normEP
	}
	opts := &hs3.Options{
		Creds:  credentials.NewStaticV4(a.ak, a.sk, ""),
		Secure: a.secure,
		Region: a.region,
	}
	if isZT {
		opts.BucketLookup = hs3.BucketLookupPath
	}
	if a.secure {
		tr, err := hs3.DefaultTransport(true)
		if err != nil {
			return nil, fmt.Errorf("s3: transport: %w", err)
		}
		tr.TLSClientConfig = pq.PQTLSConfig(tr.TLSClientConfig)
		if isZT {
			tr = cloudzt.HTTPTransport(tr)
		}
		opts.Transport = tr
	} else if pq.RequirePQ() {
		return nil, fmt.Errorf("s3: S3_SECURE=false: %w", pq.ErrPQRequired)
	} else if isZT {
		tr, err := hs3.DefaultTransport(false)
		if err != nil {
			return nil, fmt.Errorf("s3: transport: %w", err)
		}
		opts.Transport = cloudzt.HTTPTransport(tr)
	}
	return hs3.New(endpoint, opts)
}

// PresignConfigured reports whether a public host is available to sign
// browser-followable URLs.
func (a Admin) PresignConfigured() bool { return a.Configured() && a.publicEndpoint != "" }

// PublicClient builds a client bound to the PUBLIC host. Its only use is signing
// URLs: a signature makes no network call, so the URL a browser receives targets
// the public, routable host and not the in-cluster admin one.
func (a Admin) PublicClient() (*hs3.Client, error) {
	if !a.PresignConfigured() {
		return nil, object.ErrNoPresign
	}
	return hs3.New(a.publicEndpoint, &hs3.Options{
		Creds:  credentials.NewStaticV4(a.ak, a.sk, ""),
		Secure: a.publicSecure,
		Region: a.region,
	})
}

func hostOnly(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	return strings.TrimRight(s, "/")
}

// Delegate is what a process that writes into the store ITSELF needs: the address,
// the region and the key pair. It is not a narrower credential than Client's and
// does not pretend to be: the gateway exposes no STS endpoint (AssumeRole answers
// 405), so there are no scoped, expiring keys to mint, and whoever takes this pair
// holds the whole store. The call site is the place to say so.
func (a Admin) Delegate() (object.Delegation, bool) {
	if !a.Configured() {
		return object.Delegation{}, false
	}
	if a.ZAPConfigured() {
		ep := "s3.zt:9005"
		if strings.Contains(strings.ToLower(a.zapEndpoint), "s3-archive") {
			ep = "s3-archive.zt:9005"
		}
		return object.Delegation{
			URL:       "http://" + ep,
			Region:    a.region,
			AccessKey: a.ak,
			Secret:    a.sk,
			PathStyle: true,
		}, true
	}
	scheme := "http://"
	if a.secure {
		scheme = "https://"
	}
	endpoint := hostOnly(a.endpoint)
	if normEP, _, isZT := cloudzt.NormalizeURL(endpoint, "", "9005"); isZT {
		endpoint = normEP
	}
	return object.Delegation{
		URL:       scheme + endpoint,
		Region:    a.region,
		AccessKey: a.ak,
		Secret:    a.sk,
		// PathStyle: the store is always reached at an explicit endpoint and never
		// at AWS's virtual-host DNS; a client that guesses `<bucket>.s3.hanzo.svc`
		// resolves nothing, and the upload fails after the work was done.
		PathStyle: true,
	}, true
}
