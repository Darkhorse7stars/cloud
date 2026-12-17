package o11y

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
)

// alertauth.go says who may read the alert trail and who may deliver to it.
//
// The trail (incidents, the replay of recent deliveries) is the platform's: the one
// SuperAdmin predicate, IAM owner == "admin". The receiver is for the alert manager,
// which presents an IAM access token for its own application: an application
// credential (never a person's), whose owner is the platform org. The alert manager
// is a webhook client that re-reads a credentials file on every delivery, so the
// token is written to one, and kept fresh from the deployment's own IAM identity.

// alertTokenFile is the credentials file the alert manager's webhook configuration
// names (http_config.authorization.credentials_file), in the run directory.
const alertTokenFile = "o11y-alert.token"

// platformOnly refuses an op that is not a validated SuperAdmin's.
func platformOnly(ctx context.Context) error {
	if !principal.ValidatedFrom(ctx) {
		return principal.RefusedFrom(ctx)
	}
	if !principal.SuperFrom(ctx) {
		return zip.ErrForbidden("alerts: a platform administrator's")
	}
	return nil
}

// alertSender reports whether the request is the alert manager's: a validated
// application credential owned by the platform org.
func alertSender(c *zip.Ctx) bool {
	return principal.Validated(c) && principal.IsApp(c) && principal.Owner(c) == authz.AdminOrg
}

// anonymousAlerts counts deliveries refused for carrying no such credential.
var anonymousAlerts atomic.Uint64

var tokenLoop struct {
	mu   sync.Mutex
	stop context.CancelFunc
}

// startAlertToken keeps the alert manager's credentials file holding a current IAM
// access token for this deployment's machine identity, rewritten before it lapses.
// A deployment with no machine identity, or no run directory, writes nothing.
func startAlertToken(log luxlog.Logger) {
	src := iam.Machine()
	dir := runtimeDir()
	if src == nil || dir == "" {
		host.ObserveAlertDelivery("receiver", "failed")
		log.Warn("alert manager token not kept: no machine identity or run directory")
		return
	}
	path := filepath.Join(dir, alertTokenFile)
	ctx, cancel := context.WithCancel(context.Background())
	tokenLoop.mu.Lock()
	tokenLoop.stop = cancel
	tokenLoop.mu.Unlock()
	go func() {
		var last string
		for {
			wait := time.Minute
			if t, err := src.Token(); err != nil {
				host.ObserveAlertDelivery("receiver", "failed")
				log.Warn("alert manager token not refreshed", "err", err)
				wait = 10 * time.Second
			} else if t.AccessToken != last {
				if err := writeFileAtomic(path, t.AccessToken); err != nil {
					host.ObserveAlertDelivery("receiver", "failed")
					log.Warn("alert manager token not written", "err", err)
				} else {
					last = t.AccessToken
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

func stopAlertToken() {
	tokenLoop.mu.Lock()
	defer tokenLoop.mu.Unlock()
	if tokenLoop.stop != nil {
		tokenLoop.stop()
		tokenLoop.stop = nil
	}
}

// writeFileAtomic replaces path with s, mode 0600, so a reader sees the old token or
// the new one and never a part of either.
func writeFileAtomic(path, s string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
