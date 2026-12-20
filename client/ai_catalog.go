package client

import "encoding/json"

// AICatalogIn requests the visible public model catalog from the ai subsystem.
type AICatalogIn struct{}

// AICatalogOut carries the visible public model rows as JSON, matching
// GET /v1/models without hidden routes or upstream provider credentials.
type AICatalogOut struct {
	// Models is a JSON array of visible public model entries.
	Models json.RawMessage `json:"models"`
}
