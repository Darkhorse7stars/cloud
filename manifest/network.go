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
const ceiling = 60

// Network is the list.
var Network = map[string]Reach{
	"finance":      {Via: ViaEgress, To: []string{"api.teller.io (mTLS transport)", "production.plaid.com"}},
	"account":      {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"ad":           {Via: ViaEgress, To: []string{"graph.facebook.com", "api.linkedin.com", "and other ad platforms"}},
	"ai":           {Via: ViaEgress, To: []string{"model providers (apps/ai)"}},
	"amqp":         {Via: ViaBus, To: []string{"nats (the bus)", "amqp listener :5672 (Wire port)"}},
	"analytics":    {Via: ViaDatastore, To: []string{"datastore / kv"}},
	"author":       {Via: ViaEgress, To: []string{"gitlab.com", "api.github.com", "raw.githubusercontent.com"}},
	"bot":          {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"cloudflare":   {Via: ViaEgress, To: []string{"api.cloudflare.com (base from env)"}},
	"company":      {Via: ViaEgress, To: []string{"www.googleapis.com", "sheets.googleapis.com", "an EVM RPC", "identity-verification providers"}},
	"compute":      {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"content":      {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"crawl":        {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"deploy":       {Via: ViaGit, To: []string{"git clone (exec)", "kubernetes API"}},
	"destination":  {Via: ViaEgress, To: []string{"googleads.googleapis.com", "oauth2.googleapis.com", "tenant-configured endpoints"}},
	"domain":       {Via: ViaEgress, To: []string{"api.name.com", "api.dev.name.com", "hanzodns (in-cluster)"}},
	"engine":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"eval":         {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"explorer":     {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"flow":         {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"git":          {Via: ViaGit, To: []string{"ssh listener (apps/git/ssh.go)", "git over https and ssh (exec)"}},
	"ingress":      {Via: ViaHost, To: []string{"tcp listeners :80 and :443 (apps/ingress/edge.go)"}},
	"kafka":        {Via: ViaBus, To: []string{"nats (the bus)", "kafka listener :9092 (Wire port)"}},
	"kms":          {Via: ViaHost, To: []string{"the IAM login endpoint (apps/kms/login.go)"}},
	"knowledge":    {Via: ViaEgress, To: []string{"api.github.com", "www.googleapis.com"}},
	"kv":           {Via: ViaKV, To: []string{"the pub/sub driver (internal/driver/pubsub)", "kv server"}},
	"library":      {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"lsp":          {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"market":       {Via: ViaEgress, To: []string{"the Lux explorer API"}},
	"meet":         {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"ml":           {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"mq":           {Via: ViaBus, To: []string{"nats (nats.Connect in apps/mq)"}},
	"network":      {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"node":         {Via: ViaEgress, To: []string{"redis lock", "https peers (apps/node/registry.go)"}},
	"o11y":         {Via: ViaDatastore, To: []string{"datastore", "probe targets (apps/o11y/probes.go)"}},
	"platform":     {Via: ViaGit, To: []string{"git (exec)", "github app api", "ghcr.io"}},
	"provider":     {Via: ViaEgress, To: []string{"googleapis.com", "github.com", "gitlab.com", "graph.facebook.com", "accounts.google.com", "and more: 52 files"}},
	"provisioning": {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"pubsub":       {Via: ViaBus, To: []string{"nats listener (apps/pubsub)", "nats"}},
	"reference":    {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"registry":     {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"reward":       {Via: ViaEgress, To: []string{"api.github.com", "tenant-supplied URLs behind a dial guard (apps/reward/social)"}},
	"s3":           {Via: ViaObject, To: []string{"tcp listeners and probes (plugin/s3/store.go)"}},
	"sandbox":      {Via: ViaHost, To: []string{"sandbox containers by tcp and websocket (apps/sandbox/web.go)"}},
	"search":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"share":        {Via: ViaEgress, To: []string{"tenant-supplied URLs behind a dial guard (apps/share/client.go)"}},
	"social":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"studio":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"sync":         {Via: ViaGit, To: []string{"git over https (exec)"}},
	"team":         {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"tel":          {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"train":        {Via: ViaObject, To: []string{"object store (internal/driver/s3)"}},
	"translate":    {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"treasury":     {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"wallet":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"web3":         {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
	"webhook":      {Via: ViaBus, To: []string{"nats (webhooks bus)"}},
	"websearch":    {Via: ViaEgress, To: []string{"api.search.brave.com", "www.bing.com", "lite.duckduckgo.com", "www.mojeek.com", "api.mojeek.com", "crawl (in-cluster)"}},
	"world":        {Via: ViaEgress, To: []string{"api.gdeltproject.org", "feeds.bbci.co.uk", "feeds.npr.org", "www.theguardian.com"}},
	"worlds":       {Via: ViaEgress, To: []string{"https destinations not yet read from the code"}},
}

// Direct reports whether app may open network connections of its own.
func Direct(app string) bool { _, ok := Network[app]; return ok }
