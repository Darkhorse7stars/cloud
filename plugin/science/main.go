package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/science"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the science composition app.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "science",
		Price:      cloud.Free,
		OwnsHealth: true,
		Use:        science.Use,
		Shutdown:   cloud.CtxShutdown(science.Shutdown),
	}}, []string{"science"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
