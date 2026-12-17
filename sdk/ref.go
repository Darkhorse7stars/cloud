package cloud

import (
	"context"
	"io"
	"sync"
	"time"

	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// HeaderRef carries a request's session reference from the host to the child that
// serves it. Only the host sets it: it deletes any client copy first, issues the
// reference for a principal the identity boundary validated, and revokes it when the
// request ends. A child reads it, puts it on the request's context, and presents it on
// the streams it opens to the host; the host resolves it to the tenant and user.
const HeaderRef = "X-Cloud-Ref"

// refTTL bounds a reference whose request never reports its end (a hijacked
// connection); an ordinary request revokes its reference when it returns.
const refTTL = 2 * time.Minute

// IssueRefs returns the two host middlewares that give a child-bound request its
// reference, to be installed in this order. The first deletes any client-supplied
// reference and, for a request that names a child's route and carries a credential,
// runs the one identity boundary (SanitizeIdentity, with its key cache). The second
// issues the reference for the org and user that boundary attested, and revokes it when
// the response is done. An anonymous request, a public route, and a credential that
// validates to nobody get no reference.
func IssueRefs(v *Boundary, refs *session.RefTable) (zip.Component, zip.Component) {
	san := SanitizeIdentity(v)
	gate := func(c *zip.Ctx) error {
		c.Fiber().Request().Header.Del(HeaderRef)
		if manifest.OwnerOf(c.Path()) == "" || CallerToken(c) == "" {
			return c.Next()
		}
		c.Fiber().Locals(refGate{}, true)
		return san(c)
	}
	issue := func(c *zip.Ctx) error {
		if ok, _ := c.Fiber().Locals(refGate{}).(bool); !ok {
			return c.Next()
		}
		p, ok := principal.Minted(c)
		if !ok || p.Org == "" {
			return c.Next()
		}
		ref := refs.Issue(manifest.OwnerOf(c.Path()), session.Caller{Org: p.Org, User: p.User}, refTTL)
		c.Fiber().Request().Header.Set(HeaderRef, string(ref))
		err := c.Next()
		resp := c.Fiber().Response()
		if resp.IsBodyStream() {
			// A streamed body is written after this handler returns; the reference
			// lives until the stream is closed.
			resp.SetBodyStream(&revokeOnClose{Reader: resp.BodyStream(), end: func() { refs.Revoke(ref) }}, resp.Header.ContentLength())
			return err
		}
		refs.Revoke(ref)
		return err
	}
	return zip.H(gate), zip.H(issue)
}

type refGate struct{}

// ReceiveRef is the child's half: it takes the reference the host attached, removes the
// header so nothing downstream forwards it, and puts it on the request's context. It
// runs ahead of the identity boundary. In a process that is not under the host there is
// no session to resolve one, so the header is only removed.
func ReceiveRef() zip.Component {
	return zip.H(func(c *zip.Ctx) error {
		h := &c.Fiber().Request().Header
		ref := string(h.Peek(HeaderRef))
		h.Del(HeaderRef)
		if ref != "" && plane.UnderRouter() {
			c.SetContext(session.WithRef(c.Context(), session.Ref(ref)))
		}
		return c.Next()
	})
}

// revokeOnClose ends a reference when the streamed response it served is closed.
type revokeOnClose struct {
	io.Reader
	end  func()
	once sync.Once
}

func (r *revokeOnClose) Close() error {
	var err error
	if c, ok := r.Reader.(io.Closer); ok {
		err = c.Close()
	}
	r.once.Do(r.end)
	return err
}

// AsSystem marks work that no request stands behind (a sweep, a schedule, a store's
// own migration) as running under the named system grant. The host honours it only for
// an app listed with that grant in manifest.SQLSystemGrants.
func AsSystem(ctx context.Context, grant string) context.Context {
	return session.AsSystem(ctx, grant)
}

// Detached is ctx for work that outlives the request it began in: no cancellation and
// no reference, so it never keeps the caller's tenant. It must name a grant (AsSystem)
// to reach a store of an app the host requires references of.
func Detached(ctx context.Context) context.Context { return session.Detach(ctx) }
