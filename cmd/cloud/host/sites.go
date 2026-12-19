package host

import (
	inthost "hanzo.ai/cloud/internal/host"
	"zap-proto.io/zip"
)

// projectApp is the app that owns the project store — the one this router asks
// to resolve a site, and therefore the one that must be running before either the
// site edge or the console can read a release.
const projectApp = "project"

func mountSites(app *zip.App) {
	inthost.MountSitesEdge(app, projectApp)
}
