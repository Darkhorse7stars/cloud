package sandbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestZTEnrollmentOrigin(t *testing.T) {
	t.Setenv("SANDBOX_ZT_CONTROLLER_URL", "")
	cl := &ztClient{target: "https://ZT.Example:443/"}
	for _, origin := range []string{"zt.example", "https://zt.example/", "https://zt.example/edge/client/v1"} {
		if cl.enrollmentAPI(origin) != "https://zt.example/edge/client/v1" {
			t.Fatalf("unexpected normalization for %s", origin)
		}
	}
	for _, raw := range []string{"http://zt.example", "https://user@zt.example", "https://zt.example/wrong", "https://zt.example?token=x", "https://zt.example#fragment"} {
		if ztControllerOrigin(raw) != "" {
			t.Fatalf("accepted invalid origin %s", raw)
		}
	}
	if cl.enrollmentAPI("https://other.example") != "" {
		t.Fatal("unconfigured issuer changed tunnel destination")
	}
	t.Setenv("SANDBOX_ZT_CONTROLLER_URL", "http://other.example")
	if cl.enrollmentAPI("") != "" {
		t.Fatal("insecure tunnel override accepted")
	}
}

func TestZTEnrollmentRedirects(t *testing.T) {
	t.Setenv("SANDBOX_ZT_CONTROLLER_URL", "")
	var followed, alternate, attempts atomic.Int32
	dest := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
	}))
	defer dest.Close()
	src := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if strings.HasPrefix(r.URL.Path, ztClientBase+"/.well-known/") {
			alternate.Add(1)
		}
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	cl := &ztClient{target: src.URL, cc: src.Client()}
	ctx := context.Background()
	for _, path := range []string{ztMgmtBase + "/authenticate", ztMgmtBase + "/identities"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, src.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cl.controllerDo(req); err == nil {
			t.Fatal("management redirect accepted")
		}
	}
	const marker = "synthetic-ott-marker"
	if _, err := cl.enrollOTT(ctx, "id", marker, src.URL); err == nil || strings.Contains(err.Error(), marker) {
		t.Fatal("OTT redirect accepted or secret echoed")
	}
	if _, err := cl.fetchCABundle(ctx); err == nil {
		t.Fatal("EST redirect accepted")
	}
	if attempted := attempts.Load(); attempted != 4 || followed.Load() != 0 || alternate.Load() != 0 {
		t.Fatalf("attempts=%d followed=%d alternate=%d", attempted, followed.Load(), alternate.Load())
	}
	tr := src.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "different.example"
	cl.cc = &http.Client{Transport: tr}
	if _, err := cl.enrollOTT(ctx, "id", marker, src.URL); err == nil || attempts.Load() != 4 {
		t.Fatal("controller name override reached the server")
	}
	cl.cc = &http.Client{}
	if _, err := cl.enrollOTT(ctx, "id", marker, src.URL); err == nil || strings.Contains(err.Error(), marker) || attempts.Load() != 4 {
		t.Fatal("untrusted controller reached or OTT leaked in TLS error")
	}
}
