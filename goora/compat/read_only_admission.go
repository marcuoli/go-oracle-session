package compat

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"net"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	legacyConfig "github.com/marcuoli/go-oracle-session/internal/compatdriver/v2/configurations"
	legacyNetwork "github.com/marcuoli/go-oracle-session/internal/compatdriver/v2/network"
	"github.com/marcuoli/go-oracle-session/session"
	"github.com/marcuoli/go-oracle-session/transport"
)

// OpenReadOnlySession performs one session.Open using a transport group it
// owns. Leave connectorOptions.Dialer and options.Dispose unset. On Windows,
// V2 and Automatic can attest a first Oracle Net refusal from one V2 backend
// invocation on one cleartext TCP socket whose first physical close succeeded.
// Multi-backend attempts, opaque routes and other platforms keep ordinary
// admission and their original errors. Driver selection and retries are unchanged.
func OpenReadOnlySession(ctx context.Context, dsn string, connectorOptions Options, options session.Options) (*session.Session, error) {
	if connectorOptions.Dialer != nil || options.Dispose != nil {
		return nil, errors.New("read-only session admission requires its own transport")
	}
	var owner *transport.Dialer
	var evidence *readOnlySocketEvidence
	var err error
	if runtime.GOOS == "windows" && (connectorOptions.Mode == V2 || connectorOptions.Mode == Automatic) && clearReadOnlyRoute(dsn) {
		evidence = &readOnlySocketEvidence{dialer: net.Dialer{Timeout: options.ConnectTimeout}}
		owner, err = transport.WithDialer(options.ConnectTimeout, evidence.dial)
	} else {
		owner, err = transport.New(options.ConnectTimeout)
	}
	if err != nil {
		return nil, err
	}
	connectorOptions.Dialer = owner
	connector, err := NewConnector(dsn, connectorOptions)
	if err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	options.Dispose = owner.Close
	var admission driver.Connector = connector
	var observed *readOnlyObservedConnector
	if evidence != nil {
		observed = &readOnlyObservedConnector{Connector: connector}
		admission = observed
	}
	opened, err := session.Open(ctx, admission, options)
	if err == nil {
		return opened, nil
	}
	if closeErr := owner.Close(); closeErr != nil {
		if errors.Is(err, closeErr) {
			return nil, err
		}
		return nil, errors.Join(err, closeErr)
	}
	if observed != nil {
		calls, refusal := observed.result()
		native, _ := refusal.(*legacyNetwork.OracleError)
		if calls == 1 && native != nil && native.ErrCode == evidence.refusalCode() {
			err = session.ConfirmReadOnlyListenerRefusal(err, refusal, nil)
		}
	}
	return nil, err
}

func clearReadOnlyRoute(dsn string) bool {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "oracle" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for name, values := range query {
		switch strings.ToUpper(name) {
		case "CONNSTR":
			if name != "connStr" || len(values) != 1 {
				return false
			}
			servers, err := legacyConfig.ExtractServers(values[0])
			if err != nil || len(servers) != 1 || !strings.EqualFold(servers[0].Protocol, "tcp") {
				return false
			}
		case "INSTANCE NAME", "SERVICE NAME", "SID", "DBA PRIVILEGE":
		default:
			// Leave TLS, wallet, external transport and unrecognized options alone.
			return false
		}
	}
	return true
}

type readOnlyObservedConnector struct {
	*Connector
	mu      sync.Mutex
	calls   int
	refusal error
}

func (c *readOnlyObservedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// One Connect call can invoke two backends, even if only one dials a socket.
	var attempts int
	var backend Mode
	conn, err := c.Connector.ConnectObserved(ctx, ConnectionObserver{
		Before: func(mode Mode) error {
			attempts++
			backend = mode
			return nil
		},
	})
	c.mu.Lock()
	c.calls++
	if conn == nil && attempts == 1 && backend == V2 {
		c.refusal = err
	}
	c.mu.Unlock()
	return conn, err
}

func (c *readOnlyObservedConnector) result() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.refusal
}

type readOnlySocketEvidence struct {
	dialer net.Dialer
	mu     sync.Mutex
	dials  int
	first  *readOnlySocket
}

func (e *readOnlySocketEvidence) dial(ctx context.Context, network, address string) (net.Conn, error) {
	e.mu.Lock()
	e.dials++
	first := e.dials == 1
	e.mu.Unlock()
	conn, _, err := transport.DialContext(ctx, &e.dialer, network, address)
	if err != nil || !first || network != "tcp" {
		return conn, err
	}
	socket := &readOnlySocket{Conn: conn}
	e.mu.Lock()
	e.first = socket
	e.mu.Unlock()
	return socket, nil
}

func (e *readOnlySocketEvidence) refusalCode() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dials != 1 || e.first == nil || e.first.Close() != nil {
		return 0
	}
	e.first.mu.Lock()
	defer e.first.mu.Unlock()
	return e.first.code
}

type readOnlySocket struct {
	net.Conn
	mu        sync.Mutex
	prefix    []byte
	finished  bool
	code      int
	closeOnce sync.Once
	closeErr  error
}

func (c *readOnlySocket) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.finished {
		if err == nil {
			c.observe(buf[:n])
		} else {
			c.finished, c.prefix = true, nil
		}
	}
	return n, err
}

func (c *readOnlySocket) Close() error {
	// The retained connector may close first without returning its close error.
	// Join that exact physical close when disposing the transport group.
	c.closeOnce.Do(func() { c.closeErr = c.Conn.Close() })
	return c.closeErr
}

func (c *readOnlySocket) observe(bytes []byte) {
	const headerSize = 8
	const refusalHeaderSize = 12
	const maxRefusalSize = 4096
	if len(c.prefix)+len(bytes) > maxRefusalSize {
		c.finished, c.prefix = true, nil
		return
	}
	c.prefix = append(c.prefix, bytes...)
	if len(c.prefix) < headerSize {
		return
	}
	packet := c.prefix
	size := int(binary.BigEndian.Uint16(packet))
	if packet[4] != byte(legacyNetwork.REFUSE) || size < refusalHeaderSize || size > maxRefusalSize || len(packet) > size {
		c.finished, c.prefix = true, nil
		return
	}
	if len(packet) < size {
		return
	}
	c.finished, c.prefix = true, nil
	// Oracle Net REFUSE carries a length-prefixed TNS error descriptor.
	if int(binary.BigEndian.Uint16(packet[10:])) == size-refusalHeaderSize {
		c.code = tnsRefusalCode(packet[refusalHeaderSize:])
	}
}

// Accept complete listener error descriptors in the native refusal format.
// A partial match could hide another error after the reported listener code.
var tnsRefusalDescriptor = regexp.MustCompile(
	"(?i)^\\s*\\(\\s*DESCRIPTION\\s*=\\s*" +
		"(?:\\(\\s*TMP\\s*=\\s*\\)\\s*)?" +
		"(?:\\(\\s*VSNNUM\\s*=\\s*[0-9]{1,10}\\s*\\)\\s*)?" +
		"\\(\\s*ERR\\s*=\\s*(12514|12521|12541)\\s*\\)\\s*" +
		"(?:\\(\\s*ERROR_STACK\\s*=\\s*\\(\\s*ERROR\\s*=\\s*" +
		"\\(\\s*CODE\\s*=\\s*([0-9]{5})\\s*\\)\\s*" +
		"(?:\\(\\s*EMFI\\s*=\\s*[0-9]{1,10}\\s*\\)\\s*)?" +
		"\\)\\s*\\)\\s*)?\\)\\s*$",
)

func tnsRefusalCode(descriptor []byte) int {
	fields := tnsRefusalDescriptor.FindSubmatch(descriptor)
	if len(fields) != 3 || len(fields[2]) != 0 && !bytes.Equal(fields[1], fields[2]) {
		return 0
	}
	code, _ := strconv.Atoi(string(fields[1]))
	return code
}
