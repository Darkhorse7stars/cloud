package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"hanzo.ai/cloud/sdk"
)

// RED-R1: two GitHub jobs of one workflow wait for room; admitting the first
// ends the provider's wait for both (outruns keys the wait by provider, not by
// job or org), so once the first runner is gone the forge takes the whole quota
// and the second — never asked again while the forge fills every free slot
// (drain returns before the GitHub phase when free <= 0) — starves.
func TestRedOneGitHubAdmissionEndsEveryGitHubWait(t *testing.T) {
	for _, otherOrg := range []bool{false, true} {
		t.Run(map[bool]string{false: "sibling job, same org", true: "another org's job"}[otherOrg], func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			s := clusterService(t, nil, redLAN(0)...)
			ctx := context.Background()
			for _, arch := range []string{"amd64", "arm64"} {
				for _, p := range []string{"forge", "github"} {
					if err := s.State.store.recordRun(ctx, record{org: "hanzo", workload: workload(p, "hanzoai/cloud", []string{"linux-" + arch}), arch: arch,
						pod: p + arch, cpu: 1000, cpuPeak: 2000, mem: 2119 * mi, samples: 40}, recent(0)); err != nil {
						t.Fatal(err)
					}
				}
			}
			del := func(name string) {
				t.Helper()
				if err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			fg := func(id int64, arch string) (string, error) {
				return launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: id,
					Labels: []string{"linux-" + arch}, URL: "https://git.hanzo.ai", Token: "reg"})
			}
			gh := func(org string, id int64) (string, error) {
				return launch(s, ctx, cloud.JobEvent{Org: org, Provider: "github", Repo: "hanzoai/cloud", ID: id,
					Labels: []string{"linux-amd64"}, Token: "jit"})
			}
			f1, err := fg(1, "amd64")
			if err != nil {
				t.Fatal(err)
			}
			f2, err := fg(2, "arm64")
			if err != nil {
				t.Fatalf("forge alone takes both slots: %v", err)
			}
			// Two GitHub jobs are delivered while the forge holds the quota.
			if _, err := gh("hanzo", 10); !errors.Is(err, errTooManyRunners) {
				t.Fatalf("J1: %v", err)
			}
			if _, err := gh("hanzo", 11); !errors.Is(err, errTooManyRunners) {
				t.Fatalf("J2: %v", err)
			}
			del(f1)
			if _, err := fg(3, "amd64"); err == nil || !strings.Contains(err.Error(), "half") {
				t.Fatalf("control: with GitHub waiting the forge is held to its half: %v", err)
			}
			// The free slot goes to one GitHub job.
			first := "hanzo"
			if otherOrg {
				first = "zoo"
			}
			j1, err := gh(first, 12)
			if err != nil {
				t.Fatalf("J1 admitted: %v", err)
			}
			del(f2)
			if _, err := fg(4, "arm64"); err != nil {
				t.Fatalf("forge takes its half beside J1: %v", err)
			}
			del(j1) // J1 finishes; J2 (hanzo, id 11) still waits on GitHub
			_, err = fg(5, "amd64")
			t.Logf("forge 5 after J1 finished, J2 still queued: %v; rivals now %v", err, s.State.rivals.waiting(time.Now()))
			if err == nil {
				t.Errorf("RED-R1: J1's admission ended J2's wait; the forge took the whole quota while J2 waits, and drain never re-asks GitHub when the forge fills every free slot")
			}
		})
	}
}
