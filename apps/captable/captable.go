package captable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// maxBody caps a request body. Cap-table payloads are small structured records;
// anything larger is malformed or hostile.
const maxBody = 1 << 20 // 1 MiB

// state is captable's own data; shared deps live in the embedded cloud.Base.
type state struct {
	host *engine
}

// mounted is the active service so Shutdown can release the per-tenant stores.
var mounted *cloud.Service[state]

// Use wires the /v1/captable/* surface onto app per HIP-0106. It builds the
// service directly (cloud.NewBase) and keeps it in a package global so Shutdown and
// the in-process facade can reach it; the engine opens one store per tenant under
// cloud.DataDir().
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("captable: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("captable.Use:  empty DataDir")
	}

	host, err := newEngine(cloud.DataDir())
	if err != nil {
		return fmt.Errorf("captable.Use:  engine init: %w", err)
	}
	s := &cloud.Service[state]{Base: cloud.NewBase(deps, "captable"), State: state{host: host}}
	mounted = s
	routes(app, s)

	s.Log.Info("captable mounted in-process (native Go + per-tenant Base)",
		"prefix", "/v1/captable",
		"brand", cloud.Brand(),
		"env", cloud.Env(),
	)
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time. Run by `make describe`.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes wires the 32-route /v1/captable table. Thirty-one are typed ops, so they
// carry In/Out types and reach the published document, the MCP tool list, the CLI
// and the generated SDKs: the thirteen reads and the five deletes (typed.go) and
// the thirteen body-carrying writes (writes.go). The one raw route is
// POST /v1/captable/stakeholders, whose body is a single stakeholder object OR an
// array of them; a typed op binds a body by unmarshalling into one In shape, which
// can express only one of the two.
//
// Every non-2xx a typed op answers is the engine's own envelope, returned as a
// goja.BundleErr and written back verbatim by goja.Envelope below, so a client
// sees {success, message, errors} for a validation failure and {success, message}
// for a 404 or 409.
func routes(app cloud.Router, s *cloud.Service[state]) {
	g := app.Group("/v1/captable")
	// Bridge FIRST: a typed op receives only a context, so the validated org and
	// the request whose admin bit the gate reads (tenant) reach it by being parked
	// there. fiber runs middleware in registration order, so this precedes the
	// leaves below.
	g.Use(cloud.Bridge())
	// Then the engine's own envelope: a typed op that must answer a 400, 404, 409
	// or 500 returns a goja.BundleErr, and this writes those bytes back verbatim.
	// Also before the leaves, for the same registration-order reason.
	g.Use(goja.Envelope())

	// Each op is declared on the GROUP, so its path is the prefix composed with its
	// leaf — the same composition the router does, and the identity every
	// projection keys on. cmd/zipdoc resolves the prefix the same way, so the doc
	// comments reach the document and the MCP tool list.
	//
	// Order is free here: no two /v1/captable routes overlap on method + pattern
	// (every DELETE has its own collection prefix, and the only two parameterised
	// POSTs differ in their third segment), so nothing below can shadow anything
	// else. TestEveryRouteIsTypedOrNamed counts the table.
	o := ops{s: s}
	g.Get("/company", o.getCompany)
	g.Get("/stakeholders", o.listStakeholders)
	g.Get("/classes", o.listShareClasses)
	g.Get("/plans", o.listEquityPlans)
	g.Get("/shares", o.listShares)
	g.Get("/options", o.listOptions)
	g.Get("/safes", o.listSafes)
	g.Get("/convertibles", o.listConvertibles)
	g.Get("/rounds", o.listRounds)
	g.Get("/investments", o.listInvestments)
	g.Get("/summary", o.getSummary)
	g.Get("/ledger", o.getLedger, zip.WithResponseHeader("Cache-Control"))
	g.Get("/rounds/:id", o.getRound)
	g.Delete("/stakeholders/:id", o.deleteStakeholder)
	g.Delete("/shares/:id", o.deleteShare)
	g.Delete("/options/:id", o.deleteOption)
	g.Delete("/safes/:id", o.deleteSafe)
	g.Delete("/convertibles/:id", o.deleteConvertible)
	g.Put("/company", o.updateCompany)
	g.Patch("/stakeholders/:id", o.updateStakeholder)
	g.Post("/rounds/:id/close", o.closeRound)

	// stakeholders.add: the body is a single object OR an array, so it stays raw.
	g.Raw(http.MethodPost, "/stakeholders", route(s, "stakeholders.add", nil, true))
	// Creates answer 201: they mint a row.
	g.Post("/classes", o.createShareClass, zip.WithStatus(http.StatusCreated))
	// Amending a class replaces its terms and mints nothing, so it answers 200.
	g.Patch("/classes/:id", o.amendShareClass)
	g.Post("/plans", o.createEquityPlan, zip.WithStatus(http.StatusCreated))
	g.Post("/shares", o.issueShares, zip.WithStatus(http.StatusCreated))
	// A transfer moves an existing holding rather than creating one, so it answers
	// 200 whether it reassigns a certificate or splits it.
	g.Post("/shares/transfer", o.transferShares)
	g.Post("/options", o.grantOptions, zip.WithStatus(http.StatusCreated))
	g.Post("/safes", o.recordSafe, zip.WithStatus(http.StatusCreated))
	g.Post("/convertibles", o.recordConvertible, zip.WithStatus(http.StatusCreated))
	g.Post("/rounds", o.openRound, zip.WithStatus(http.StatusCreated))
	// An investment into a priced round mints a security, so it answers 201.
	g.Post("/rounds/:id/investments", o.addInvestment, zip.WithStatus(http.StatusCreated))
}

// A typed op's prose is its doc comment, lifted into zipdoc_gen.go. The one raw
// route has no doc comment to lift, so its prose is declared here, where the
// router can still refuse it: a description whose route is not registered never
// renders.
func init() {
	spec.Describe("/v1/captable/stakeholders", http.MethodPost,
		"Add stakeholders to the cap table",
		"Records the people and institutions that can hold equity — the rows every share, "+
			"option, SAFE, note and investment is issued to.\n\n"+
			"The body is ONE stakeholder object or an ARRAY of them, and the array is the point: "+
			"a whole roster loads in a single call. Email is the identity within the company, so "+
			"a stakeholder whose email is already on the table is SKIPPED rather than duplicated "+
			"or rejected — the 201 reports how many rows were actually inserted, which is what "+
			"makes re-running an import safe. Validation is all-or-nothing across the batch: one "+
			"bad entry refuses the whole array.\n\n"+
			"Writes the caller's OWN cap table: the org resolved from the validated principal "+
			"selects the tenant's store and scopes every row, so there is no field by which a "+
			"caller can write into another company's table; a request with no validated org is "+
			"refused 401, and one from a member who is neither a SuperAdmin nor an admin of the "+
			"org is refused 403. The whole write runs in one transaction, so a refusal leaves "+
			"nothing behind. A bad body comes back as {success:false, message, errors:[…]} with "+
			"the failing fields listed. Bodies are capped at 1 MiB.")
}

// route builds a zip handler that runs one named engine route. readBody controls
// whether the JSON request body is decoded and passed to it.
func route(s *cloud.Service[state], name string, params map[string]string, readBody bool) zip.Handler {
	return func(c *zip.Ctx) error {
		return dispatch(s, c, name, params, readBody)
	}
}

// tenantOf resolves the org an untyped route acts in, for a caller the platform's
// Admin scope admits (cloud.Admin: a SuperAdmin, or an admin of that org): 401
// without a validated principal, 403 for a member who is neither.
func tenantOf(c *zip.Ctx) (string, error) {
	org, ok := principal.Org(c)
	if !ok {
		return "", principal.Refused(c)
	}
	if !cloud.Admin.Admits(cloud.AuthorityOf(c)) {
		return "", cloud.Admin.Refusal()
	}
	return org, nil
}

// tenant is tenantOf for a typed op, which holds a context. cloud.AuthorityIn
// reads the authority off the request cloud.Bridge parked and fails closed off
// the request path.
func tenant(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return "", cloud.Admin.Refusal()
	}
	return org, nil
}

// dispatch resolves the tenant, decodes the body, runs the engine route on the
// tenant's store (one transaction per request), and writes {status, body}. The
// raw route writes, so the change must be the caller's own request (cloud.CSRF),
// not one a page carried with their cookie.
func dispatch(s *cloud.Service[state], c *zip.Ctx, route string, params map[string]string, readBody bool) error {
	if err := cloud.CSRF(c.Context()); err != nil {
		return err
	}
	org, err := tenantOf(c)
	if err != nil {
		return err
	}
	var body any
	if readBody {
		raw := c.Fiber().Body()
		if len(raw) > maxBody {
			return zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				return zip.ErrBadRequest("invalid JSON body")
			}
		}
	}
	resp, err := s.State.host.Dispatch(c.Context(), org, goja.BaseRequest{
		Route:  route,
		Params: params,
		Body:   body,
	})
	if err != nil {
		s.Log.Error("captable dispatch failed", "route", route, "err", err)
		return zip.Errorf(http.StatusInternalServerError, "captable dispatch failed")
	}
	c.SetHeader("Content-Type", "application/json")
	return c.Bytes(resp.Status, resp.Body)
}

// Shutdown closes the per-tenant stores. It is idempotent.
func Shutdown(context.Context) error {
	if mounted == nil || mounted.State.host == nil {
		return nil
	}
	err := mounted.State.host.Close()
	mounted = nil
	return err
}
