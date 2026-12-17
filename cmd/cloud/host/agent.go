package host

// THE AGENT'S DOOR, composed. openapi/agent.go writes and answers every document;
// this is the half only the composition root knows: which addresses outside the
// contract an app row answers, and which issuer and brand this deployment is.

import (
	"os"
	"slices"
	"strings"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// useAgent answers the door's documents from read, the index's reading of the
// document.
func useAgent(app *zip.App, read *openapi.Reading) {
	openapi.UseAgent(app, read, kept(), brand.Issuer(os.Getenv("CLOUD_IAM_ISSUER"), brand.Home()))
}

// kept are the addresses an app row answers outside /v1 and the well-known files
// — iam's /login/oauth — which robots.txt keeps a crawler out of, read off the
// manifest so a row added there is kept out the day it lands.
func kept() []string {
	var out []string
	for _, a := range manifest.Apps {
		for _, p := range a.Prefixes {
			if p == spec.RootPath || strings.HasPrefix(p, spec.RootPath+"/") || strings.HasPrefix(p, "/.well-known/") {
				continue
			}
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
