package sandbox

import (
	"fmt"
	"os"
	"strings"
)

const (
	preferred = "kata-fc"
	shared    = "kata-clh"
)

// Firecracker is opt-in for standard scratch leases. A persistent Disk or
// a Zero Trust tunnel with a mounted identity always requires Cloud Hypervisor.
// Determine this from the resolved lease, including deployment defaults.
func leaseClass(volume, network string) string {
	if volume != "" || network != "" || os.Getenv("SANDBOX_KATA_FC") != "true" {
		return shared
	}
	return preferred
}

func requestedClass(volume, network, want string) (string, error) {
	required := leaseClass(volume, network)
	want = strings.TrimSpace(want)
	if want == "" || want == required {
		return required, nil
	}
	if want == preferred && volume != "" {
		return "", fmt.Errorf("runtime %q cannot mount project volume %q, use %s", want, volume, shared)
	}
	return "", fmt.Errorf("runtime %q is not one we run for this lease, use %s", want, required)
}

func leaseSelector(required string) map[string]any {
	selector := map[string]any{"kubernetes.io/os": "linux", "hanzo.ai/" + required: "true"}
	if required == preferred {
		// Even scratch jobs need bounded writable emptyDir with fsGroup 1000.
		// Gate FC nodes on that conformance check before scheduling any work.
		selector["hanzo.ai/kata-fc-emptydir"] = "true"
	}
	return selector
}
