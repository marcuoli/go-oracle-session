package compat_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/marcuoli/go-oracle-session/goora/compat"
)

// TestNativeDirectTCPS is an opt-in, read-only PDB check for Oracle 18c+.
// VERSION_FULL and V$PDBS are deliberately outside the legacy release matrix.
// Supply the private URL and the expected session identity only through stdin.
func TestNativeDirectTCPS(t *testing.T) {
	if os.Getenv("ORACLE_COMPAT_TCPS_STDIN") != "1" {
		t.Skip("native direct TCPS not enabled")
	}
	var input struct {
		DSN, User, VersionFull, ContainerID, IdentitySHA256 string
		Backend                                             string
	}
	readNativeInput(t, &input)
	u, err := url.Parse(input.DSN)
	if err != nil || u.Scheme != "tcps" || input.User == "" || input.VersionFull == "" ||
		input.ContainerID == "" || len(input.IdentitySHA256) != 64 {
		t.Fatal("expected a direct TCPS URL and private session identity")
	}
	for key := range u.Query() {
		switch strings.ToUpper(key) {
		case "WALLET", "WALLET PASSWORD", "CONNECT TIMEOUT":
		default:
			t.Fatal("unexpected native TCPS option")
		}
	}
	options := compat.Options{LoginWarningHandler: func(string) bool { return true }}
	// The ordinary primary PDB profile expects V2 when no mode is requested.
	expected := compat.V2
	switch input.Backend {
	case "default":
	case "v2":
		options.Mode = compat.V2
	case "v3":
		options.Mode = compat.V3
		expected = compat.V3
	default:
		t.Fatal("unknown native TCPS test backend")
	}
	check := func(stage string, err error) {
		t.Helper()
		if err != nil {
			code, _ := compat.OracleCode(err)
			t.Fatalf("%s failed: type=%T ORA=%d", stage, err, code)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	connector, err := compat.NewConnector(input.DSN, options)
	check("configuration", err)
	pool := sql.OpenDB(connector)
	defer func() { check("pool close", pool.Close()) }()
	pool.SetMaxOpenConns(1)
	lease, err := pool.Conn(ctx)
	check("admission", err)
	defer func() { check("lease close", lease.Close()) }()
	var user, protocol, isDBA, version, status, role, open, pdb, id, container, unique string
	check("session identity", lease.QueryRowContext(ctx,
		"SELECT USER, SYS_CONTEXT('USERENV','NETWORK_PROTOCOL'), SYS_CONTEXT('USERENV','ISDBA'), "+
			"SYS_CONTEXT('USERENV','CON_NAME'), SYS_CONTEXT('USERENV','CON_ID'), SYS_CONTEXT('USERENV','DB_UNIQUE_NAME') FROM DUAL").
		Scan(&user, &protocol, &isDBA, &container, &id, &unique))
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToUpper(container+"|"+unique))))
	if !strings.EqualFold(protocol, "tcps") || isDBA != "FALSE" || user != input.User ||
		id != input.ContainerID || !strings.EqualFold(digest, input.IdentitySHA256) {
		t.Fatal("unexpected protocol, privilege or database identity")
	}
	check("version", lease.QueryRowContext(ctx, "SELECT VERSION_FULL, STATUS FROM V$INSTANCE").Scan(&version, &status))
	check("database state", lease.QueryRowContext(ctx, "SELECT DATABASE_ROLE, OPEN_MODE FROM V$DATABASE").Scan(&role, &open))
	check("PDB state", lease.QueryRowContext(ctx, "SELECT OPEN_MODE FROM V$PDBS WHERE CON_ID = SYS_CONTEXT('USERENV','CON_ID')").Scan(&pdb))
	if version != input.VersionFull || status != "OPEN" || role != "PRIMARY" || open != "READ WRITE" || pdb != "READ WRITE" {
		t.Fatal("unexpected version, database role or open state")
	}
	var selected compat.Mode
	check("selected backend", lease.Raw(func(raw any) error {
		native, ok := raw.(driver.Conn)
		if !ok {
			return fmt.Errorf("missing native connection")
		}
		selected, ok = compat.ConnectionMode(native)
		if !ok || selected != expected {
			return fmt.Errorf("unexpected driver")
		}
		return nil
	}))
	t.Logf("protocol=%s version=%s configured=%s selected=%s instance=%s role=%s database=%s pdb=%s ordinary=true identity=matched", protocol, version, connector.Mode(), selected, status, role, open, pdb)
}
