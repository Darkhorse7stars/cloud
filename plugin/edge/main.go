package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/edge"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the edge app (/v1/edge).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name: "edge",
		Use:  edge.Use,
	}}, []string{"edge"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
