package compat

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDirectTCPSConfiguration(t *testing.T) {
	const dsn = "TcPs://reader:p%40ss%2F%23%2B@[::1]:2484/svc.example?ssl=enabled&SSL+Verify=true&INSTANCE+NAME=i1&OS+USER=synthetic&connect+timeout=7&fAst+login=true"
	got, err := InspectV2Config(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !got.TLS || !got.TLSVerify || got.AuthMode != "normal" || got.ServiceName != "svc.example" ||
		got.InstanceName != "i1" || got.ConnectTimeout != 7*time.Second || len(got.Endpoints) != 1 ||
		got.Endpoints[0] != (V2Endpoint{"tcps", "::1", 2484}) {
		t.Fatalf("wrong direct route: %+v", got)
	}
	if clearReadOnlyRoute(dsn) || clearReadOnlyRoute("tcps://fixture.invalid:2484/service") {
		t.Fatal("TCPS connection eligible for cleartext recovery")
	}
	prepared, direct, err := prepareDirectTCPS(dsn + "&wallet=test%2Bdir&wallet+password=a%26b")
	if err != nil || direct == nil {
		t.Fatalf("direct wallet route: %v", err)
	}
	for _, mode := range []Mode{V2, V3} {
		raw, err := prepareDSN(prepared, mode)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal("invalid prepared URL")
		}
		password, _ := parsed.User.Password()
		q := parsed.Query()
		if parsed.Scheme != "oracle" || parsed.User.Username() != "reader" || password != "p@ss/#+" ||
			q.Get("SSL") != "ENABLE" || q.Get("SSL VERIFY") != "TRUE" || q.Has("ssl") ||
			q.Get("wallet") != "test+dir" || q.Get("wallet password") != "a&b" ||
			q.Has("fAst login") || q.Has("FAST LOGIN") != (mode == V3) {
			t.Fatalf("%s lost credentials or connector policy", mode)
		}
	}
}

func TestDirectTCPSRejectsAmbiguousOptions(t *testing.T) {
	const base = "tcps://reader:secret@"
	for _, suffix := range []string{
		":2484/svc", "host/svc", "host:0/svc", "host:65536/svc", "host:2484/", "host:2484/svc#part",
		"host:2484/svc%2Fother", "host:2484/svc?SSL=disable", "host:2484/svc?ssl+verify=false",
		"host:2484/svc?SSL=TRUE&ssl=TRUE", "host:2484/svc?SSL=TRUE&SSL=FALSE",
		"host:2484/svc?SSL%20VERIFY=", "host:2484/svc?connStr=other", "host:2484/svc?sErVeR=host:1521",
		"host:2484/svc?uNiX+SoCkEt=other", "host:2484/svc?SID=other", "host:2484/svc?SERVICE+NAME=other",
		"host:2484/svc?cId=%28SID%3Dother%29", "host:2484/svc?INSTANCE+NAME=i1%29%28SID%3Dother",
		"host:2484/svc?OS%20User=user%29%28SERVICE_NAME%3Dother", "host:2484/svc?instance+name=i1&INSTANCE+NAME=i2",
		"host:2484/svc?wallet=a&WALLET=b", "host:2484/svc?connect+timeout=2&connection+timeout=3",
		"host:2484/svc?connect+timeout=-1", "host:2484/svc?SSL=%xx",
	} {
		dsn := base + suffix
		if _, err := NewConnector(dsn, Options{}); err != ErrInvalidDSN {
			t.Errorf("connector accepted or exposed malformed input %q", suffix)
		}
		if _, err := InspectV2Config(dsn); err != ErrInvalidDSN {
			t.Errorf("snapshot accepted or exposed malformed input %q", suffix)
		}
	}
	if db, err := sql.Open(DriverName, base+"host:2484/svc?ssl=false"); err != ErrInvalidDSN {
		if db != nil {
			db.Close()
		}
		t.Fatal("database/sql bypassed TCPS policy")
	}
	if _, err := NewConnectorWithTLSConfig(base+"host:2484/svc", Options{}, &tls.Config{InsecureSkipVerify: true}); err != ErrInvalidOptions {
		t.Fatal("unverified direct TCPS configuration accepted")
	}
}

// Keep the requested certificate name independent from the loopback listener.
type tcpsLoopbackDialer struct {
	endpoint string
	calls    int
}

func (d *tcpsLoopbackDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.calls++
	if d.calls > 1 {
		return nil, errors.New("unexpected second dial")
	}
	return (&net.Dialer{}).DialContext(ctx, network, d.endpoint)
}

func TestDirectTCPSHandshake(t *testing.T) {
	cert, roots := connectorTLSCertificate(t)
	for _, mode := range []Mode{V2, V3, Automatic, Negotiated} {
		for _, tc := range []struct {
			name, host string
			roots      *x509.CertPool
		}{
			{"system-roots", "127.0.0.1", nil},
			{"untrusted", "127.0.0.1", x509.NewCertPool()},
			{"mismatch", "wrong.invalid", roots},
			{"redirect", "127.0.0.1", roots},
		} {
			t.Run(mode.String()+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				peer := make(chan error, 1)
				go func() {
					raw, err := listener.Accept()
					if err != nil {
						peer <- err
						return
					}
					defer raw.Close()
					deadline, _ := ctx.Deadline()
					raw.SetDeadline(deadline)
					c := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
					err = c.HandshakeContext(ctx)
					if err == nil && tc.name == "redirect" {
						err = sendTestTCPRedirect(c)
					}
					peer <- err
				}()
				dial := &tcpsLoopbackDialer{endpoint: listener.Addr().String()}
				var cfg *tls.Config
				if tc.roots != nil {
					cfg = &tls.Config{RootCAs: tc.roots, MinVersion: tls.VersionTLS12}
				}
				c, err := NewConnectorWithTLSConfig("tcps://reader:synthetic@"+tc.host+":2484/svc", Options{Mode: mode, Dialer: dial}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				conn, attempts, err := c.ConnectWithDiagnostics(ctx)
				if conn != nil {
					conn.Close()
					t.Fatal("unexpected Oracle connection")
				}
				if err == nil || len(attempts) != 1 || dial.calls != 1 {
					t.Fatalf("admission err=%v attempts=%d dials=%d", err, len(attempts), dial.calls)
				}
				var peerErr error
				select {
				case peerErr = <-peer:
				case <-ctx.Done():
					t.Fatal("timed out waiting for test listener")
				}
				switch tc.name {
				case "system-roots":
					// Platform verifiers can classify the same untrusted certificate
					// differently. The empty Go pool below isolates the authority error.
					var verification *tls.CertificateVerificationError
					if !errors.As(err, &verification) || peerErr == nil {
						t.Fatalf("system verification failure: %v, peer: %v", err, peerErr)
					}
				case "untrusted":
					var unknown x509.UnknownAuthorityError
					if !errors.As(err, &unknown) || peerErr == nil {
						t.Fatalf("trust failure: %v, peer: %v", err, peerErr)
					}
				case "mismatch":
					var mismatch x509.HostnameError
					if !errors.As(err, &mismatch) || peerErr == nil {
						t.Fatalf("hostname failure: %v, peer: %v", err, peerErr)
					}
				case "redirect":
					if peerErr != nil || !strings.Contains(err.Error(), "does not follow listener redirects") {
						t.Fatalf("redirect result: %v, peer: %v", err, peerErr)
					}
				}
			})
		}
	}
}

// Send a synthetic listener redirect only after receiving CONNECT over TLS.
func sendTestTCPRedirect(c net.Conn) error {
	var header [8]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return err
	}
	size := int64(binary.BigEndian.Uint16(header[:2]))
	if size < 8 || header[4] != 1 {
		return errors.New("expected Oracle Net CONNECT")
	}
	if _, err := io.CopyN(io.Discard, c, size-8); err != nil {
		return err
	}
	const address = "(ADDRESS=(PROTOCOL=TCP)(HOST=other.invalid)(PORT=1521))"
	packet := make([]byte, 10+len(address))
	binary.BigEndian.PutUint16(packet, uint16(len(packet)))
	packet[4] = 5
	binary.BigEndian.PutUint16(packet[8:], uint16(len(address)))
	copy(packet[10:], address)
	if _, err := c.Write(packet); err != nil {
		return err
	}
	// Drain the client's close notification under the existing deadline.
	// Closing with unread data can reset the socket before Windows delivers REDIRECT.
	_, err := io.Copy(io.Discard, c)
	return err
}
