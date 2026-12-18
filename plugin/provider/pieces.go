package main

import (
	"context"
	"errors"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/piece/catalog"
	"hanzo.ai/cloud/script"
)

// The connector catalog, wired in THIS composition root because this is the
// process that connects and runs connectors: it holds every org's credential,
// so it is the one place a piece's action may run and a piece's own credential
// check may run against a pasted key. The data (piece/catalog) is linked here
// and by the automation engine, and by nothing else in the fleet.
//
// The file is parsed beside the rest of the boot (go catalog.Load), not before
// it: the socket the host waits on opens while the pieces decode, and the
// registry takes them when the app first mounts.
func init() {
	go catalog.Load()
	script.Install(catalog.Program, catalog.Programs())
	provider.UsePieces(provider.Pieces{
		Catalog: catalog.Pieces,
		Logo:    catalog.Logo,
		Run:     script.Run,
		Check: func(ctx context.Context, id, kind string, auth any) (bool, error) {
			err := script.Validate(ctx, id, kind, auth)
			if errors.Is(err, script.ErrNoCheck) {
				return false, nil
			}
			return true, err
		},
	})
}
