package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/zoo"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the /v1/zoo embedded plugin (for opt-in distributed
// deployments and build-time OpenAPI projection).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "zoo",
		Price:      cloud.Free,
		OwnsHealth: true,
		Use:        zoo.Use,
		Shutdown:   cloud.CtxShutdown(zoo.Shutdown),
	}}, []string{"zoo"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
