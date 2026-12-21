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
const ceiling = 4

// Network is the list — strictly the 4 isolated child binaries remaining outside /cloud.
var Network = map[string]Reach{
	"amqp":    {Owner: "zeekay", Via: ViaBus, To: []string{"nats (the bus)", "amqp listener :5672 (Wire port)"}},
	"kafka":   {Owner: "zeekay", Via: ViaBus, To: []string{"nats (the bus)", "kafka listener :9092 (Wire port)"}},
	"kms":     {Owner: "zeekay", Via: ViaHost, To: []string{"the IAM login endpoint (apps/kms/login.go)"}},
	"sandbox": {Owner: "zeekay", Via: ViaHost, To: []string{"sandbox containers by tcp and websocket (apps/sandbox/web.go)"}},
}

// Direct reports whether app may open network connections of its own.
func Direct(app string) bool { _, ok := Network[app]; return ok }
