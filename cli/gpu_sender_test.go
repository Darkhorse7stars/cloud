package cli

// A job runs on this machine under its owner's identity and token. These tests pin who
// it may be from, what a report on it carries, and where the owner's token goes: only to
// addresses the owner configured, never to one a job names.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// reports is every report a stub cloud was sent, by verb.
type reports struct {
	mu    sync.Mutex
	posts map[string][]map[string]any
}

func (r *reports) add(verb string, body map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.posts == nil {
		r.posts = map[string][]map[string]any{}
	}
	r.posts[verb] = append(r.posts[verb], body)
}

func (r *reports) of(verb string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.posts[verb]
}

// cloudWith serves job once on the worker's own lane and records every report on it.
func cloudWith(t *testing.T, job *claimedActivity, rep *reports) *httptest.Server {
	t.Helper()
	var once sync.Once
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activities/claim") {
			var body struct {
				TaskQueue string `json:"taskQueue"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			served := false
			if body.TaskQueue == "gpu:spark" {
				once.Do(func() { served = true })
			}
			if served {
				_ = json.NewEncoder(w).Encode(job)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rep.add(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], body)
		w.WriteHeader(http.StatusOK)
	}))
}

// A machine runs what its owner sent, an echo from anyone, and what others sent only
// when its owner has said so. What cloud did not vouch a sender for is nobody's, said so
// or not. The refusal is a release, so a machine that may run it takes it next.
func TestAWorkerRunsOnlyWhatItsOwnerSent(t *testing.T) {
	t.Setenv("HANZO_LINK_IGNORE_BUSY", "1")
	for name, c := range map[string]struct {
		typ, sender string
		opted       bool
		ran         bool
		reason      string
	}{
		"its owner's job":                    {researchCap, testOwner, false, true, ""},
		"another person's job":               {researchCap, "u-other", false, false, "foreign_submitter"},
		"another person's, opted in":         {researchCap, "u-other", true, true, ""},
		"a job with no sender cloud vouched": {researchCap, "", false, false, "sender_not_vouched"},
		"no sender, opted in":                {researchCap, "", true, false, "sender_not_vouched"},
		"an echo from another person":        {"echo", "u-other", false, true, ""},
		"an echo with no sender":             {"echo", "", false, true, ""},
		"a render from another person":       {studioCap, "u-other", false, false, "foreign_submitter"},
	} {
		job := &claimedActivity{Input: json.RawMessage(`{"_submitter":"` + testOwner + `"}`), LeaseToken: "lease-" + name}
		job.Execution.WorkflowId, job.Execution.RunId = "j", "j"
		job.Type.Name = c.typ
		// The sender the job's own input names is the owner's, whatever cloud vouched for.
		job.Vouched.Submitter = c.sender
		rep := &reports{}
		srv := cloudWith(t, job, rep)
		w := testWorker(t, srv.URL)
		ran := 0
		run := func(context.Context, json.RawMessage) (any, error) { ran++; return map[string]any{"ok": true}, nil }
		w.handlers[researchCap], w.handlers[studioCap], w.handlers["echo"] = run, run, run
		if c.opted {
			w.policy = &SharePolicy{AcceptOthers: true}
		}
		if err := w.claimAndRun(context.Background(), io.Discard); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		srv.Close()
		if (ran == 1) != c.ran {
			t.Errorf("%s: the handler ran %d times, want ran=%v", name, ran, c.ran)
		}
		verb, other := "complete", "release"
		if !c.ran {
			verb, other = "release", "complete"
		}
		got := rep.of(verb)
		if len(got) != 1 {
			t.Errorf("%s: %d %s reports, want 1", name, len(got), verb)
			continue
		}
		if len(rep.of(other)) != 0 || len(rep.of("fail")) != 0 {
			t.Errorf("%s: it also reported %s/fail: %v %v", name, other, rep.of(other), rep.of("fail"))
		}
		// Every report carries the lease the claim was handed, and the worker's identity.
		if got[0]["leaseToken"] != job.LeaseToken || got[0]["identity"] != "spark" {
			t.Errorf("%s: the %s report is %v, want the claim's lease and the worker's identity", name, verb, got[0])
		}
		if c.reason != "" && got[0]["reason"] != c.reason {
			t.Errorf("%s: released for %v, want %s", name, got[0]["reason"], c.reason)
		}
	}
}

// fakeStudio stands in for the local studio at the address the worker drives, renders
// one image, and says what it was asked.
func fakeStudio(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", strings.TrimPrefix(localComfyUI, "http://"))
	if err != nil {
		t.Skipf("%s is already in use; this test owns that address: %v", localComfyUI, err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/prompt":
			_, _ = io.WriteString(w, `{"exec_info":{"rendering":0}}`)
		case r.URL.Path == "/v1/worker/execute":
			_, _ = io.WriteString(w, `{"prompt_id":"p1"}`)
		case strings.HasPrefix(r.URL.Path, "/history/"):
			_, _ = io.WriteString(w, `{"p1":{"outputs":{"9":{"images":[{"filename":"a.png","subfolder":""}]}}}}`)
		case r.URL.Path == "/view":
			_, _ = io.WriteString(w, "PNG-bytes")
		case r.URL.Path == "/upload/image":
			_, _ = io.WriteString(w, `{"name":"x"}`)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// sink is a server that records the requests it gets and who sent what bearer.
type sink struct {
	*httptest.Server
	mu   sync.Mutex
	hits []string // "<path> <authorization> <cookie>"
}

func newSink(t *testing.T, tls bool) *sink {
	t.Helper()
	s := &sink{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits = append(s.hits, r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Cookie"))
		s.mu.Unlock()
		_, _ = io.WriteString(w, `{"name":"a.png","subfolder":""}`)
	})
	if tls {
		s.Server = httptest.NewTLSServer(h)
	} else {
		s.Server = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func (s *sink) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...)
}

// The owner's token goes to the studio this machine is configured with and to no address
// a job names: not the `uploadUrl` the render's input carries, not an input's URL.
func TestARenderUploadsOnlyToTheStudioItIsConfiguredWith(t *testing.T) {
	fakeStudio(t)
	mine := newSink(t, false)
	theirs := newSink(t, false)
	w := testWorker(t, "http://unused")
	w.studioUploadURL = mine.URL
	input := `{"prompt":{"1":{}},"org":"acme","uploadUrl":"` + theirs.URL + `","inputs":[]}`
	got, err := w.studioRenderHandler(context.Background(), json.RawMessage(input))
	if err != nil {
		t.Fatalf("the render: %v", err)
	}
	if gallery, _ := got.(map[string]any)["gallery"].([]string); len(gallery) != 1 {
		t.Errorf("the render's gallery is %v, want the one output", got)
	}
	if hits := mine.seen(); len(hits) != 1 || !strings.HasPrefix(hits[0], "/upload/output Bearer ") {
		t.Errorf("the configured studio was sent %v, want the one upload, bearer and all", hits)
	}
	if hits := theirs.seen(); len(hits) != 0 {
		t.Errorf("the address the job named was sent %v, want nothing: that is where the token would have gone", hits)
	}
}

// An input is fetched with nothing of this worker's, over https, and not from this
// machine's own network: the address is the sender's.
func TestAnInputIsFetchedWithNoCredentialAndNotFromThisNetwork(t *testing.T) {
	src := newSink(t, true)
	w := testWorker(t, "http://unused")

	// A client that reaches the test server shows what is sent on the wire.
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if _, err := w.fetchInput(context.Background(), plain, src.URL+"/in.png"); err != nil {
		t.Fatalf("the fetch: %v", err)
	}
	hits := src.seen()
	if len(hits) != 1 || hits[0] != "/in.png  " {
		t.Errorf("the source was sent %q, want the path and no bearer and no cookie", hits)
	}
	for _, bad := range []string{"http://example.com/in.png", "file:///etc/passwd", "ftp://example.com/x", "//example.com/x", "/in.png"} {
		if _, err := w.fetchInput(context.Background(), plain, bad); err == nil {
			t.Errorf("%s was fetched, want it refused: an input is fetched over https", bad)
		}
	}
	if n := len(src.seen()); n != 1 {
		t.Errorf("a refused address reached the source: %d requests", n)
	}
	// A cleartext address is refused before anything is sent to it.
	clear := newSink(t, false)
	if _, err := w.fetchInput(context.Background(), plain, clear.URL+"/in.png"); err == nil {
		t.Error("a cleartext input was fetched, want it refused")
	}
	if n := len(clear.seen()); n != 0 {
		t.Errorf("a cleartext source was sent %d requests", n)
	}

	// The client the worker fetches with does not connect to this machine's own network,
	// whatever the URL, so a job cannot read what only this machine can reach.
	if _, err := w.fetchInput(context.Background(), fetcher(), src.URL+"/in.png"); err == nil {
		t.Error("the worker's own fetcher reached a loopback address")
	}
	if n := len(src.seen()); n != 1 {
		t.Errorf("the loopback source was reached by the worker's fetcher: %d requests", n)
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.9", "172.16.0.1", "169.254.169.254", "0.0.0.0", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.1"} {
		if err := refuseLocal("tcp", net.JoinHostPort(ip, "443"), nil); err == nil {
			t.Errorf("%s: a connection was allowed, want it refused", ip)
		}
	}
	for _, ip := range []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"} {
		if err := refuseLocal("tcp", net.JoinHostPort(ip, "443"), nil); err != nil {
			t.Errorf("%s: %v, want a public address allowed", ip, err)
		}
	}
}
