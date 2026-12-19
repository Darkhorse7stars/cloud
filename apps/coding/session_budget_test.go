package coding

import (
	"context"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

func TestPlaneSessions_OpenOnWithBudgetPropagatesOverPlane(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))

	var got *client.SessionOpenIn
	app := zip.New(zip.Config{AppName: "agent", DisableStartupMessage: true})
	app.Post("/agents/session/open",
		func(_ context.Context, in *client.SessionOpenIn) (*client.SessionOpened, error) {
			cp := *in
			got = &cp
			return &client.SessionOpened{SessionID: "sess_budget_wire_1"}, nil
		}, zip.WithOperationID(client.AgentsSessionOpen))

	plane.Bind()
	go func(path string) { _ = app.Listen(path) }(zip.SocketPath("agent"))
	t.Cleanup(func() { _ = app.Shutdown() })
	waitListening(t, "agent")

	id, err := openSessionWithBudget(context.Background(), planeSessions{}, "acme", "u1", "agent_zen7", "title", "", "", 500_000)
	if err != nil {
		t.Fatalf("openSessionWithBudget: %v", err)
	}
	if id != "sess_budget_wire_1" {
		t.Fatalf("session id = %q, want sess_budget_wire_1", id)
	}
	if got == nil || got.BudgetMicroUSD != 500_000 || got.Agent != "agent_zen7" || got.Org != "acme" {
		t.Fatalf("plane received %+v, want budget_micro_usd=500000 agent=agent_zen7 org=acme", got)
	}
}
