package confine

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Count is the Recorder the host runs: every refusal is a count by app and kind
// (hanzo_plugin_network_refused_total), and the first of each (app, kind) in a
// minute is a line in the log naming the app. A plugin that keeps trying is a
// number, not a flood of lines.
func Count(log interface{ Warn(msg string, kv ...any) }) Recorder {
	var (
		once    sync.Once
		counter metric.Int64Counter
		mu      sync.Mutex
		last    = map[[2]string]time.Time{}
	)
	return func(r Refusal) {
		once.Do(func() {
			counter, _ = otel.Meter("hanzo.cloud.confine").Int64Counter("hanzo_plugin_network_refused_total",
				metric.WithDescription("Calls a plugin made that its network block refused."))
		})
		if counter != nil {
			counter.Add(context.Background(), 1, metric.WithAttributes(
				attribute.String("app", r.App), attribute.String("kind", r.Kind)))
		}
		k := [2]string{r.App, r.Kind}
		mu.Lock()
		now := time.Now()
		quiet := now.Sub(last[k]) < time.Minute
		if !quiet {
			last[k] = now
		}
		mu.Unlock()
		if !quiet && log != nil {
			log.Warn("plugin network refused: the plugin must reach this through the host", "app", r.App, "call", r.Kind)
		}
	}
}
