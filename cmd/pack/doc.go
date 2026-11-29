// Command pack lays binaries built on this machine on the runtime image, as an OCI
// image layout a container runtime can import. It is how a checkout becomes an
// image without docker and without a registry (`make local`).
//
// The image it writes has the release's shape and none of the release's bytes:
//
//	the runtime's layers   the Dockerfile's `runtime` target: the packages a binary
//	                       needs beside it (git, tini, certificates, the zone table)
//	/etc/passwd, /etc/group   the one user the image runs as
//	the apps               every other executable in the directory, in layers by name
//	/cloud                 the host, last, because it carries the version and so
//	                       differs on every build
//
// A layer's bytes are a function of the files in it and of nothing else: no build
// time, no owner, no order of discovery. So an app that did not change is the layer
// it was, by digest, and a runtime that already holds a layer is not sent it again.
// That is what makes the second build of a checkout a matter of seconds: the layers
// are compressed once, kept in the layout by digest, and found there the next time.
//
// The image is named <name>:<the first 16 hex digits of its manifest's digest>. A
// tag, because a kubelet told never to pull finds an imported image by its name and
// not by its digest; made from the digest, so the name can only ever mean these
// bytes. The name and the image's architecture are in index.json, where an importer
// reads them, and the name is printed.
//
//	pack -base runtime.oci.tar -bin bin/local/linux-amd64 -out bin/local/image \
//	     -name hanzo.local/hanzoai/cloud -version v… -revision <commit>[-dirty]
//
// The layout holds this one image. Blobs the image no longer names are removed, so
// the directory is as large as the image and does not grow with every build.
package main
