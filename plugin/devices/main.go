package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/device"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the devices app (/v1/devices — every linked endpoint: a
// person's desktops, phones, tablets, browsers and CLIs, and the org's fleet nodes).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "devices",
		Price:    cloud.Free,
		Use:      device.Use,
		Shutdown: device.Shutdown,
	}}, []string{"devices"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
