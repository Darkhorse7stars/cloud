// Package release is the console's bytes: the ACTIVE release of a published
// site, held on local disk and kept current.
//
// The console used to be //go:embed'd into this binary, which welded the
// frontend's lifecycle to the backend's — a CSS fix cost a ~22-minute cloud build
// and a `strategy: Recreate` rollout that took api.hanzo.ai down for 2m15s. The
// console is now published like any other site (apps/projects → apps/sites): a
// publish is under a second, a rollback is faster, and neither builds or restarts
// anything.
//
// It is the SAME release, read from the SAME store, resolved through the SAME
// registry the site edge uses (sites.CurrentResolver) — not a second copy of any
// of it. What differs is only where the bytes go: the edge STREAMS them for a
// site host, and this writes them once into a local directory and hands webui an
// fs.FS over it, because console.hanzo.ai is deliberately NOT a site host (it
// must keep answering /v1 on the same origin, or the console's first-party
// session cookie stops working).
//
// The directory is keyed by the release prefix and shared by every process on the
// node: the first to need a release writes it (temporary directory, synced,
// renamed into place, so it is whole or absent), and the rest find it and use it.
// A release is ~2,000 files and ~100 MB; none of it sits on a process's heap, the
// kernel's page cache holds what is read, and that cache is shared between
// processes and reclaimable. A request opens a local file and never touches the
// object store.
//
// A leaf, like webui itself: apps/sites + sdk/object + stdlib, never package
// cloud — both composition roots import it.
package release
