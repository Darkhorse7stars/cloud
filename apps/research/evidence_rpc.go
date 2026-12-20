package research

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

func exposeEvidence(o ops) {
	cloud.Plane().Post("/research/evidence/record", o.recordEvidence,
		zip.WithOperationID(client.ResearchEvidenceRecord),
		zip.WithSummary("Record a product's experiment outcomes in its own org's durable research store"))
	cloud.Plane().Post("/research/snapshot", o.snapshot,
		zip.WithOperationID(client.ResearchSnapshot),
		zip.WithSummary("Read a visibility-enforced snapshot of canonical research runs, studies, benchmarks, artifacts, and experiments"))
}

// recordEvidence is Record across the peer plane: the tenant always comes from
// the authenticated context. It accepts observations, never probe endpoints.
func (o ops) recordEvidence(ctx context.Context, in *client.ResearchEvidenceIn) (*client.ResearchEvidenceRecorded, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	var exps []Experiment
	if len(in.Experiments) > 4<<20 || json.Unmarshal(in.Experiments, &exps) != nil {
		return nil, zip.ErrBadRequest("experiment evidence must be a bounded JSON array")
	}
	if err := bounded(len(exps), exps); err != nil {
		return nil, err
	}
	for _, e := range exps {
		if e.ID == "" || e.Kind == "" || e.Subject == "" || e.Endpoint != "" {
			return nil, zip.ErrBadRequest("experiment evidence needs id, kind and subject and cannot name an endpoint")
		}
	}
	n, _, err := st.ingest(ctx, in.Project, exps, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "experiment evidence not recorded: %v", err)
	}
	if err := o.shipDurable(org); err != nil {
		return nil, err
	}
	return &client.ResearchEvidenceRecorded{Recorded: n}, nil
}

// snapshot answers a read-only visibility-enforced snapshot of canonical runs,
// studies, benchmarks, artifacts, and experiments over the internal plane.
// Public callers receive ONLY visibility=="public" records filtered by served();
// IncludePrivate requires a validated platform SuperAdmin or org-scoped caller.
func (o ops) snapshot(ctx context.Context, in *client.ResearchSnapshotIn) (*client.ResearchSnapshotOut, error) {
	if in == nil {
		in = &client.ResearchSnapshotIn{}
	}
	targetOrg := strings.TrimSpace(in.Org)
	publicOnly := !in.IncludePrivate

	if in.IncludePrivate {
		isSuper := principal.SuperFrom(ctx)
		callerOrg, hasOrg := principal.OrgFrom(ctx)
		if !isSuper && (!hasOrg || strings.TrimSpace(callerOrg) == "") {
			return nil, zip.ErrForbidden("private research snapshot requires authenticated organization or SuperAdmin")
		}
		if !isSuper && targetOrg != "" && !strings.EqualFold(targetOrg, callerOrg) {
			return nil, zip.ErrForbidden("cannot read private research records for another organization")
		}
		if targetOrg == "" {
			if hasOrg && strings.TrimSpace(callerOrg) != "" {
				targetOrg = callerOrg
			} else {
				targetOrg = "hanzo"
			}
		}
	} else if targetOrg == "" {
		targetOrg = "hanzo"
	}

	empty := &client.ResearchSnapshotOut{
		Org:         targetOrg,
		PublicOnly:  publicOnly,
		Runs:        json.RawMessage("[]"),
		Studies:     json.RawMessage("[]"),
		Benchmarks:  json.RawMessage("[]"),
		Artifacts:   json.RawMessage("[]"),
		Experiments: json.RawMessage("[]"),
	}

	st, ok, err := published(o.s.State.stores, targetOrg)
	if err != nil {
		o.s.Log.Error("research snapshot store open failed", "org", targetOrg, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research store unavailable")
	}
	if !ok {
		return empty, nil
	}

	allRuns, err := st.runs(ctx, runFilter{})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research runs read failed")
	}
	allStudies, err := st.studies(ctx, "", "")
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research studies read failed")
	}
	allBenchmarks, err := st.benchmarks(ctx, "", "")
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research benchmarks read failed")
	}
	allArtifacts, err := st.listArtifacts(ctx, "", "", 0, maxArtifactPage)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research artifacts read failed")
	}
	allExps, err := st.listExperiments(ctx, "", "")
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research experiments read failed")
	}

	runs := allRuns
	studies := allStudies
	benchmarks := allBenchmarks
	artifacts := allArtifacts
	exps := allExps

	if publicOnly {
		prices := tierPrices(ctx)
		pubRuns := make([]Run, 0, len(allRuns))
		pubStudyIDs := map[string]bool{}
		pubBenchIDs := map[string]bool{}
		for _, r := range allRuns {
			if r.Visibility != "public" {
				continue
			}
			s, keep := served(r, prices)
			if !keep {
				continue
			}
			pubRuns = append(pubRuns, s)
			if s.Study != "" {
				pubStudyIDs[s.Study] = true
			}
			if s.Benchmark != "" {
				pubBenchIDs[s.Benchmark] = true
			}
		}

		pubExps := make([]Experiment, 0, len(allExps))
		for _, e := range allExps {
			if e.Visibility != "public" {
				continue
			}
			if base(e.Subject) || base(e.Task) || base(e.ID) {
				continue
			}
			pubExps = append(pubExps, e)
		}

		pubStudies := make([]Study, 0, len(allStudies))
		for _, st := range allStudies {
			if pubStudyIDs[st.ID] {
				pubStudies = append(pubStudies, st)
			}
		}

		pubBenchmarks := make([]ResearchBenchmark, 0, len(allBenchmarks))
		for _, b := range allBenchmarks {
			if pubBenchIDs[b.ID] {
				pubBenchmarks = append(pubBenchmarks, b)
			}
		}

		pubArtifacts := make([]ResearchArtifact, 0, len(allArtifacts))
		for _, a := range allArtifacts {
			if a.Visibility == "public" {
				pubArtifacts = append(pubArtifacts, a)
			}
		}

		runs = pubRuns
		studies = pubStudies
		benchmarks = pubBenchmarks
		artifacts = pubArtifacts
		exps = pubExps
	}

	return &client.ResearchSnapshotOut{
		Org:         targetOrg,
		PublicOnly:  publicOnly,
		Runs:        marshalArray(runs),
		Studies:     marshalArray(studies),
		Benchmarks:  marshalArray(benchmarks),
		Artifacts:   marshalArray(artifacts),
		Experiments: marshalArray(exps),
	}, nil
}

func marshalArray[T any](v []T) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("[]")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("[]")
	}
	return json.RawMessage(b)
}
