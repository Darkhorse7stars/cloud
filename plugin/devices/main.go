package main

import (
	"fmt"
	"os"

	"github.com/hanzoai/cloud/apps/device"
	_ "github.com/hanzoai/cloud/internal/driver"
	_ "github.com/hanzoai/cloud/internal/host"
	"github.com/hanzoai/cloud/sdk"
)

// Standalone entry for the devices app (/v1/devices — linked personal devices:
// desktops, phones, tablets, browsers, and CLIs).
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
