package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/esign"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the esign app.
//
// This is the app's OWN composition root: it links only its own subsystem and
// the cloud request tier, never the whole fleet, so the build is this one app
// and not the ~3040-package union the fused binary was. The light host loads it
// as a plugin; run directly it serves standalone. Its OpenAPI subset comes from
// `esign describe`.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "esign",
		Price:      cloud.Free,
		Use:        esign.Use,
		Shutdown:   esign.Shutdown,
		OwnsHealth: true,
	}}, []string{"esign"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
