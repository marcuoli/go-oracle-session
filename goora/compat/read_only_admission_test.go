package compat

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"runtime"
	"testing"
	"time"

	legacyNegotiation "github.com/marcuoli/go-oracle-session/internal/compatdriver/v2/advanced_nego"
	legacyNetwork "github.com/marcuoli/go-oracle-session/internal/compatdriver/v2/network"
	"github.com/marcuoli/go-oracle-session/session"
)

func testRefusalPacket(body string) []byte {
	packet := make([]byte, 12+len(body))
	binary.BigEndian.PutUint16(packet, uint16(len(packet)))
	packet[4] = byte(legacyNetwork.REFUSE)
	binary.BigEndian.PutUint16(packet[10:], uint16(len(body)))
	copy(packet[12:], body)
	return packet
}

func TestReadOnlySocketObservesOnlyFirstCompleteRefusal(t *testing.T) {
	refusal := testRefusalPacket("(DESCRIPTION=(TMP=)(VSNNUM=318771200)(ERR=12521)(ERROR_STACK=(ERROR=(CODE=12521)(EMFI=4))))")
	for split := range len(refusal) + 1 {
		socket := &readOnlySocket{}
		socket.observe(refusal[:split])
		if !socket.finished {
			socket.observe(refusal[split:])
		}
		if socket.code != 12521 || len(socket.prefix) != 0 {
			t.Fatalf("split %d yielded code %d or retained packet data", split, socket.code)
		}
	}
	for _, packet := range [][]byte{
		testRefusalPacket("(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=1017))))"),
		testRefusalPacket("(DESCRIPTION=(ERR=12521)(ERR=12521))"),
		testRefusalPacket("(ERR=12521)"),
		testRefusalPacket("(DESCRIPTION=(ERR=12521)"),
		testRefusalPacket("(DESCRIPTION=(ERR=12521)) trailing material"),
		testRefusalPacket("(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERR=1017)))"),
		testRefusalPacket("(DESCRIPTION=(ERR=12521)(OTHER=ora-01017))"),
		testRefusalPacket("(DESCRIPTION=(ERROR_STACK=(ERROR=(CODE=12521))))"),
		append([]byte{0, 8, 0, 0, byte(legacyNetwork.ACCEPT), 0, 0, 0}, refusal...),
		append(append([]byte(nil), refusal...), byte(0)),
	} {
		socket := &readOnlySocket{}
		socket.observe(packet)
		if socket.code != 0 {
			t.Fatalf("unqualified packet attested code %d", socket.code)
		}
	}
}

type refusalCloseSocket struct {
	net.Conn
	calls int
	err   error
}

func (c *refusalCloseSocket) Close() error {
	c.calls++
	if c.calls == 1 {
		return c.err
	}
	return net.ErrClosed
}

func TestReadOnlySocketEvidenceRequiresSuccessfulFirstClose(t *testing.T) {
	for _, cause := range []error{nil, errors.New("physical close failed"), net.ErrClosed} {
		raw := &refusalCloseSocket{err: cause}
		socket := &readOnlySocket{Conn: raw, code: 12521}
		_ = socket.Close()
		evidence := &readOnlySocketEvidence{dials: 1, first: socket}
		got := evidence.refusalCode()
		if (got == 12521) != (cause == nil) || raw.calls != 1 || !errors.Is(socket.Close(), cause) {
			t.Fatalf("close=%v got code=%d calls=%d", cause, got, raw.calls)
		}
		evidence.dials = 2
		if got := evidence.refusalCode(); got != 0 {
			t.Fatalf("multiple physical dials attested code %d", got)
		}
	}
}

func TestClearReadOnlyRoute(t *testing.T) {
	const direct = "oracle://fixture.invalid:1521/service"
	descriptor := func(protocol string) string {
		query := url.Values{"connStr": {fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=%s)(HOST=fixture.invalid)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=service)))", protocol)}}
		return "oracle://:0/?" + query.Encode()
	}
	for _, tc := range []struct {
		dsn  string
		want bool
	}{
		{direct, true},
		{direct + "?INSTANCE+NAME=member2", true},
		{descriptor("TCP"), true},
		{descriptor("TCPS"), false},
		{direct + "?SSL=enable", false},
		{direct + "?WALLET=example", false},
		{direct + "?ENABLE_OOB=1", false},
		{direct + "?UNIX+SOCKET=example", false},
		{direct + "?SERVER=other.invalid:1521", false},
	} {
		if got := clearReadOnlyRoute(tc.dsn); got != tc.want {
			t.Fatalf("clearReadOnlyRoute(%q)=%t, want %t", tc.dsn, got, tc.want)
		}
	}
}

func TestOpenReadOnlySessionFirstRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     Mode
		body     string
		eligible bool
	}{
		{"v2 clean", V2, "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=12521))))", true},
		{"v2 mixed", V2, "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=1017))))", false},
		{"omitted clean", Mode(0), "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=12521))))", true},
		{"omitted mixed", Mode(0), "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=1017))))", false},
		{"automatic clean", Automatic, "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=12521))))", true},
		{"automatic mixed", Automatic, "(DESCRIPTION=(ERR=12521)(ERROR_STACK=(ERROR=(CODE=1017))))", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			serverResult := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					serverResult <- err
					return
				}
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					serverResult <- err
					return
				}
				var header [8]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil {
					serverResult <- err
					return
				}
				size := int(binary.BigEndian.Uint16(header[:]))
				if size < len(header) || header[4] != byte(legacyNetwork.CONNECT) {
					serverResult <- errors.New("expected initial Oracle Net CONNECT")
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(size-len(header))); err != nil {
					serverResult <- err
					return
				}
				_, err = conn.Write(testRefusalPacket(tc.body))
				if err == nil {
					// Drain any trailing CONNECT data until the client closes.
					// Closing with unread data can reset the refusal on Windows.
					_, err = io.Copy(io.Discard, conn)
				}
				serverResult <- err
			}()
			dsn := "oracle://reader:unused@" + listener.Addr().String() + "/service?INSTANCE+NAME=member2"
			var originalCalls int
			candidate, err := session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[int]{
				Selector: func(ctx context.Context) (*session.ReadOnlyCandidate[int], error) {
					got, err := OpenReadOnlySession(ctx, dsn, Options{Mode: tc.mode}, session.Options{
						ConnectTimeout: 5 * time.Second, QueryTimeout: time.Second, CleanupTimeout: time.Second,
						MaxRows: 1, MaxBytes: 1,
					})
					if got != nil {
						t.Error("a REFUSE packet admitted a session")
						_ = got.Close(ctx)
					}
					return nil, err
				},
				Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					originalCalls++
					return &session.ReadOnlyCandidate[int]{Value: 1, Discard: func() error { return nil }}, nil
				},
				Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
					return session.ReadOnlyMatch, nil
				},
				MaxAttempts: 2,
			})
			_ = listener.Close()
			if serverErr := <-serverResult; serverErr != nil {
				t.Fatalf("listener fixture: %v", serverErr)
			}
			if runtime.GOOS == "windows" && tc.eligible {
				if err != nil || candidate == nil || originalCalls != 1 {
					t.Fatalf("expected exactly one recovery dial, candidate=%v error=%v dials=%d", candidate, err, originalCalls)
				}
				_ = candidate.Discard()
			} else if code, ok := OracleCode(err); !ok || code != 12521 || candidate != nil || originalCalls != 0 {
				t.Fatalf("unqualified refusal changed: candidate=%v error=%v cause=%v dials=%d", candidate, err, errors.Unwrap(err), originalCalls)
			}
		})
	}
}

func TestReadOnlyObservedConnectorRejectsAlternateRefusal(t *testing.T) {
	refusal := legacyNetwork.NewOracleError(12521)
	alternateCalls := 0
	observed := &readOnlyObservedConnector{Connector: &Connector{
		mode: Automatic,
		legacy: testBackend{func(context.Context) (driver.Conn, error) {
			return nil, legacyNegotiation.ErrClientCryptoVersion
		}},
		modern: testBackend{func(context.Context) (driver.Conn, error) {
			alternateCalls++
			return nil, refusal
		}},
	}}
	conn, err := observed.Connect(t.Context())
	if conn != nil || !errors.Is(err, refusal) || alternateCalls != 1 {
		t.Fatalf("alternate calls=%d, connection=%v, error=%v", alternateCalls, conn, err)
	}
	if calls, witness := observed.result(); calls != 1 || witness != nil {
		t.Fatalf("alternate refusal became eligible: calls=%d witness=%v", calls, witness)
	}
}
