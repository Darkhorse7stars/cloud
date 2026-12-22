package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/cloud/sdk"
)

// runnerCredentialDir is where the broker finds the credential of the runner's owner, the one
// place in the pod it exists.
const runnerCredentialDir = "/var/run/secrets/hanzo/iam"

// brokerAddr is where the runner of a pod finds its broker: the pod's own loopback.
const brokerAddr = "http://127.0.0.1:8099"

// errNoRunnerCredential is an org that has no runner credential: nobody has minted one for it,
// so no runner starts for its jobs. There is no platform runner to fall back to.
var errNoRunnerCredential = errors.New("the org has no runner credential")

// runnerPaired is nil when the Factory pairs the IAM org the job bills to with the namespace the job's
// repository is in. Effective pairings come from live admin.hanzo.ai platform settings stored in
// hanzo-sql, falling back out of the box to the canonical Hanzo estate pairings (defaultForgeRunnerPairs)
// so zero operational environment variables are required. A pair not in the active list — or any pair
// when DisableForgeRunners is set — is refused before a Job, Secret, or KMS read is attempted.
func runnerPaired(ctx context.Context, s *cloud.Service[state], org, owner string) error {
	o := strings.ToLower(strings.TrimSpace(org))
	ns := strings.ToLower(strings.TrimSpace(owner))
	if o == "" || ns == "" {
		return fmt.Errorf("%w: the forge pairs no runner of the org %q with the namespace %q", cloud.ErrRunnerRefused, org, owner)
	}
	cfg, _, _, err := effectivePlatformSettings(ctx, s)
	if err != nil {
		return fmt.Errorf("%w: could not read platform runner settings: %v", cloud.ErrRunnerRefused, err)
	}
	if cfg.DisableForgeRunners {
		return fmt.Errorf("%w: forge runners are disabled in platform settings", cloud.ErrRunnerRefused)
	}
	want := o + ":" + ns
	for _, pair := range cfg.RunnerPairs {
		if strings.ToLower(strings.TrimSpace(pair)) == want {
			return nil
		}
	}
	return fmt.Errorf("%w: the forge pairs no runner of the org %q with the namespace %q", cloud.ErrRunnerRefused, org, owner)
}

// refusals is the pairs a refusal was already logged for. A refused job is sent again by every delivery
// that names its namespace, and the first line says all there is to say.
var refusals sync.Map

// firstRefusal reports whether this is the first refusal of the pair since the process started.
func firstRefusal(org, owner string) bool {
	_, seen := refusals.LoadOrStore(org+":"+owner, struct{}{})
	return !seen
}

// runnerCredentialRef is where the runner credential held for an org is sealed: the org's own path
// in KMS. It is a person's token, not the org's: IAM issues it to the org's owner, at their request,
// narrowed to the `runner` scope and marked for the org they act for (no `act`); they seal it here.
// It is used for the org's jobs only, and it stops when that person leaves the org.
func runnerCredentialRef(org string) string { return "orgs/" + org + "/forge/runner/credential" }

// runnerCredential reads the runner credential held for the org a job bills to, selecting the org
// with cloud.For; the KMS grant on the org's path is what limits what cloud's own identity may read.
func (s *state) runnerCredential(ctx context.Context, org string) (string, error) {
	if !safeSegment(org) {
		return "", fmt.Errorf("%w: %q is not an org", errNoRunnerCredential, org)
	}
	read := s.credential
	if read == nil {
		read = func(ctx context.Context, ref string) ([]byte, error) { return cloud.KMSPeer{}.GetSecret(ctx, ref) }
	}
	raw, err := read(cloud.For(ctx, org), runnerCredentialRef(org))
	if err != nil {
		return "", fmt.Errorf("%w: %q has none at %s: %v", errNoRunnerCredential, org, runnerCredentialRef(org), err)
	}
	credential := strings.TrimSpace(string(raw))
	if credential == "" {
		return "", fmt.Errorf("%w: %q holds an empty one at %s", errNoRunnerCredential, org, runnerCredentialRef(org))
	}
	return credential, nil
}

// addRunnerBroker gives a Factory runner pod the runner credential held for the org its job bills to, and
// keeps it away from the job.
//
// A step of a job runs as the runner, in the runner's container, and reads whatever that
// container holds. So the container that runs the job holds no credential: the broker
// does, in a container of its own that is the only one to mount it, and the runner asks the
// broker (over the pod's loopback) for each call of the runner protocol. The broker
// presents that credential, registers one runner for this one job, and passes on
// nothing else. A native sidecar (an init container that restarts always) starts before the
// runner and ends with the pod.
//
// The credential is a Secret of its own, owned by the Job, mounted read only in the broker and
// nowhere else; the cluster's own API token is not mounted at all.
//
// Its requests and limits are the admission's to set ([brokerShape]), so the pod meets the
// namespace's LimitRange as the runner does.
func addRunnerBroker(pod map[string]any, image, secretName string, ev cloud.JobEvent) (map[string]any, error) {
	issuer := iamOrigin()
	if issuer == "" {
		return nil, fmt.Errorf("runner: no IAM issuer to exchange the runner credential at")
	}
	pod["automountServiceAccountToken"] = false
	pod["volumes"] = append(listOf(pod["volumes"]), map[string]any{"name": "iam-credential", "secret": map[string]any{
		"secretName": secretName,
		"items":      []any{map[string]any{"key": "token", "path": "token"}},
		"optional":   false,
	}})
	broker := map[string]any{
		"name":          "broker",
		"image":         image,
		"restartPolicy": "Always",
		"command":       []any{"/usr/local/bin/git-runner", "broker"},
		"env": []any{
			envVar("GIT_INSTANCE_URL", ev.URL),
			envVar("HANZO_RUNNER_JOB", strconv.FormatInt(ev.ID, 10)),
			envVar("HANZO_IAM_ISSUER", issuer),
			envVar("HANZO_IAM_ASSERTION", runnerCredentialDir+"/token"),
		},
		"volumeMounts":    []any{map[string]any{"name": "iam-credential", "mountPath": runnerCredentialDir, "readOnly": true}},
		"securityContext": brokerSecurityContext(),
	}
	pod["initContainers"] = append([]any{broker}, listOf(pod["initContainers"])...)
	runner := pod["containers"].([]any)[0].(map[string]any)
	runner["env"] = append(runner["env"].([]any),
		envVar("HANZO_RUNNER_BROKER", brokerAddr),
		envVar("GIT_RUNNER_EPHEMERAL", "true"))
	return broker, nil
}

// brokerSecurityContext is the runner's confinement, and a root filesystem that is read only: the
// broker keeps what it holds in memory.
func brokerSecurityContext() map[string]any {
	sc := hardenedContainerSecurityContext(runnerUID, runnerGID)
	sc["readOnlyRootFilesystem"] = true
	return sc
}

// brokerShape is the broker's requests and limits under the namespace's LimitRange: its min
// raises both and its max holds the limits, and a maxLimitRequestRatio raises the requests, as
// it does a runner's (size), so the pod is admitted wherever a GitHub runner's is.
func brokerShape(b bounds) shape {
	lim := amount{1000, 128 * mi, 64 * mi}.max(b.min).min(b.max)
	req := amount{10, 32 * mi, 16 * mi}.max(b.min).max(b.least(lim)).min(lim)
	return shape{req: req, lim: lim}
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// runnerName is what the runner registers as: the Job's name and a random suffix. The Job's name
// is a function of the job and so is known to whoever can read the queue; a name a stranger can
// guess is a name they can ask the Factory for first, so the registered one is not a function of
// anything.
func runnerName(job string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("runner: name: %w", err)
	}
	return job + "-" + hex.EncodeToString(b[:]), nil
}
