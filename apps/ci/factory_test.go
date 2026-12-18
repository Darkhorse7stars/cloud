package ci

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	luxlog "lux.network/log"
	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func newMockForgeAPI(t *testing.T, handler http.HandlerFunc) *forge.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	fc, err := forge.New(srv.URL, "test-machine-token")
	if err != nil {
		t.Fatalf("forge.New: %v", err)
	}
	return fc
}

func testCIApp(t *testing.T, st state) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	routes(app, &cloud.Service[state]{State: st})
	return app
}

func TestRunsPropagatesUpstreamForgeErrorNeverReturnsFalseEmpty(t *testing.T) {
	// Upstream handler returns 200 with empty runs AND a sourceErr (the exact
	// silent-empty bug when Forge returns 403 or IAM workload exchange fails).
	failingUpstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(upstream.Executions{
			Executions: []upstream.Execution{},
			FetchedAt:  time.Now().UTC(),
			Stale:      true,
			SourceErr:  "forge: native authority answered HTTP 403",
		})
	})

	app := testCIApp(t, state{h: failingUpstream, now: time.Now})
	code, body := get(t, app, "/v1/ci/runs", map[string]string{
		"X-User-Id": "u-1",
		"X-Org-Id":  "hanzo",
	})
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway when upstream Forge has sourceErr and 0 runs, got %d: %s", code, body)
	}
	if !strings.Contains(body, "403") {
		t.Fatalf("expected upstream 403 reason in error body, got: %s", body)
	}

	// Direct repo query when Forge returns 403 must also propagate 502, never [].
	fc403 := newMockForgeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	})
	app2 := testCIApp(t, state{
		h:         failingUpstream,
		now:       time.Now,
		dialForge: func(context.Context) (*forge.Client, error) { return fc403, nil },
	})
	code, body = get(t, app2, "/v1/ci/runs?org=hanzoai&repo=cloud", map[string]string{
		"X-User-Id": "u-1",
		"X-Org-Id":  "hanzo",
	})
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502 for direct repo 403, got %d: %s", code, body)
	}
}

func TestRunsFiltersAndDetailJobsLogsArtifacts(t *testing.T) {
	started := "2026-12-12T06:00:00Z"
	ended := "2026-12-12T06:02:30Z"
	sha := "abcdef0123456789abcdef0123456789abcdef01"

	fc := newMockForgeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/repos/hanzoai/cloud/actions/runs":
			_, _ = io.WriteString(w, `{
				"total_count": 2,
				"workflow_runs": [
					{
						"id": 9001, "run_number": 42, "run_attempt": 2,
						"path": "cicd.yml@refs/heads/main", "display_title": "fix(ci): factory api",
						"event": "push", "head_branch": "main", "head_sha": "`+sha+`",
						"status": "completed", "conclusion": "failure",
						"html_url": "https://git.hanzo.ai/hanzoai/cloud/actions/runs/9001",
						"started_at": "`+started+`", "completed_at": "`+ended+`",
						"actor": {"login": "alice"}
					},
					{
						"id": 9000, "run_number": 41, "run_attempt": 1,
						"path": "cicd.yml@refs/heads/dev", "display_title": "wip",
						"event": "push", "head_branch": "dev", "head_sha": "1111111111111111111111111111111111111111",
						"status": "completed", "conclusion": "success",
						"html_url": "https://git.hanzo.ai/hanzoai/cloud/actions/runs/9000",
						"started_at": "2026-12-12T05:00:00Z", "completed_at": "2026-12-12T05:01:00Z",
						"actor": {"login": "bob"}
					}
				]
			}`)
		case "/v1/repos/hanzoai/cloud/actions/runs/9001":
			_, _ = io.WriteString(w, `{
				"id": 9001, "run_number": 42, "run_attempt": 2,
				"path": "cicd.yml@refs/heads/main", "display_title": "fix(ci): factory api",
				"event": "push", "head_branch": "main", "head_sha": "`+sha+`",
				"status": "completed", "conclusion": "failure",
				"html_url": "https://git.hanzo.ai/hanzoai/cloud/actions/runs/9001",
				"started_at": "`+started+`", "completed_at": "`+ended+`",
				"actor": {"login": "alice"}
			}`)
		case "/v1/repos/hanzoai/cloud/actions/runs/9001/jobs":
			_, _ = io.WriteString(w, `{
				"total_count": 2,
				"jobs": [
					{
						"id": 501, "run_id": 9001, "name": "test (linux-amd64)",
						"labels": ["linux-amd64"], "runner_name": "van-linux-amd64",
						"status": "completed", "conclusion": "failure",
						"html_url": "https://git.hanzo.ai/hanzoai/cloud/actions/runs/9001/jobs/501",
						"started_at": "`+started+`", "completed_at": "`+ended+`",
						"steps": [
							{"number": 1, "name": "Checkout", "status": "completed", "conclusion": "success"},
							{"number": 2, "name": "Go test", "status": "completed", "conclusion": "failure"}
						]
					},
					{
						"id": 502, "run_id": 9001, "name": "test (linux-arm64)",
						"labels": ["linux-arm64"], "runner_name": "dgx-linux-arm64",
						"status": "completed", "conclusion": "success",
						"html_url": "https://git.hanzo.ai/hanzoai/cloud/actions/runs/9001/jobs/502",
						"started_at": "`+started+`", "completed_at": "`+ended+`",
						"steps": [
							{"number": 1, "name": "Checkout", "status": "completed", "conclusion": "success"}
						]
					}
				]
			}`)
		case "/v1/repos/hanzoai/cloud/actions/jobs/501/logs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "2026-12-12T06:01:00Z === RUN TestSmoke\n2026-12-12T06:01:01Z --- FAIL: TestSmoke (0.01s)\n2026-12-12T06:01:01Z FAIL\thanzo.ai/cloud/apps/ci\t0.10s\n")
		case "/v1/repos/hanzoai/cloud/actions/runs/9001/artifacts":
			_, _ = io.WriteString(w, `{
				"total_count": 2,
				"artifacts": [
					{
						"id": 77, "name": "cloud-sbom.spdx.json", "size_in_bytes": 1024,
						"digest": "sha256:11112222", "url": "https://git.hanzo.ai/v1/repos/hanzoai/cloud/actions/artifacts/77",
						"archive_download_url": "https://git.hanzo.ai/v1/repos/hanzoai/cloud/actions/artifacts/77/zip",
						"expired": false, "created_at": "`+ended+`"
					},
					{
						"id": 78, "name": "cloud-provenance.intoto.jsonl", "size_in_bytes": 512,
						"digest": "sha256:33334444", "url": "https://git.hanzo.ai/v1/repos/hanzoai/cloud/actions/artifacts/78",
						"archive_download_url": "https://git.hanzo.ai/v1/repos/hanzoai/cloud/actions/artifacts/78/zip",
						"expired": false, "created_at": "`+ended+`"
					}
				]
			}`)
		case "/v1/repos/hanzoai/cloud/git/refs/tags/smoked/sha256-":
			_, _ = io.WriteString(w, `[
				{"ref":"refs/tags/smoked/sha256-deadbeef","object":{"type":"commit","sha":"`+sha+`"}}
			]`)
		case "/v1/admin/actions/runners":
			_, _ = io.WriteString(w, `{
				"total_count": 3,
				"runners": [
					{"id": 1, "name": "van-linux-amd64", "status": "online", "busy": true, "disabled": false, "ephemeral": false, "labels": [{"name":"linux-amd64"},{"name":"xl-linux-amd64"}], "last_online": "`+ended+`", "last_active": "`+ended+`"},
					{"id": 2, "name": "dgx-linux-arm64", "status": "online", "busy": false, "disabled": false, "ephemeral": false, "labels": [{"name":"linux-arm64"}], "last_online": "`+ended+`", "last_active": "`+started+`"},
					{"id": 3, "name": "stale-pod", "status": "offline", "busy": false, "disabled": false, "ephemeral": true, "labels": [{"name":"linux-amd64"}]}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	})

	headers := map[string]string{"X-User-Id": "u-alice", "X-Org-Id": "hanzo"}
	app := testCIApp(t, state{
		now:       time.Now,
		dialForge: func(context.Context) (*forge.Client, error) { return fc, nil },
	})

	// 1. GET /v1/ci/runs with filters
	code, body := get(t, app, "/v1/ci/runs?org=hanzoai&repo=cloud&ref=main&status=completed&conclusion=failure", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs filtered = %d: %s", code, body)
	}
	var runsOut upstream.Executions
	if err := json.Unmarshal([]byte(body), &runsOut); err != nil {
		t.Fatalf("decode runs: %v", err)
	}
	if len(runsOut.Executions) != 1 || runsOut.Executions[0].ID != 9001 {
		t.Fatalf("expected 1 filtered run #9001, got %+v", runsOut.Executions)
	}

	// Cross-tenant namespace is refused 403
	code, _ = get(t, app, "/v1/ci/runs?org=hanzoai&repo=cloud", map[string]string{"X-User-Id": "u-other", "X-Org-Id": "acme"})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant repo query, got %d", code)
	}

	// 2. GET /v1/ci/runs/:id
	code, body = get(t, app, "/v1/ci/runs/9001?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/9001 = %d: %s", code, body)
	}
	var detail RunDetail
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatalf("decode RunDetail: %v", err)
	}
	if detail.ID != 9001 || detail.Attempt != 2 || detail.Verdict != forge.Failed || detail.DurationMs != 150000 || detail.JobsCount != 2 {
		t.Fatalf("unexpected RunDetail: %+v", detail)
	}

	// 3. GET /v1/ci/runs/:id/jobs
	code, body = get(t, app, "/v1/ci/runs/9001/jobs?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/9001/jobs = %d: %s", code, body)
	}
	var jobsOut RunJobs
	if err := json.Unmarshal([]byte(body), &jobsOut); err != nil {
		t.Fatalf("decode RunJobs: %v", err)
	}
	if jobsOut.Total != 2 || len(jobsOut.Jobs[0].Steps) != 2 || jobsOut.Jobs[0].Runner != "van-linux-amd64" {
		t.Fatalf("unexpected RunJobs: %+v", jobsOut)
	}

	// 4. GET /v1/ci/runs/:id/logs
	code, body = get(t, app, "/v1/ci/runs/9001/logs?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/9001/logs = %d: %s", code, body)
	}
	var logsOut RunLogs
	if err := json.Unmarshal([]byte(body), &logsOut); err != nil {
		t.Fatalf("decode RunLogs: %v", err)
	}
	if len(logsOut.Jobs) != 1 || logsOut.Jobs[0].ID != 501 || len(logsOut.Jobs[0].Failing) < 2 {
		t.Fatalf("expected failed job 501 log with failing lines, got %+v", logsOut)
	}

	// Missing job filter returns explicit 404
	code, _ = get(t, app, "/v1/ci/runs/9001/logs?repo=hanzoai/cloud&job=nonexistent", headers)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown job filter, got %d", code)
	}

	// 5. GET /v1/ci/runs/:id/artifacts (Forge artifacts + smoked OCI digest)
	code, body = get(t, app, "/v1/ci/runs/9001/artifacts?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/9001/artifacts = %d: %s", code, body)
	}
	var artsOut RunArtifacts
	if err := json.Unmarshal([]byte(body), &artsOut); err != nil {
		t.Fatalf("decode RunArtifacts: %v", err)
	}
	if artsOut.Total != 3 {
		t.Fatalf("expected 3 artifacts (sbom, provenance, smoked oci), got %d: %+v", artsOut.Total, artsOut.Artifacts)
	}
	kinds := map[string]bool{}
	for _, a := range artsOut.Artifacts {
		kinds[a.Kind] = true
	}
	if !kinds["sbom"] || !kinds["provenance"] || !kinds["oci"] {
		t.Fatalf("expected sbom, provenance, and oci artifacts, got kinds=%v", kinds)
	}

	// 6. GET /v1/ci/runners
	code, body = get(t, app, "/v1/ci/runners", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runners = %d: %s", code, body)
	}
	var runnersOut RunnersResponse
	if err := json.Unmarshal([]byte(body), &runnersOut); err != nil {
		t.Fatalf("decode RunnersResponse: %v", err)
	}
	if runnersOut.Total != 3 || runnersOut.Online != 2 || runnersOut.Busy != 1 || runnersOut.Idle != 1 || len(runnersOut.Runners) != 2 {
		t.Fatalf("unexpected RunnersResponse: %+v", runnersOut)
	}

	// Filter runners by label
	code, body = get(t, app, "/v1/ci/runners?label=linux-arm64", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runners?label=linux-arm64 = %d: %s", code, body)
	}
	if err := json.Unmarshal([]byte(body), &runnersOut); err != nil {
		t.Fatalf("decode filtered runners: %v", err)
	}
	if len(runnersOut.Runners) != 1 || runnersOut.Runners[0].Name != "dgx-linux-arm64" {
		t.Fatalf("expected only dgx-linux-arm64, got %+v", runnersOut.Runners)
	}
}

func TestReleasesDelegatesToDeployOverPeerPlane(t *testing.T) {
	var gotOrg string
	var gotIn *client.DeployReleasesIn
	liveTrue := true
	app := testCIApp(t, state{
		now: time.Now,
		fetchReleases: func(ctx context.Context, in *client.DeployReleasesIn) (*client.DeployReleasesOut, error) {
			gotOrg, _ = cloud.Tenant(ctx)
			gotIn = in
			return &client.DeployReleasesOut{
				Installed: true,
				Live:      &liveTrue,
				Releases: []client.DeployRelease{
					{
						Service:   "hanzo-cloud",
						Namespace: "hanzo",
						Sync:      "Synced",
						Health:    "Healthy",
						Converged: true,
						Drift:     []string{},
						Pinned:    &client.DeployImage{Ref: "ghcr.io/hanzo-inc/cloud:v8.5.1522", Tag: "v8.5.1522", Digest: "sha256:c5118cfa"},
						Live:      &client.DeployImage{Ref: "ghcr.io/hanzo-inc/cloud:v8.5.1522", Tag: "v8.5.1522", Digest: "sha256:c5118cfa", Commit: "abcdef0123456"},
						Previous:  &client.DeployImage{Ref: "ghcr.io/hanzo-inc/cloud:v8.5.1521", Tag: "v8.5.1521", Digest: "sha256:prev0000"},
						Images:    []client.DeployImage{{Ref: "ghcr.io/hanzo-inc/cloud:v8.5.1522"}},
					},
				},
			}, nil
		},
	})

	code, body := get(t, app, "/v1/ci/releases?service=hanzo-cloud&commit=abcdef0", map[string]string{
		"X-User-Id": "u-1",
		"X-Org-Id":  "hanzo",
	})
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/releases = %d: %s", code, body)
	}
	if gotOrg != "hanzo" || gotIn == nil || gotIn.Service != "hanzo-cloud" || gotIn.Commit != "abcdef0" {
		t.Fatalf("unexpected peer call org=%q in=%+v", gotOrg, gotIn)
	}
	var relOut ReleasesResponse
	if err := json.Unmarshal([]byte(body), &relOut); err != nil {
		t.Fatalf("decode ReleasesResponse: %v", err)
	}
	if !relOut.Installed || len(relOut.Releases) != 1 || relOut.Releases[0].Previous == nil || relOut.Releases[0].Previous.Tag != "v8.5.1521" {
		t.Fatalf("unexpected releases linkage: %+v", relOut)
	}

	// Upstream deploy failure propagates explicitly.
	appErr := testCIApp(t, state{
		now: time.Now,
		fetchReleases: func(context.Context, *client.DeployReleasesIn) (*client.DeployReleasesOut, error) {
			return nil, errors.New("deploy peer unavailable")
		},
	})
	code, _ = get(t, appErr, "/v1/ci/releases", map[string]string{"X-User-Id": "u-1", "X-Org-Id": "hanzo"})
	if code == http.StatusOK {
		t.Fatalf("expected non-200 when deploy peer fails, got 200")
	}
}
