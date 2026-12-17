package sandbox

import "testing"

func TestLeaseClassPolicy(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, c := range []struct{ volume, network, class string }{
		{"", "", "kata-fc"},
		{"project", "", "kata-clh"},
		{"anonymous-disk", "", "kata-clh"},
		{"", "zt", "kata-clh"},
		{"project", "zt", "kata-clh"},
	} {
		for _, ask := range []string{"", "kata-fc", "kata-clh", "visor", "runc", "gvisor", "kata-qemu", "KATA-FC", "unknown"} {
			got, err := requestedClass(c.volume, c.network, ask)
			if ask == "" || ask == c.class {
				if got != c.class || err != nil {
					t.Errorf("%+v %q returned %q %v", c, ask, got, err)
				}
			} else if got != "" || err == nil {
				t.Errorf("%+v accepted %q", c, ask)
			}
		}
		s := leaseSelector(leaseClass(c.volume, c.network))
		if s["kubernetes.io/os"] != "linux" || s["hanzo.ai/"+c.class] != "true" || (s["hanzo.ai/kata-fc-emptydir"] == "true") != (c.class == "kata-fc") {
			t.Errorf("wrong selectors for %+v: %v", c, s)
		}
	}
}

func TestDefaultStaysCLH(t *testing.T) {
	for _, value := range []string{"", "false", "1", "TRUE"} {
		t.Setenv("SANDBOX_KATA_FC", value)
		if c, err := requestedClass("", "", ""); err != nil || c != "kata-clh" {
			t.Fatalf("%q: %q %v", value, c, err)
		}
		if c, err := requestedClass("", "", "kata-fc"); err == nil || c != "" {
			t.Fatalf("%q: FC enabled without opt-in", value)
		}
	}
}
