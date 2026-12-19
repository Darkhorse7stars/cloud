package pubsub

import (
	"context"
	"crypto/tls"
	"net"
	neturl "net/url"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztDialFunc can be overridden in unit tests; production always uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

type ztCustomDialer struct {
	dial func(context.Context, string) (net.Conn, error)
}

func (d ztCustomDialer) Dial(network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if cloudzt.IsHost(host) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return d.dial(ctx, host)
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).Dial(network, address)
}

// prepareZTURL normalizes any zt://<svc> or *.zt NATS URLs so nats.go accepts
// them, sets tlsCfg.ServerName via the shared mesh helper when needed, and
// attaches a CustomDialer backed by the shared hanzozt fabric dialer.
func prepareZTURL(rawURL string, tlsCfg *tls.Config) (string, nats.Option) {
	parts := strings.Split(rawURL, ",")
	out := make([]string, 0, len(parts))
	usesZT := false
	firstSvc := ""
	for _, raw := range parts {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		svc, ok := cloudzt.ServiceName(p)
		if !ok {
			out = append(out, p)
			continue
		}
		usesZT = true
		if firstSvc == "" {
			firstSvc = svc
		}
		u, err := neturl.Parse(p)
		if err != nil {
			out = append(out, p)
			continue
		}
		if strings.EqualFold(u.Scheme, "zt") {
			u.Scheme = "tls"
		}
		port := u.Port()
		if port == "" {
			port = "4222"
		}
		u.Host = net.JoinHostPort(svc+cloudzt.Suffix, port)
		out = append(out, u.String())
	}
	if !usesZT {
		return rawURL, nil
	}
	if tlsCfg != nil && tlsCfg.ServerName == "" && firstSvc != "" {
		var cert tls.Certificate
		if len(tlsCfg.Certificates) > 0 {
			cert = tlsCfg.Certificates[0]
		}
		tlsCfg.ServerName = cloudzt.MeshServerName(firstSvc, cert)
	}
	return strings.Join(out, ","), nats.SetCustomDialer(ztCustomDialer{dial: ztDialFunc})
}
