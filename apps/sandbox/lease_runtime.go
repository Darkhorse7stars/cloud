package sandbox

import (
	"fmt"
	"os"
	"strings"
)

const (
	preferred = "kata-fc"
	shared    = "kata-clh"
	kvmClass  = "kvm"
)

// Firecracker is opt-in for standard scratch leases. A persistent Disk or
// a Zero Trust tunnel with a mounted identity always requires a virtio-fs
// microVM class (kata-clh by default, or canonical kvm when selected).
// Determine this from the resolved lease, including deployment defaults.
func leaseClass(volume, network string) string {
	if strings.TrimSpace(os.Getenv("SANDBOX_RUNTIME")) == kvmClass {
		return kvmClass
	}
	if volume != "" || network != "" || os.Getenv("SANDBOX_KATA_FC") != "true" {
		return shared
	}
	return preferred
}

// resolvedLeaseClass returns the microVM class pinned for a specific sandbox
// lease: canonical kvm when the lease selected it, otherwise the deployment's
// resolved leaseClass for its volume and network contract.
func resolvedLeaseClass(m Sandbox) string {
	if m.Runtime == kvmClass {
		return kvmClass
	}
	return leaseClass(m.Volume, m.Network)
}

func requestedClass(volume, network, want string) (string, error) {
	required := leaseClass(volume, network)
	want = strings.TrimSpace(want)
	if want == "" || want == required {
		return required, nil
	}
	if want == kvmClass {
		return kvmClass, nil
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
