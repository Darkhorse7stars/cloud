package git

// sshkeys.go is a fail-closed 410 Gone tombstone for the retired bare-key SSH
// registry (/v1/git/keys). Hanzo Git (v1.28.8+) authenticates SSH via short-lived
// IAM SSH CA certificates (/v1/iam/ssh/ca) and never reads a bare-key store.
//
// The typed op registrations and wire shapes remain so the OpenAPI/MCP/CLI
// projections stay stable while every call answers 410 Gone naming /v1/iam/ssh/ca.

import (
	"context"
	"net/http"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const sshKeysGoneMsg = "/v1/git/keys is retired: bare SSH keys are no longer stored; mint short-lived SSH certificates via /v1/iam/ssh/ca"

// keyIn registers a public key (retired).
type keyIn struct {
	// Title is a label for the key ("laptop"). Required.
	Title string `json:"title"`
	// Key is the public key as one authorized_keys line ("ssh-ed25519 AAAA… comment"). Required.
	Key string `json:"key"`
	// Repo makes it a deploy key for that repository of the caller's project scope; absent registers a user key.
	Repo string `json:"repo"`
	// ReadOnly limits a deploy key to fetching. Ignored for a user key.
	ReadOnly bool `json:"readOnly"`
}

// keyListQuery filters the keys read (retired).
type keyListQuery struct {
	// Repo narrows to one repository's deploy keys.
	Repo string `json:"repo" url:"repo"`
}

// keyRef addresses one key (retired).
type keyRef struct {
	// ID is the key's identifier, from the :id path segment.
	ID string `json:"id"`
}

// keyView is one registered key (retired).
type keyView struct {
	// ID is the key's identifier ("key_…"), the handle to delete it by.
	ID string `json:"id"`
	// Title is the label given at registration.
	Title string `json:"title"`
	// Kind is "user" for a person's key or "deploy" for a repository's.
	Kind string `json:"kind"`
	// Repo is the repository a deploy key is bound to; empty for a user key.
	Repo string `json:"repo"`
	// ReadOnly is whether a deploy key may only fetch.
	ReadOnly bool `json:"readOnly"`
	// Fingerprint is the key's SHA256 fingerprint, the form `ssh-keygen -l` prints.
	Fingerprint string `json:"fingerprint"`
	// Creator is the subject that registered it.
	Creator string `json:"creator"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

// keyList is the collection envelope (retired).
type keyList struct {
	// Data holds the keys.
	Data []keyView `json:"data"`
}

// addKey is retired (410 Gone); SSH authentication uses /v1/iam/ssh/ca.
func (o ops) addKey(context.Context, *keyIn) (*keyView, error) {
	return nil, zip.Errorf(http.StatusGone, sshKeysGoneMsg)
}

// listKeys is retired (410 Gone); SSH authentication uses /v1/iam/ssh/ca.
func (o ops) listKeys(context.Context, *keyListQuery) (*keyList, error) {
	return nil, zip.Errorf(http.StatusGone, sshKeysGoneMsg)
}

// deleteKey is retired (410 Gone); SSH authentication uses /v1/iam/ssh/ca.
func (o ops) deleteKey(context.Context, *keyRef) (*cloud.Unit, error) {
	return nil, zip.Errorf(http.StatusGone, sshKeysGoneMsg)
}
