// Command cloud-core is the Hanzo Cloud light host composed with only the Core
// profile's in-process plugins (iam, base, o11y, s3, project, task, event,
// settings, ai), with kms out-of-process.
package main

import (
	"hanzo.ai/cloud/cmd/cloud/core"
	"hanzo.ai/cloud/cmd/cloud/host"
	"hanzo.ai/cloud/manifest/profile"
)

func main() {
	core.Register(host.Register)
	host.SetDefaultProfile(profile.Core)
	host.Main()
}
