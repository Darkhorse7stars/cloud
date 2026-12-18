package auto

import (
	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/piece/catalog"
	"hanzo.ai/cloud/script"
)

// The test binary wires the connector catalog exactly as plugin/auto does at
// its composition root, so the catalogue under test is the one production
// serves.
func init() {
	script.Install(catalog.Program, catalog.Programs())
	provider.UsePieces(provider.Pieces{Catalog: catalog.Pieces})
}
