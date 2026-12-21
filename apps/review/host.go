package review

// host.go — what only cloud knows, handed to the service: who is calling, the
// address they call from and its rate, each org's Base over the base plane, the
// org's connected Shopify store over auto's plane, and the org's bucket over
// s3's plane.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	basepeer "hanzo.ai/cloud/client/base"
	s3peer "hanzo.ai/cloud/client/s3"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// The public operations need no credential: a storefront reads what is
// published and a buyer sends a review. Each is declared by method.
func init() {
	spec.Open(Prefix+"/public/:site/products/:product", http.MethodGet)
	spec.Open(Prefix+"/public/:site/products/:product/reviews", http.MethodGet)
	spec.Open(Prefix+"/public/:site/uploads", http.MethodPost)
	spec.Open(Prefix+"/public/:site/reviews", http.MethodPost)
}

// Use mounts the reviews App.
func Use(app cloud.Router, _ cloud.Deps) error {
	if app == nil {
		return errors.New("review: nil app")
	}
	log := slog.Default().With("subsystem", "review")
	app.Use(New(Deps{
		Store:    store{},
		Platform: authz.AdminOrg,
		Caller:   caller,
		IP:       visitor,
		Intended: cloud.CSRF,
		Allow:    allow,
		Order:    order,
		Upload:   upload,
		Links:    links,
		Log:      log,
	}))
	log.Info("review mounted", "prefix", Prefix)
	return nil
}

// caller is the identity boundary's answer: the org a request acts in and
// whether the caller administers it.
func caller(ctx context.Context) Caller {
	var c Caller
	if org, ok := principal.OrgFrom(ctx); ok {
		c.Org = org
		c.Admin = cloud.Admin.Admits(cloud.AuthorityIn(ctx))
	}
	return c
}

// visitor is the address a request came from, as the edge read it.
func visitor(ctx context.Context) string {
	r, ok := cloud.Request(ctx)
	if !ok {
		return ""
	}
	return geo.IP(r)
}

// allow delegates HTTP rate limiting to hanzoai/gateway (ingress -> gateway -> cloud).
func allow(_ context.Context, _, _ string, _ int, _ time.Duration) bool {
	return true
}

// planeBudget bounds one call to a sibling.
const planeBudget = 10 * time.Second

// on is a context acting for org on the plane: a fresh one, because a public
// request has no caller of its own and an admin's is already the org, bounded
// and cancelled with ctx.
func on(ctx context.Context, org string) (context.Context, context.CancelFunc) {
	c, cancel := context.WithTimeout(cloud.For(context.Background(), org), planeBudget)
	stop := context.AfterFunc(ctx, cancel)
	return plane.For(c, org), func() { stop(); cancel() }
}

// order finds the org's order of that number in the store it connected, through
// auto's native Shopify action.
func order(ctx context.Context, org, number string) (*Order, error) {
	c, done := on(ctx, org)
	defer done()
	args, err := json.Marshal(map[string]string{"number": number})
	if err != nil {
		return nil, err
	}
	out, err := autopeer.AutoToolRun(c, &client.ToolRunIn{Name: "shopify_find_order", Args: args})
	if err != nil {
		return nil, err
	}
	return parseOrder(out.Output)
}

// upload signs a form for one JPEG of at most photoBytes at key in the org's bucket.
func upload(ctx context.Context, org, key string) (*ReviewUpload, error) {
	c, done := on(ctx, org)
	defer done()
	f, err := s3peer.S3UploadForm(c, &client.UploadFormIn{Bucket: Bucket, Key: key, ContentType: "image/jpeg", MaxBytes: photoBytes})
	if err != nil {
		return nil, err
	}
	out := &ReviewUpload{URL: f.URL, Key: f.Key, Expiry: f.Expiry, Fields: make([]ReviewField, 0, len(f.Fields))}
	for _, x := range f.Fields {
		out.Fields = append(out.Fields, ReviewField{Name: x.Name, Value: x.Value})
	}
	return out, nil
}

// links signs read links for keys in the org's bucket.
func links(ctx context.Context, org string, keys []string) ([]string, error) {
	c, done := on(ctx, org)
	defer done()
	out, err := s3peer.S3ShareLinks(c, &client.ShareLinksIn{Bucket: Bucket, Keys: keys})
	if err != nil {
		return nil, err
	}
	return out.URLs, nil
}

// store is each org's Base over the base plane.
type store struct{}

func (store) Install(ctx context.Context, org string, collections json.RawMessage) error {
	c, done := on(ctx, org)
	defer done()
	_, err := basepeer.BaseImport(c, &client.BaseImportIn{Collections: collections})
	return err
}

func (store) Get(ctx context.Context, org, collection, id string) (Record, error) {
	c, done := on(ctx, org)
	defer done()
	out, err := basepeer.BaseGet(c, &client.BaseGetIn{Collection: collection, ID: id})
	if err != nil {
		var he *zip.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound && strings.Contains(he.Error(), "no record") {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(out.Record, &r); err != nil {
		return nil, err
	}
	return r, nil
}

func (store) List(ctx context.Context, org, collection string, q Query) (*Page, error) {
	c, done := on(ctx, org)
	defer done()
	in := &client.BaseListIn{Collection: collection, Sort: q.Sort, Page: q.Page, PerPage: q.PerPage, SkipTotal: !q.Count}
	if q.Where != nil {
		w, err := json.Marshal(q.Where)
		if err != nil {
			return nil, err
		}
		in.Where = w
	}
	out, err := basepeer.BaseList(c, in)
	if err != nil {
		return nil, err
	}
	page := &Page{Items: make([]Record, 0, len(out.Items)), Total: out.TotalItems}
	for _, raw := range out.Items {
		var r Record
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		page.Items = append(page.Items, r)
	}
	return page, nil
}

func (store) Put(ctx context.Context, org, collection string, records ...Record) error {
	c, done := on(ctx, org)
	defer done()
	in := &client.BaseUpsertIn{Collection: collection, Source: "application"}
	for _, r := range records {
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		in.Records = append(in.Records, raw)
	}
	_, err := basepeer.BaseUpsert(c, in)
	return err
}

func (store) Delete(ctx context.Context, org, collection string, ids ...string) error {
	c, done := on(ctx, org)
	defer done()
	_, err := basepeer.BaseDelete(c, &client.BaseDeleteIn{Collection: collection, IDs: ids, Source: "application"})
	return err
}
