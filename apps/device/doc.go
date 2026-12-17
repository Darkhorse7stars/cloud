// Package device is the one registry of linked devices, served at /v1/devices: a
// device is any endpoint holding an Ed25519 key (a desktop app, phone, tablet,
// browser extension, CLI, or headless node), linked, listed, read, revoked,
// heartbeated, dispatched to, and metered here.
//
// Identity is the validated token alone — the org and the owner never come from a
// body. A person's token links a personal device. The org's application identity
// (an IAM client_credentials token, subject `app:<owner>/<name>`) links a fleet
// device the org owns, of kind `node` only; members of the org read fleet devices
// and nothing more. Link, heartbeat, list, get and revoke serve both owners.
// Everything that acts for a person — sharing, dispatch to a login, provider
// accounts, usage, and the zap relay session — refuses an application. Reads and
// revokes are the owner's: an org admin and a SuperAdmin have no read path to
// another person's device. A heartbeat is also signed by the device's own key, so
// a stolen token cannot impersonate an install.
//
// Credentials do not move. The store has no secret column; a heartbeat carries
// provider STATE (ready, needs_login, limited), never a token, email or key.
//
// Usage: a device reports the Dev usage model (per-day tokens and cost by model,
// latest limit windows, credits and status per provider) to POST /v1/devices/{id}/usage,
// signed by its device key; GET /v1/devices/usage totals a person's own rows, and an
// org admin sees per-person totals and nothing more.
//
// Provider accounts, at /v1/devices/accounts: a person's API key is sealed into KMS
// and the row holds only the path, a label and a fingerprint; a login is derived from
// a device's heartbeat and is read-only. policy.go is the route class of each.
package device
