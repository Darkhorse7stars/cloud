// Copyright © 2026 Hanzo AI. MIT License.

package sandbox

import (
	"context"
	"encoding/json"
	"strings"

	"hanzo.ai/cloud/client"
	settings "hanzo.ai/cloud/client/settings"
)

// Legacy settings remain readable. Lease selection ignores these preferences.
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
