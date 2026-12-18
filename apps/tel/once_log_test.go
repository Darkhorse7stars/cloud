package tel

// What a claim the store could not read says to the operator, and under whose name.

import (
	"bytes"
	"context"
	"regexp"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/once"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// A claim tel cannot read is logged under subsystem=tel, as every other line tel logs
// is, so an operator filtering on the subsystem sees it. The process's default logger
// is a buffer with no subsystem of its own: a line that carries one was given it by tel.
func TestAClaimFaultIsLoggedUnderTel(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		var out bytes.Buffer
		was := luxlog.Default()
		luxlog.SetDefault(luxlog.NewWriter(&out))
		defer luxlog.SetDefault(was)

		app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger()})
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		if err := Use(app, cloud.Deps{MasterKey: testMaster}); err != nil {
			t.Fatalf("Use: %v", err)
		}
		defer func() { _ = Shutdown() }()

		// With the database closed, every claim fails to be read.
		if err := mounted.State.store.db.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := once.Do(context.Background(), mounted.State.store.keys, once.Act{Kind: "call", Done: "placed"},
			"acme", "k1", "facts",
			func(string) (*Call, error) { return nil, nil },
			func() (*Call, string, error) {
				t.Error("the act ran under a claim that could not be read")
				return nil, "", nil
			})
		if err == nil {
			t.Fatal("a claim that could not be read was answered as if it had been")
		}
		logged := out.String()
		if !regexp.MustCompile(`"subsystem"\s*:\s*"tel"`).MatchString(logged) {
			t.Errorf("the claim fault is not logged under subsystem=tel: %s", logged)
		}
		if !regexp.MustCompile(`once: claim not read`).MatchString(logged) {
			t.Errorf("the claim fault was not logged at all: %s", logged)
		}
	})
}
