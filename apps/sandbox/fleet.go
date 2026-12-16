// Copyright © 2026 Hanzo AI. MIT License.

package sandbox

import (
	"context"
	"encoding/json"
	"strings"

	"hanzo.ai/cloud/client"
	settings "hanzo.ai/cloud/client/settings"
)

// preference is the boundary THIS DEPLOYMENT would rather run, asked of the
// platform's own settings at the moment a sandbox is created.
//
// It was an environment variable, which made the fleet's isolation a value nobody
// could read and a rollout to change: 204 pods restart to answer a question an
// operator should be able to answer in a text field. It is now the same (org,
// product) row every product's config already uses, at admin.hanzo.ai, and the
// next lease reads it.
//
// Asked per lease, not cached. A cache would make the setting mean "eventually",
// and creating a sandbox already talks to the apiserver several times — one call
// over a unix socket is not the cost here. It also keeps the honest property that
// what an operator sees in the field is what the next sandbox gets.
//
// This field remains readable for older installations. Lease admission
// always pins kata-clh, including when settings are absent or stale.
func (r *runtime) preference(ctx context.Context) string {
	out, err := settings.SettingsFleet(ctx, &client.Product{Product: product})
	if err != nil || out == nil {
		return ""
	}
	var doc struct {
		Runtime string `json:"runtime"`
	}
	if json.Unmarshal([]byte(out.Config), &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Runtime)
}

// product is this app's key in the settings store — the name an operator picks in
// the console, spelled once here so the field and the reader cannot drift.
const product = "sandbox"
