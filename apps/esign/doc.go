// Package esign is a native Go e-signature subsystem: upload a PDF, place
// recipients and fields, collect signatures, seal the PDF with a real x509
// PKCS#7 digital signature, and preserve an append-only audit trail.
//
// Cloud serves the e-signature surface (/v1/esign/*) in-process — per tenant, on
// encrypted per-org SQLite or hanzo-sql (CLOUD_SQL_DSN), with PDF bytes stored
// off-DB on the object-storage client (S3/VFS) under tenant-scoped prefixes.
//
// IMPLEMENTATION. The entire domain — documents, recipients, fields, parallel
// and sequential signing state machines, audit logging, and sealing orchestration
// — is implemented natively in Apache-2.0/MIT Go over Hanzo's per-tenant SQL
// store and object storage. PDF field stamping uses pdfcpu and cryptographic
// sealing uses digitorus/pdfsign (x509/PKCS#7 detached certification signatures,
// signer.go).
//
// SEALING. When the last signer completes, one transaction stamps every filled
// field onto the uploaded PDF, appends the certificate of completion (certificate.go:
// the document, the SHA-256 of the upload, the sender, every signer with when and
// from where they signed, and the audit trail in UTC), and applies the PKCS#7
// signature over the whole file, so the signature covers the certificate page too.
// The audit trail records who did what, when, and from which address (the one the
// platform's proxy-trust rules resolve, never a header the caller wrote).
//
// DELIVERY. Sending a document mails each signing recipient their link on the org's
// own notify credential (deliver.go): the platform's signing page — the brand
// console's /sign, or CLOUD_SIGN_URL — with the org and the token as the o and t
// parameters. It is best effort: the send is committed before any mail is attempted,
// a mail that fails is reported on its recipient (delivered, error) and undoes
// nothing, and every link is in the answer either way.
//
// TENANCY. Owner routes (/v1/esign/documents/*) resolve the tenant from the
// validated cloud principal, never a client header, and admit only the platform's
// Admin scope (cloud.Admin: a SuperAdmin, or an admin of that org) — a member who
// is neither is refused 403, and a cross-site request carrying the admin's cookie
// is refused too (cloud.CSRF). Recipient token routes
// (/v1/esign/o/:org/sign/:token) are unauthenticated capability links: the
// crypto-random token is the whole credential, and it is what selects the tenant
// store — resolved through the cross-tenant blinded token index (index.go) BEFORE
// any per-tenant store is opened. The :org segment is the caller's claim about
// which tenant they mean and is only checked against that answer.
//
// ACTIVATION: esign mounts under the mount-all default (empty CLOUD_ENABLE), so
// the single cloud binary serves /v1/esign/* from first boot.
package esign
