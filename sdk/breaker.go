// Copyright © 2026 Hanzo AI. MIT License.

package cloud

import "hanzo.ai/cloud/sdk/breaker"

// Canonical circuit breaker aliases re-exported from hanzo.ai/cloud/sdk/breaker
// so every subsystem (peer dialing, datastore availability, degraded plugins)
// shares one zero-dependency implementation.
type (
	Breaker       = breaker.Breaker
	BreakerConfig = breaker.Config
	BreakerState  = breaker.State
)

const (
	BreakerClosed   = breaker.Closed
	BreakerOpen     = breaker.Open
	BreakerHalfOpen = breaker.HalfOpen
)

// NewBreaker constructs a canonical circuit breaker.
func NewBreaker(cfg BreakerConfig) *Breaker {
	return breaker.New(cfg)
}
