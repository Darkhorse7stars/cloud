// Package s3 is the Hanzo S3 driver for sdk/object: the shared object store a
// production deployment keeps its files in. Linking it registers it; the shared
// admin credential (S3_ADMIN_*) then selects it, and without that credential a
// process keeps its files on local disk where the SDK allows it.
//
// Internal Hanzo S3 endpoints (s3.hanzo.svc*, s3-ha.hanzo.svc*,
// s3-archive.hanzo.svc*, zt://s3, zap+pq://*, and S3_ZAP_ENDPOINT /
// S3_ZAP_ADDR) unconditionally dial hanzoai/s3's 14-RPC Pure-PQ mTLS 1.3 ZAP
// binary protocol (:18901 / :18911, ML-KEM-1024 + ML-DSA-65) over a striped
// zap-proto.io/go/transport pool. External BYO S3 endpoints (such as
// s3.amazonaws.com) stay on the HTTP S3 adapter (hanzos3/go).
//
// A SEPARATE public-host client only signs the presigned links a browser
// follows over HTTPS, since a signature is pure arithmetic over the public
// endpoint and makes no network call.
package s3
