package compat

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/marcuoli/go-oracle-net"
)

// Both retained parsers ignore the scheme. Translate a direct TCPS URL before
// either sees it, and reject competing route or verification settings up front.
// Ordinary driver URLs, including descriptors, retain their original semantics.
func prepareDirectTCPS(dsn string) (string, *directTCPS, error) {
	scheme, _, ok := strings.Cut(dsn, ":")
	if !ok || !strings.EqualFold(scheme, "tcps") {
		return dsn, nil, nil
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "tcps" || strings.Contains(dsn, "#") ||
		!oraclenet.IsAlias(strings.TrimPrefix(u.Path, "/")) {
		return "", nil, ErrInvalidDSN
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || (!oraclenet.IsAlias(host) && net.ParseIP(host) == nil) {
		return "", nil, ErrInvalidDSN
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", nil, ErrInvalidDSN
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", nil, ErrInvalidDSN
	}
	route := &directTCPS{timeout: time.Minute}
	seen := make(map[string]bool)
	for key, values := range q {
		name := strings.ToUpper(key)
		switch name {
		case "CONNSTR", "SERVER", "UNIX SOCKET", "SID", "SERVICE NAME", "CID":
			return "", nil, ErrInvalidDSN
		case "SSL", "SSL VERIFY":
			switch strings.ToUpper(values[0]) {
			case "ENABLE", "ENABLED", "TRUE":
				delete(q, key)
			default:
				return "", nil, ErrInvalidDSN
			}
		case "CONNECT TIMEOUT", "CONNECTION TIMEOUT":
			// Mirror the native TCP dial timeout when no caller dialer was supplied.
			name = "CONNECT TIMEOUT"
			seconds, err := strconv.ParseInt(values[0], 10, 32)
			if err != nil || seconds < 0 {
				return "", nil, ErrInvalidDSN
			}
			route.timeout = time.Duration(seconds) * time.Second
		case "INSTANCE NAME", "OS USER":
			// Both drivers interpolate these values into CONNECT_DATA without
			// quoting. A direct service cannot accept embedded descriptor fields.
			if !oraclenet.IsAlias(values[0]) {
				return "", nil, ErrInvalidDSN
			}
		case "WALLET", "WALLET PASSWORD":
		default:
			continue
		}
		if seen[name] || len(values) != 1 {
			return "", nil, ErrInvalidDSN
		}
		seen[name] = true
	}
	q.Set("SSL", "ENABLE")
	q.Set("SSL VERIFY", "TRUE")
	u.Scheme, u.RawQuery = "oracle", q.Encode()
	return u.String(), route, nil
}

type directTCPS struct {
	timeout time.Duration
}

func (route *directTCPS) dialer(base Dialer) Dialer {
	if route == nil {
		return base
	}
	if base == nil {
		base = &net.Dialer{Timeout: route.timeout}
	}
	return &singleEndpointDialer{base: base}
}

// A listener redirect can override the transport protocol in either driver.
// The dial hook sees only a TCP address, so a direct URL cannot establish that
// a second hop still uses TLS. Give each physical attempt its own dial budget.
type singleEndpointDialer struct {
	base Dialer
	used bool
}

func (d *singleEndpointDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if d.used {
		return nil, errors.New("direct TCPS connection does not follow listener redirects")
	}
	d.used = true
	return d.base.DialContext(ctx, network, address)
}
