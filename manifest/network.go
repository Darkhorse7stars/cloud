package manifest

// network.go — the apps whose process may still open network connections of its
// own, and what each is waiting for.
//
// Every other plugin process starts under a block (internal/confine): it may talk to
// its host over the session's unix socket and to nothing else, and a call that
// would reach a network is refused at once and counted. The block is per process,
// not per destination, so an app that is listed here runs without it. The list is
// the work left: each row names what the app dials today and the host service that
// replaces it. It only shrinks. An app that is not listed has no network, and an
// app that needs the internet is given an [Egress] row instead of a line here.
//
// The list and egress.allow are one ledger: egress.allow says what a plugin's
// source does for itself, and cmd/egress refuses a line there that makes a
// connection for an app that is not on this list. There is no switch that turns the
// block off.

// Reach is what a listed app still does for itself.
type Reach struct {
	// Owner is who answers for the row leaving the list: the login that moves the app
	// onto the host service in Via. A row with no owner is refused by a test.
	Owner string
	// To is what it dials or listens on, as kinds of destination and names taken from
	// its code: "postgres", "kv", "datastore", "s3", "nats", "smtp", "https api.example.com".
	To []string
	// Via is the host service that replaces them, one of the services below.
	Via string
}

// The host services a connection is replaced by.
const (
	ViaEgress    = "egress"    // outbound HTTP through the host (an [Egress] row)
	ViaSQL       = "sql"       // hanzo-sql over the session
	ViaKV        = "kv"        // key-value over the session
	ViaDatastore = "datastore" // the datastore over the session
	ViaObject    = "object"    // the object store over the session
	ViaBus       = "bus"       // pub/sub and queues over the session
	ViaMail      = "mail"      // SMTP through the host
	ViaGit       = "git"       // git transport through the host
	ViaHost      = "host"      // a listener or process the host must own
)

// ceiling is how many apps may be listed. It is lowered when an app leaves the list
// and never raised: a test fails if the list is longer, and if it is shorter.
const ceiling = 47

// Network is the list.
var Network = map[string]Reach{
	"finance":      {Owner: "zeekay", Via: ViaEgress, To: []string{"api.teller.io (mTLS transport)", "production.plaid.com"}},
	"account":      {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"amqp":         {Owner: "zeekay", Via: ViaBus, To: []string{"nats (the bus)", "amqp listener :5672 (Wire port)"}},
	"analytics":    {Owner: "zeekay", Via: ViaDatastore, To: []string{"datastore / kv"}},
	"author":       {Owner: "zeekay", Via: ViaEgress, To: []string{"gitlab.com", "api.github.com", "raw.githubusercontent.com"}},
	"bot":          {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"cloudflare":   {Owner: "zeekay", Via: ViaEgress, To: []string{"api.cloudflare.com (base from env)"}},
	"company":      {Owner: "zeekay", Via: ViaEgress, To: []string{"www.googleapis.com", "sheets.googleapis.com", "an EVM RPC", "identity-verification providers"}},
	"compute":      {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"content":      {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"validator":    {Owner: "zeekay", Via: ViaHost, To: []string{"kubernetes API (in-cluster, dynamic client)", "an EVM RPC (https, through egress)"}},
	"deploy":       {Owner: "zeekay", Via: ViaGit, To: []string{"git clone (exec)", "kubernetes API"}},
	"domain":       {Owner: "zeekay", Via: ViaEgress, To: []string{"api.name.com", "api.dev.name.com", "hanzodns (in-cluster)"}},
	"engine":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"eval":         {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"explorer":     {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"ingress":      {Owner: "zeekay", Via: ViaHost, To: []string{"tcp listeners :80 and :443 (apps/ingress/edge.go)"}},
	"kafka":        {Owner: "zeekay", Via: ViaBus, To: []string{"nats (the bus)", "kafka listener :9092 (Wire port)"}},
	"kms":          {Owner: "zeekay", Via: ViaHost, To: []string{"the IAM login endpoint (apps/kms/login.go)"}},
	"knowledge":    {Owner: "zeekay", Via: ViaEgress, To: []string{"api.github.com", "www.googleapis.com"}},
	"kv":           {Owner: "zeekay", Via: ViaKV, To: []string{"the pub/sub driver (internal/driver/pubsub)", "kv server"}},
	"library":      {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"lsp":          {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"market":       {Owner: "zeekay", Via: ViaEgress, To: []string{"the Lux explorer API"}},
	"meet":         {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"ml":           {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"mq":           {Owner: "zeekay", Via: ViaBus, To: []string{"nats (nats.Connect in apps/mq)"}},
	"network":      {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"node":         {Owner: "zeekay", Via: ViaEgress, To: []string{"redis lock", "https peers (apps/node/registry.go)"}},
	"platform":     {Owner: "zeekay", Via: ViaGit, To: []string{"git (exec)", "github app api", "ghcr.io"}},
	"provider":     {Owner: "zeekay", Via: ViaEgress, To: []string{"googleapis.com", "github.com", "gitlab.com", "graph.facebook.com", "accounts.google.com", "and more: 52 files"}},
	"provisioning": {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"pubsub":       {Owner: "zeekay", Via: ViaBus, To: []string{"nats listener (apps/pubsub)", "nats"}},
	"sandbox":      {Owner: "zeekay", Via: ViaHost, To: []string{"sandbox containers by tcp and websocket (apps/sandbox/web.go)"}},
	"search":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"share":        {Owner: "zeekay", Via: ViaEgress, To: []string{"tenant-supplied URLs behind a dial guard (apps/share/client.go)"}},
	"social":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"studio":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"sync":         {Owner: "zeekay", Via: ViaGit, To: []string{"git over https (exec)"}},
	"team":         {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"tel":          {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"translate":    {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"treasury":     {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"wallet":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"web3":         {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"world":        {Owner: "zeekay", Via: ViaEgress, To: []string{"api.gdeltproject.org", "feeds.bbci.co.uk", "feeds.npr.org", "www.theguardian.com"}},
	"worlds":       {Owner: "zeekay", Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
}

// Direct reports whether app may open network connections of its own.
func Direct(app string) bool { _, ok := Network[app]; return ok }
