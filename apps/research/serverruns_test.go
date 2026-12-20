package research

// serverRuns is a route that exists only in tests. Production has no address that
// takes a run with a number in it; the ledger's tests need runs with arbitrary
// measures, counts and times to hold the rest of the ledger to account, so they
// file them through the same core the scored-run op uses (fileRuns), as the caller
// of the request, with nothing in front of it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// The routes below exist only in tests, in front of the plane ops the eval service
// calls, with the request's caller as the principal the plane would carry.
const (
	serverRuns   = "/server/runs"
	serverScored = "/server/scored"
	serverData   = "/server/data"
)

func mountServerRuns(app *zip.App) {
	app.Post(serverScored, through(func(ctx context.Context, in *client.ResearchScoredIn) (*client.ResearchScoredOut, error) {
		return mountedOps.recordScored(ctx, in)
	}))
	app.Post(serverData, through(func(ctx context.Context, in *client.ResearchCandidateDataIn) (*client.ResearchTrainingSet, error) {
		return mountedOps.candidateData(ctx, in)
	}))
	app.Post(serverRuns, func(ctx context.Context, in *runBatch) (*recordBatch, error) {
		o := mountedOps
		st, org, err := o.orgStore(ctx)
		if err != nil {
			return nil, err
		}
		return o.fileRuns(ctx, st, org, project(ctx), in.Runs, callerFiler(ctx))
	})
}

// through carries a plane op's body over a test route as raw JSON, so the route
// publishes no schema of its own: the op's types are described on the plane, not here.
func through[In, Out any](op func(context.Context, *In) (*Out, error)) func(context.Context, *json.RawMessage) (*json.RawMessage, error) {
	return func(ctx context.Context, body *json.RawMessage) (*json.RawMessage, error) {
		var in In
		if err := json.Unmarshal(*body, &in); err != nil {
			return nil, zip.Errorf(http.StatusBadRequest, "body: %v", err)
		}
		out, err := op(ctx, &in)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		return (*json.RawMessage)(&raw), nil
	}
}

// reportRef is the ref a record holding report has: the digest of its bytes, which
// is how a produced record is named.
func reportRef(report map[string]any) string {
	raw, err := json.Marshal(report)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// serverReport files report the way the eval service files a decontamination
// record: made on the server, marked as its own, and named by its digest. A record
// any caller files is another artifact with another producer, and it counts for
// nothing. It answers the ref.
func serverReport(t *testing.T, report map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	st, err := storeFor(mountedStores, "acme")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	hash, err := mountedOps.fileMadeByEval(context.Background(), st, proj, harnessSubject, ResearchArtifact{Kind: "result", MediaType: "application/json"}, raw, nil)
	if err != nil {
		t.Fatalf("server report: %v", err)
	}
	want := reportRef(report)
	if "sha256:"+hash != want {
		t.Fatalf("server report %s, want %s", hash, want)
	}
	return want
}
