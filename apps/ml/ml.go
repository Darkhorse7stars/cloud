package ml

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/cloud/k8s"

	"hanzo.ai/cloud/fleet"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// GroupVersionResources for the managed CRD (+ the cluster-scoped runtime).
// These are the single source of truth for the wire identity of each resource; a
// typo here silently breaks every call, so they are asserted in the tests.
var (
	isvcGVR = schema.GroupVersionResource{Group: "serving.kserve.io", Version: "v1beta1", Resource: "inferenceservices"}
	// runtimeGVR is the CLUSTER-SCOPED ClusterServingRuntime — the thing an
	// InferenceService actually runs ON. It is not a second managed resource: this
	// subsystem never creates or reads one on a tenant's behalf (a tenant names a
	// runtime in its own spec, or kserve matches one by model format). It is here
	// because the serving plane's CAPACITY is a fact only this coordinate answers,
	// and health has to state it — see health.
	runtimeGVR = schema.GroupVersionResource{Group: "serving.kserve.io", Version: "v1alpha1", Resource: "clusterservingruntimes"}
)

// resourceKind binds a GVR to the apiVersion/kind strings needed to build an
// unstructured object on create. One value per user-facing resource family.
type resourceKind struct {
	gvr        schema.GroupVersionResource
	apiVersion string
	kind       string
}

var modelKind = resourceKind{isvcGVR, "serving.kserve.io/v1beta1", "InferenceService"}

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "hanzo-cloud"
	orgLabel       = "hanzo.ai/org"
	projectLabel   = "hanzo.ai/project" // org SUB-SCOPE; stamped only for a non-default project
	nsPrefix       = "ml-"
	predictBodyCap = 32 << 20 // 32 MiB ceiling on a predictor response read
	predictTimeout = 5 * time.Minute
)

// nameRE constrains a user-supplied resource name to a DNS-1123 label (the
// shape every CR metadata.name must satisfy). Validated at the boundary; it is
// the injection guard for the path/object name.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// orgRE constrains the gateway-minted org slug. Strict (no lossy folding) so
// "ml-"<org> stays a valid DNS-1123 label (<=63 chars: "ml-" + <=42). An org
// holding kube.Delimiter passes it and derives no namespace (tenantNS).
var orgRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$`)

// projectRE constrains the org SUB-SCOPE (X-Project-Id) that suffixes the tenant
// namespace to a DNS-1123 label — the SAME slug shape projects enforces — so the
// suffix is always a valid label segment with no lossy fold. A non-conforming
// project (e.g. an opaque id) is REFUSED, never folded; the default project adds no
// suffix, so this gates only the non-default case. A project may hold "--": it is
// everything after the FIRST delimiter, and the org before it holds none. The
// composed "ml-"<org>"--"<project> is length-checked against the 63-char label
// ceiling in tenantNS.
var projectRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// computeFeeEnvPrefix is the operator knob for the per-create compute fee. The
// effective fee is cloud.ResourceFeeCents(computeFeeEnvPrefix, kind): a per-kind
// override (e.g. CLOUD_COMPUTE_FEE_CENTS_INFERENCESERVICE=…) wins over the global
// CLOUD_COMPUTE_FEE_CENTS, else the $1.00 default. Set a kind to 0 to make it
// free (and therefore un-gated).
//
// This is the create/deploy fee. A served model's ongoing GPU-hour cost
// (hanzo-inc/pricing-v1 infrastructure.compute centsPerHour) is billed by REUSING
// s.State.bill.Meter with a runtime-derived amount from a future usage watcher — never
// fabricated here.
const computeFeeEnvPrefix = "CLOUD_COMPUTE_FEE_CENTS"

// state is ml's own data; shared deps live in the embedded cloud.Base. The billing
// meter is kept here (not in Base.Bill) because its commerce product label is
// "compute", NOT the subsystem name "ml".
type state struct {
	dyn     dynamic.Interface // in-cluster (home) client; nil when unresolved (fail-closed)
	initErr string            // why dyn is nil, surfaced by health
	hc      *http.Client      // predictor data-plane client (inference latency)
	// bill is the shared per-org resource gate+meter (reuses deps.Metering, the
	// one commerce client). A nil meter makes Authorize allow and Record a no-op.
	bill *cloud.Meter
	// fleet is the shared per-org BYO-cluster registry (owned by the visor fleet
	// surface). dynForOrg federates ML serving onto the org's registered cluster
	// via it; a nil/empty registry => serving stays on the home in-cluster client.
	fleet *fleet.Registry
	// holders is bind's view of who holds each ML namespace (cachedHolder).
	holders nsHolders
}

// Mount wires the /v1/ml/* surface onto app per HIP-0106. The
// "compute"-product meter, the k8s client bring-up and the shared fleet registry
// make this a direct construction (cloud.NewBase), not cloud.Use.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("ml: nil app")
	}

	s := &cloud.Service[state]{
		Base:  cloud.NewBase(deps, "ml"),
		State: state{hc: &http.Client{Timeout: predictTimeout}, bill: cloud.NewMeter(deps, "compute")},
	}
	if dyn, err := newDynamic(); err != nil {
		s.State.initErr = err.Error()
		s.Log.Warn("kubernetes client unavailable; ml endpoints will fail closed", "err", err)
	} else {
		s.State.dyn = dyn
	}
	// Shared BYO-cluster registry (registration surface is the visor fleet at
	// /v1/compute/clusters; ml only READS it to federate serving onto the org's cluster).
	s.State.fleet = fleet.New(deps.KMS, s.Log)

	mount(s, app)
	s.Log.Info("ml surface mounted", "k8s", s.State.dyn != nil, "brand", cloud.Brand(), "env", cloud.Env())
	return nil
}

// mount registers the surface on app. It is separate from Mount because Mount
// BUILDS the state — a Kubernetes client from whatever config the process can
// resolve — and the routes do not care where the state came from. Splitting the
// two lets a test pin the state (a fake client, or a deliberately nil one) and
// exercise the ROUTES, instead of asserting a wire that depends on whether the
// box running the suite happens to have a kubeconfig.
func mount(s *cloud.Service[state], app cloud.Router) {
	// ONE group, for the one top-level noun this subsystem owns, so each op's path
	// is the group's prefix composed with its leaf — the identity every projection
	// keys on, and the composition cmd/zipdoc resolves the same way (zip v1.18.3+),
	// which is what carries the prose in typed.go to the document and the MCP tool
	// list.
	//
	// cloud.Bridge is not installed here: the composer owns it — the fused host
	// installs it once at its root, and the plugin constructor does the same for a
	// plugin program. tenantFrom still reads the request that install parks on the
	// context.
	// One `g := <router>.Group("/prefix")` per line: cmd/zipdoc resolves a group's
	// prefix by reading that exact assignment form, and it FAILS the generate rather
	// than filing prose under a path that does not exist — so a tuple assignment
	// costs the doc comments below, silently, in both the document and the MCP tool
	// list.
	o := ops{s: s}

	gml := app.Group("/v1/ml")
	// Models (kserve InferenceService).
	gml.Get("/models", o.listModels)
	gml.Post("/models", o.createModel, zip.WithStatus(http.StatusCreated))
	gml.Get("/models/:name", o.getModel)
	// UNTYPED BY DESIGN — an opaque RFC 7386 merge patch, relayed VERBATIM to the
	// Kubernetes API. A typed In would re-encode it, and re-encoding a merge patch
	// changes what it means (an integer round-trips through float64).
	gml.Raw(http.MethodPatch, "/models/:name", patch(s, modelKind))
	gml.Delete("/models/:name", o.deleteModel)
	// UNTYPED BY DESIGN — a verbatim proxy: the predictor's own status code, body
	// bytes and Content-Type are returned unchanged, which no typed Out can carry.
	gml.Raw(http.MethodPost, "/models/:name/predict", cloud.Handle(s, predict))

	// Real-probe health. The subsystem registers with cloud.HealthOwner, so
	// serve.go skips its generic auto-health and this owns the probe, reporting
	// ACTUAL k8s reachability + CRD presence.
	//
	// UNTYPED BY DESIGN — it answers 503 carrying the degraded REPORT as its body
	// (status/k8s/error/crds + the serving plane's runtime count), which is the
	// point of a real probe. A typed op can only reach a non-2xx by returning an
	// error, and zip renders that as its own envelope, dropping the report.
	gml.Raw(http.MethodGet, "/health", health(s, "ml", runtimeGVR, isvcGVR))
}

// The prose for the four routes above that are untyped BY DESIGN. Their reasons
// are stated at each registration, and they share one consequence: zipdoc lifts
// prose from a typed handler's doc comment, and none of these is one — so without
// a Describe each publishes an operationId and nothing else. Declared beside the
// wire facts they belong to.
func init() {
	// --- create: the one that carries the in-band billing denial ---
	spec.Describe("/v1/ml/models", http.MethodPost,
		"Deploy an inference model",
		"Deploys a model into the caller's own tenant namespace and answers the created "+
			"resource, 201. The spec is the kserve InferenceService spec, relayed as given, so "+
			"anything kserve serves is deployable here without this layer knowing what it "+
			"is.\n\n"+
			"THE BALANCE GATE RUNS FIRST, before a namespace or a resource exists, so an "+
			"unfunded org cannot start GPU compute and then be billed for it. It fails CLOSED: "+
			"a commerce that cannot be reached refuses rather than admits. The refusal carries "+
			"the fleet's nested error body — the 402 shape a funded-balance client already "+
			"parses — which is precisely why this route is not a typed op. On success the "+
			"submission fee is debited from the caller org's own ledger, asynchronously and "+
			"best-effort; ongoing GPU-hour cost is metered elsewhere.\n\n"+
			"The tenant namespace is derived from the VALIDATED org and project — never from a "+
			"field — and the mapping is injective in both, so two tenants can never land in "+
			"one namespace. An unvalidated caller is refused before any of that. The name must "+
			"be a DNS-1123 label; a name already taken in the tenant's namespace is a 409.")

	// --- the verbatim merge patch ---
	spec.Describe("/v1/ml/models/:name", http.MethodPatch,
		"Change a deployed model in place",
		"Applies a JSON merge patch to one of the caller org's deployed models and answers "+
			"the updated resource — the way to change a model's image, replica count or "+
			"resource requests without tearing the deployment down.\n\n"+
			"The body is relayed to Kubernetes VERBATIM. That is deliberate and it is why this "+
			"route is not a typed op: re-encoding a merge patch changes what it means, because "+
			"an integer that round-trips through a generic decoder comes back a float. Merge-"+
			"patch semantics apply as written — a null removes a field, and a list is replaced "+
			"whole rather than merged.\n\n"+
			"Scoped to the caller's own tenant namespace, resolved from the validated org and "+
			"project; a name the caller's tenant does not hold is a 404, never another "+
			"tenant's resource. An empty body is refused, and a patch Kubernetes rejects comes "+
			"back 422 with its reason rather than being silently dropped.")

	// --- the inference proxy ---
	spec.Describe("/v1/ml/models/:name/predict", http.MethodPost,
		"Run inference against one of your deployed models",
		"Sends the request body to the named model's predictor and answers the predictor's "+
			"reply — its status code, its body bytes and its Content-Type, all unchanged. This "+
			"is the inference call itself, not a description of one.\n\n"+
			"VERBATIM IS THE CONTRACT, and it is why this route is not a typed op: a model-"+
			"side error has to surface as the model's own error, not as this layer's "+
			"paraphrase of it. The body shape is the kserve v2 inference protocol's, which "+
			"means the runtime decides it, not this API. The v2 model name defaults to the "+
			"resource name — kserve's single-model convention — and a multi-model runtime "+
			"selects one with the `model` query parameter.\n\n"+
			"A model that exists but has no serving address yet answers 503 'not ready' rather "+
			"than a confusing connection error: deployed is not the same as serving. Scoped to "+
			"the caller's own tenant namespace from the validated org and project, so a name "+
			"another tenant owns is simply a 404. The predictor's response body is read up to "+
			"a fixed ceiling.")

	// --- the real probe ---
	spec.Describe("/v1/ml/health", http.MethodGet,
		"Whether model serving can actually work right now",
		"Reports whether the model-serving plane is genuinely usable: that the Kubernetes "+
			"API answers, that the InferenceService CRD is actually served by this cluster, "+
			"and that the cluster holds at least one serving runtime to run a model ON. It is "+
			"a REAL probe, not status theatre — it makes a live call rather than reporting a "+
			"flag set at boot.\n\n"+
			"200 only when everything checks out. Otherwise 503 CARRYING THE REPORT — which "+
			"component failed, and the real error — and that body is the reason this is not a "+
			"typed op: a typed op reaches a non-2xx by returning an error, and the envelope "+
			"that produces would drop exactly the detail the probe exists to deliver.\n\n"+
			"The runtime count is reported as its own field and is a SEPARATE fact from the "+
			"CRD being served: a cluster with the CRD but no runtime accepts a deploy and then "+
			"never schedules it, so reporting only the CRD would answer 200 while every model "+
			"hangs. A runtime list this service cannot read reports the read error instead of a "+
			"count, because a missing grant is a broken probe and not an empty cluster.\n\n"+
			"It answers about the cluster, not about a tenant, so it takes no org and reveals "+
			"no tenant data. A cluster with no kserve CRD reports degraded honestly rather "+
			"than failing later at the first deploy.")
}

// ── CRUD ─────────────────────────────────────────────────────────────────────
//
// list, get and delete are TYPED ops — see typed.go. What remains here is the
// routes whose wire a typed op cannot state: create (the in-band billing denial)
// and patch (the verbatim merge patch), plus the predict proxy and the real
// health probe below.

func patch(s *cloud.Service[state], k resourceKind) zip.Handler {
	return func(c *zip.Ctx) error {
		if err := ready(s); err != nil {
			return err
		}
		ns, _, _, err := tenant(s, c)
		if err != nil {
			return err
		}
		body := c.Body()
		if len(body) == 0 {
			return zip.ErrBadRequest("empty patch body (send a JSON merge patch)")
		}
		out, err := s.State.dyn.Resource(k.gvr).Namespace(ns).Patch(c.Context(), reqName(c), k8stypes.MergePatchType, body, metav1.PatchOptions{})
		if err != nil {
			switch {
			case apierrors.IsNotFound(err):
				return zip.ErrNotFound(k.kind + " not found")
			case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
				return zip.Errorf(http.StatusUnprocessableEntity, "patch rejected by kubernetes: %v", err)
			default:
				return k8sErr(s, k, "patch", err)
			}
		}
		return c.JSON(http.StatusOK, view(out, true))
	}
}

// ── leaf surfaces ────────────────────────────────────────────────────────────

// predict proxies the request body to the model's kserve v2 data plane. The v2
// model name defaults to the InferenceService name (kserve's single-model
// convention) and may be overridden with ?model=. The predictor's status + body
// are returned verbatim so a model-side error surfaces honestly.
func predict(s *cloud.Service[state], c *zip.Ctx) error {
	if err := ready(s); err != nil {
		return err
	}
	ns, _, _, err := tenant(s, c)
	if err != nil {
		return err
	}
	name := reqName(c)
	obj, err := s.State.dyn.Resource(isvcGVR).Namespace(ns).Get(c.Context(), name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return zip.ErrNotFound("model not found")
		}
		return k8sErr(s, modelKind, "get", err)
	}
	addr := internalURL(obj)
	if addr == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "model %q is not ready (no serving address yet)", name)
	}
	model := strings.TrimSpace(c.Query("model"))
	if model == "" {
		model = name
	}
	target := strings.TrimRight(addr, "/") + "/v2/models/" + model + "/infer"

	// The span opens here, after the model is resolved and immediately before the
	// call it measures, so it times the inference rather than the lookup that chose
	// it. It carries no gen_ai attributes: this is the kserve v2 inference protocol,
	// which has no prompt and no tokens, and the llmobs views select on gen_ai.system
	// — a predictor admitted there would be read as a chat model that answered nothing.
	ctx, span := tracer().Start(c.Context(), "ml.infer", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("ml.model", model),
			attribute.String("ml.namespace", ns),
		))
	defer span.End()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(c.Body()))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "build request")
		return zip.Errorf(http.StatusInternalServerError, "build predict request: %v", err)
	}
	ct := c.Header("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	resp, err := s.State.hc.Do(req)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "data plane unreachable")
		return zip.Errorf(http.StatusBadGateway, "predict: model data plane unreachable: %v", err)
	}
	defer resp.Body.Close()
	// The predictor's own status travels back to the caller untouched, so it is the
	// span's outcome too: an inference the model refused is a failure here, not a
	// success that happens to carry an error body.
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	if resp.StatusCode >= http.StatusBadRequest {
		span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
	}
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, predictBodyCap))
	if respCT := resp.Header.Get("Content-Type"); respCT != "" {
		c.SetHeader("Content-Type", respCT)
	}
	return c.Bytes(resp.StatusCode, rb)
}

// tracer is a function rather than a package-level var because a var is evaluated at
// init, before the composition root installs the global provider — every span built
// from one would be a no-op recorded nowhere.
func tracer() trace.Tracer { return otel.Tracer("hanzo.ai/cloud/ml") }

// health is a REAL probe: it verifies the API server is reachable, that the
// subsystem's CRDs are served, and — where the plane has one — that it holds the
// CAPACITY to run what it accepts. 200 only when everything is ok; 503 + the real
// reason otherwise (never status-theater).
//
// `capacity` names a cluster-scoped resource this plane needs at least ONE of, or
// is the zero GVR for a plane with no such fact. A served CRD is not capacity:
// kserve admits an InferenceService whose model format no ClusterServingRuntime
// supports and simply never schedules it, so a probe that reads only "is the CRD
// served" answers 200 while every deploy hangs. Purging the last runtime is a
// legitimate operator act; doing it INVISIBLY is what this clause forbids.
func health(s *cloud.Service[state], name string, capacity schema.GroupVersionResource, gvrs ...schema.GroupVersionResource) zip.Handler {
	return func(c *zip.Ctx) error {
		res := map[string]any{"service": name, "status": "ok"}
		if s.State.dyn == nil {
			res["status"], res["k8s"], res["error"] = "degraded", false, s.State.initErr
			return c.JSON(http.StatusServiceUnavailable, res)
		}
		ctx := c.Context()
		if _, err := s.State.dyn.Resource(k8s.Namespaces).List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
			res["status"], res["k8s"], res["error"] = "degraded", false, err.Error()
			return c.JSON(http.StatusServiceUnavailable, res)
		}
		res["k8s"] = true
		crds := map[string]bool{}
		allOK := true
		for _, g := range gvrs {
			_, err := s.State.dyn.Resource(g).Namespace(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{Limit: 1})
			crds[g.Resource] = err == nil
			if err != nil {
				allOK = false
			}
		}
		res["crds"] = crds
		// The two failures here are DIFFERENT states and are reported as different
		// values, because they call for different operator acts: an unreadable list
		// (no RBAC, group not served) is a broken probe, and a readable EMPTY list is
		// a plane with nothing to serve on. Folding either into the other would let a
		// missing grant read as "no capacity" — or worse, the reverse.
		if capacity.Resource != "" {
			list, err := s.State.dyn.Resource(capacity).List(ctx, metav1.ListOptions{})
			switch {
			case err != nil:
				res[capacity.Resource], allOK = err.Error(), false
			default:
				res[capacity.Resource] = len(list.Items)
				if len(list.Items) == 0 {
					allOK = false
				}
			}
		}
		if !allOK {
			res["status"] = "degraded"
			return c.JSON(http.StatusServiceUnavailable, res)
		}
		return c.JSON(http.StatusOK, res)
	}
}

// ── tenancy + k8s plumbing ───────────────────────────────────────────────────

// tenant resolves the namespace a request's ML scope lives in, from the
// gateway-minted identity. The validation and the derivation are pure and live
// in tenantNS; bind reads the cluster for the one fact a name cannot carry —
// which scope a namespace was created for. The returned project is the validated
// sub-scope (DefaultProject for a single-project caller), used for resource
// labels and the BYO-cluster federation shard.
//
// It takes the REQUEST and nothing else: the tenant is a fact about the caller,
// not about the service. tenantFrom (typed.go) is the same answer for a typed op,
// which reaches the request through cloud.Bridge.
func tenant(s *cloud.Service[state], c *zip.Ctx) (ns, org, project string, err error) {
	if !principal.Validated(c) {
		// No validated principal — any X-Org-Id is a claim. Refuse before
		// mapping to a per-org k8s namespace (provisions/reads ML resources).
		return "", "", "", principal.Unauthenticated()
	}
	sc, err := tenantNS(c.Org(), principal.Project(c), principal.Super(c))
	if err != nil {
		return "", "", "", err
	}
	ns, err = bind(s, c.Context(), sc)
	return ns, sc.org, sc.project, err
}

// mlScope is a caller's validated ML scope and the two names it can live under.
type mlScope struct {
	org, project string
	// ns is the namespace the platform derives for the scope (kube.ML), and why
	// says why there is none when ns is empty.
	ns  string
	why error
	// legacy is the name the same scope was given before the map was injective,
	// ml-<org>[-<project>]: identical to ns for a default project, and "" where
	// it could never have been a namespace.
	legacy string
}

// tenantNS validates a gateway org slug + project sub-scope and derives its
// namespaces. Empty org is rejected unless admin (literal "admin" bucket). The
// org must already match orgRE and the project projectRE: a name in any other
// spelling is refused, never lowercased or trimmed onto the namespace of the
// name it folds to.
//
// THE DERIVATION IS kube.ML, AND IT IS INJECTIVE. The default project keeps
// ml-<org>, byte-identical to before; another project is ml-<org>--<project>.
// It used to be ml-<org>-<project>, which org acme's project foo and org
// acme-foo's default project BOTH spelled ml-acme-foo — one namespace, two
// tenants, each reading and writing the other's models.
func tenantNS(rawOrg, rawProject string, isAdmin bool) (sc mlScope, err error) {
	org := rawOrg
	switch {
	case org == "" && isAdmin:
		org = "admin" // literal admin bucket
	case org == "":
		// Not principal.Refused: this is a pure function over strings and cannot
		// see whether anybody was attested, so it says only the half it knows.
		// Claiming the other would be the same misdirection in a new place.
		return mlScope{}, zip.ErrForbidden("an org scope is required")
	case !orgRE.MatchString(org):
		return mlScope{}, zip.ErrForbidden("invalid org identifier")
	}
	sc = mlScope{org: org, project: principal.DefaultProject, legacy: nsPrefix + org}
	if !principal.IsDefaultProject(rawProject) {
		sc.project = rawProject
		if !projectRE.MatchString(sc.project) {
			return mlScope{}, zip.ErrForbidden("invalid project identifier")
		}
		sc.legacy += "-" + sc.project
	}
	if len(sc.legacy) > 63 {
		sc.legacy = ""
	}
	ns, ok := kube.ML(org, sc.project)
	switch {
	case !ok:
		sc.why = zip.ErrForbidden(`an org whose name holds "` + kube.Delimiter + `" gets no new ML namespace: the delimiter would read it as another org's project`)
	case len(ns) > 63:
		sc.why = zip.ErrForbidden("org and project together exceed the 63-char kubernetes namespace limit")
	default:
		sc.ns = ns
	}
	return sc, nil
}

// held is the scope a namespace was created for; the zero value is a namespace
// that does not exist.
type held struct{ org, project string }

// errHeld refuses a derived name an earlier scope already holds. It names no
// other org: the caller learns only that its own name is taken.
var errHeld = zip.Errorf(http.StatusConflict,
	"this scope's ML namespace is held by another scope from before ML namespaces were injective; an operator must migrate it")

// bind resolves the namespace a scope uses, reading who holds each candidate off
// the namespace's own labels (ensureNamespace stamps them on create), through
// cachedHolder rather than one read per request.
//
// KEEPING LIVE NAMESPACES WORKING IS THE LEGACY BRANCH. A namespace created
// under the old ml-<org>-<project> name keeps serving the scope its labels name,
// so no live model moves and nothing is migrated to keep it running; it serves
// no other scope, so the collision cannot be inherited. Every other scope gets
// the derived name, and one an earlier scope holds is refused, never shared.
// Migrating a legacy namespace (recreate its models under the derived name,
// delete the old one) retires the branch for that scope.
func bind(s *cloud.Service[state], ctx context.Context, sc mlScope) (string, error) {
	want := held{sc.org, sc.project}
	var h held
	if sc.legacy != "" {
		var err error
		if h, err = cachedHolder(s, ctx, sc.legacy); err != nil {
			return "", err
		}
		// A legacy name this scope does not derive itself can pass to the org
		// it spells (a migration deletes it, that org recreates it), so it is
		// served only once the cluster confirms the holder.
		if h == want && sc.legacy != sc.ns {
			if h, err = holder(s, ctx, sc.legacy); err != nil {
				return "", err
			}
		}
		if h == want {
			return sc.legacy, nil
		}
	}
	if sc.ns == "" {
		return "", sc.why
	}
	if sc.ns != sc.legacy {
		var err error
		if h, err = cachedHolder(s, ctx, sc.ns); err != nil {
			return "", err
		}
	}
	if h != (held{}) && h != want {
		return "", errHeld
	}
	return sc.ns, nil
}

// nsListTTL bounds how stale bind's view of the ML namespaces may be.
const nsListTTL = 30 * time.Second

// nsHolders is every ML namespace's holder from one List, shared by all callers
// and re-read once nsListTTL has passed.
type nsHolders struct {
	mu sync.Mutex
	at time.Time
	m  map[string]held
}

// cachedHolder is holder answered from nsHolders, so a request on a name its
// scope derives reads no namespace of its own off the API server. A namespace
// made since the last List reads as absent, which grants nothing: a derived
// name is the asking scope's own because the map is injective, bind confirms a
// legacy name live before serving it, and ensureNamespace reads the holder live
// again before it writes.
// The lock spans the List, so concurrent callers wait for one List rather than
// each sending their own.
func cachedHolder(s *cloud.Service[state], ctx context.Context, ns string) (held, error) {
	c := &s.State.holders
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || time.Since(c.at) >= nsListTTL {
		list, err := s.State.dyn.Resource(k8s.Namespaces).List(ctx, metav1.ListOptions{})
		if err != nil {
			s.Log.Error("k8s op failed", "op", "list", "resource", "namespaces", "err", err)
			return held{}, zip.Errorf(http.StatusBadGateway, "ml: could not read tenant namespaces: %v", err)
		}
		m := make(map[string]held)
		for i := range list.Items {
			if strings.HasPrefix(list.Items[i].GetName(), nsPrefix) {
				m[list.Items[i].GetName()] = holderOf(&list.Items[i])
			}
		}
		c.m, c.at = m, time.Now()
	}
	return c.m[ns], nil
}

// holder reads which scope namespace ns was created for, live.
func holder(s *cloud.Service[state], ctx context.Context, ns string) (held, error) {
	obj, err := s.State.dyn.Resource(k8s.Namespaces).Get(ctx, ns, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return held{}, nil
	case err != nil:
		s.Log.Error("k8s op failed", "op", "get", "resource", "namespaces", "err", err)
		return held{}, zip.Errorf(http.StatusBadGateway, "ml: could not read tenant namespace: %v", err)
	}
	return holderOf(obj), nil
}

// holderOf is the scope a namespace object's labels name. A namespace with no
// org label predates them and was made under the old map, where a name with
// no labels reads only as the default project of the org it spells.
func holderOf(obj *unstructured.Unstructured) held {
	l := obj.GetLabels()
	if org := l[orgLabel]; org != "" {
		return held{org, cmp.Or(l[projectLabel], principal.DefaultProject)}
	}
	return held{strings.TrimPrefix(obj.GetName(), nsPrefix), principal.DefaultProject}
}

// ensureNamespace idempotently creates the tenant namespace before the first
// resource lands in it, and refuses one that another scope holds: bind read the
// holder, and this is the write path asking again at the moment it writes.
func ensureNamespace(s *cloud.Service[state], ctx context.Context, ns, org, project string) error {
	want := held{org, project}
	obj, err := s.State.dyn.Resource(k8s.Namespaces).Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		if holderOf(obj) != want {
			return errHeld
		}
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	labels := map[string]any{managedByLabel: managedByValue, orgLabel: org}
	if !principal.IsDefaultProject(project) {
		labels[projectLabel] = project
	}
	obj = &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":   ns,
			"labels": labels,
		},
	}}
	if _, err := s.State.dyn.Resource(k8s.Namespaces).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		h, err := holder(s, ctx, ns)
		if err != nil {
			return err
		}
		if h != want {
			return errHeld
		}
	}
	return nil
}

func ready(s *cloud.Service[state]) error {
	if s.State.dyn == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "ml: kubernetes client not configured: %s", s.State.initErr)
	}
	return nil
}

// k8sErr maps a raw API error to an honest gateway-level error. RBAC denials
// name the missing access so the operator knows exactly what to grant the
// cloud-api service account.
func k8sErr(s *cloud.Service[state], k resourceKind, op string, err error) error {
	s.Log.Error("k8s op failed", "op", op, "kind", k.kind, "resource", k.gvr.Resource, "err", err)
	if apierrors.IsForbidden(err) {
		return zip.Errorf(http.StatusBadGateway,
			"%s %s: kubernetes RBAC denied (cloud-api service account needs %s on %s.%s): %v",
			op, k.kind, op, k.gvr.Resource, k.gvr.Group, err)
	}
	return zip.Errorf(http.StatusBadGateway, "%s %s failed: %v", op, k.kind, err)
}

// mlTokenFileEnv names a mounted `cloud-ml` ServiceAccount token. When it is set
// (and readable) the ML control plane authenticates to the API server as the
// dedicated cloud-ml identity — decomplected from the pod's own cloud-api SA — so
// ML's KServe cluster reach is never inherited by the product-API path
// (least privilege; blast-radius separation). See universe
// infra/k8s/cloud/ml-rbac.yaml (the cloud-ml ClusterRoleBinding grants the
// cloud-ml ServiceAccount its ML cluster role).
const mlTokenFileEnv = "HANZO_ML_TOKEN_FILE"

// clientQPS and clientBurst rate-limit the one client every tenant's ML calls
// share. client-go's defaults (5 and 10) would queue every tenant behind any one
// busy tenant.
const (
	clientQPS   = 50
	clientBurst = 100
)

// newDynamic builds the dynamic client. In-cluster it authenticates as the
// dedicated cloud-ml identity when HANZO_ML_TOKEN_FILE points at a mounted
// cloud-ml token, otherwise as the pod's own in-cluster SA. Falls back to
// KUBECONFIG / ~/.kube/config for local/dev.
func newDynamic() (dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
		cfg, err = cc.ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("no in-cluster config and no kubeconfig: %w", err)
		}
	} else if tokenFile := env.Or(mlTokenFileEnv, ""); tokenFile != "" {
		// Re-scope the in-cluster client to the mounted cloud-ml token: keep the
		// API server host + CA discovered in-cluster, swap ONLY the identity.
		// Fail closed if the configured token is missing — never silently fall
		// back to the broader cloud-api SA.
		if _, statErr := os.Stat(tokenFile); statErr != nil {
			return nil, fmt.Errorf("%s=%q not readable: %w", mlTokenFileEnv, tokenFile, statErr)
		}
		cfg.BearerToken = ""
		cfg.BearerTokenFile = tokenFile
	}
	cfg.UserAgent = "hanzo-cloud-ml"
	cfg.QPS, cfg.Burst = clientQPS, clientBurst
	return dynamic.NewForConfig(cfg)
}

// ── pure helpers ─────────────────────────────────────────────────────────────

// normName is the ONE normalisation of a caller-supplied resource name: lowered
// and trimmed to the DNS-1123 label a CustomResource's metadata.name must be. The
// untyped handlers read it off the path param, a typed op off its In field, and
// both land on this function so the two cannot drift.
func normName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

func reqName(c *zip.Ctx) string { return normName(c.Param("name")) }

// labelsFor stamps the managed-by + tenant-org(+project) labels onto a create. The
// org label is set LAST (after any user labels) so a caller can never override the
// tenant boundary marker; the project label is stamped only for a non-default
// project (attribution within the org — absent for single-project tenants).
func labelsFor(org, project string, user map[string]string) map[string]any {
	m := map[string]any{}
	for k, v := range user {
		m[k] = v
	}
	m[managedByLabel] = managedByValue
	m[orgLabel] = org
	if !principal.IsDefaultProject(project) {
		m[projectLabel] = project
	}
	return m
}

// view trims a CR to an honest, non-bloated shape: name + creation time + live
// status, plus the spec on single-object reads. Namespace is intentionally
// omitted (internal tenant detail).
//
// It returns the mlResource the typed ops publish (typed.go) and the untyped
// create/patch writes with c.JSON — ONE projection, so the shape a caller reads
// cannot depend on which route it came through, and the document describes both.
func view(obj *unstructured.Unstructured, withSpec bool) mlResource {
	v := mlResource{
		Name:      obj.GetName(),
		CreatedAt: obj.GetCreationTimestamp().UTC().Format(time.RFC3339),
	}
	if st, ok, _ := unstructured.NestedMap(obj.Object, "status"); ok {
		v.Status = &st
	}
	if withSpec {
		if sp, ok, _ := unstructured.NestedMap(obj.Object, "spec"); ok {
			v.Spec = &sp
		}
	}
	return v
}

func viewList(items []unstructured.Unstructured) []mlResource {
	out := make([]mlResource, 0, len(items))
	for i := range items {
		out = append(out, view(&items[i], false))
	}
	return out
}

// internalURL returns the cluster-internal serving address of an
// InferenceService, preferring status.address.url (the in-cluster URL) over
// status.url (the external/ingress URL). Empty until the model is ready.
func internalURL(obj *unstructured.Unstructured) string {
	if v, ok, _ := unstructured.NestedString(obj.Object, "status", "address", "url"); ok && v != "" {
		return v
	}
	if v, ok, _ := unstructured.NestedString(obj.Object, "status", "url"); ok && v != "" {
		return v
	}
	return ""
}
