// Copyright © 2026 Hanzo AI. MIT License.

package s3

import (
	"strings"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
)

// localObjectStore returns the embedded local-disk object.Store when
// CLOUD_OBJECT_STORE=local is selected in a non-production environment without
// S3_ADMIN_* credentials.
func localObjectStore(adminConfigured bool) object.Store {
	if adminConfigured || object.Production() {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(env.Or(object.LocalEnv, "")), "local") {
		return nil
	}
	return object.Default()
}

func (o ops) localStore() object.Store {
	if o.s == nil {
		return nil
	}
	return o.s.State.local
}
