// SPDX-License-Identifier: AGPL-3.0-or-later
//go:build integration

package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"reflect"
	"regexp"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/datasource/drivers/common"
	"github.com/bino-bi/sluice/internal/datasource/drivers/drivertest"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// dsnRE matches the Go driver form of MYSQL_DSN: user:pass@tcp(host:port)/db.
var dsnRE = regexp.MustCompile(`^([^:@]+)(?::([^@]*))?@tcp\(([^)]+)\)/([^?]+)`)

// TestSchemaIgnoresDeadCatalog checks that Schema reports what DuckDB's
// information_schema reports, also for a view whose base table is gone,
// and that it still works when another attached catalog is down. The other catalog is the same server, reached
// through a local TCP proxy that the test stops.
func TestSchemaIgnoresDeadCatalog(t *testing.T) {
	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		t.Skip("MYSQL_DSN not set")
	}
	m := dsnRE.FindStringSubmatch(dsn)
	if m == nil {
		t.Fatalf("MYSQL_DSN %q is not user:pass@tcp(host:port)/db", dsn)
	}
	user, pass, addr, database := m[1], m[2], m[3], m[4]
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	if host == "localhost" {
		host = "127.0.0.1" // localhost makes the client use a socket
	}
	attachString := func(host, port string) string {
		return fmt.Sprintf("host=%s port=%s user=%s passwd=%s db=%s", host, port, user, pass, database)
	}
	proxy := drivertest.StartProxy(t, net.JoinHostPort(host, port))
	pHost, pPort, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := common.EnsureExtension(ctx, conn, "mysql_scanner"); err != nil {
		t.Fatal(err)
	}
	attach := func(s, catalog, mode string) {
		t.Helper()
		stmt := fmt.Sprintf(`ATTACH '%s' AS %s (TYPE mysql, %s)`, common.EscapeSQLString(s), catalog, mode)
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("attach %s: %v", catalog, err)
		}
	}

	attach(attachString(host, port), "myw", "READ_WRITE")
	exec := func(stmt string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, `CALL mysql_execute('myw', '`+common.EscapeSQLString(stmt)+`')`); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	suffix := time.Now().UnixNano()
	odd := fmt.Sprintf("My Table %d", suffix)
	extra := fmt.Sprintf("sluice_it_extra_%d", suffix)
	for _, stmt := range []string{
		fmt.Sprintf("CREATE TABLE orders_%d (id BIGINT NOT NULL PRIMARY KEY, amount DECIMAL(10,2), note TEXT, code VARCHAR(20), at DATETIME, ts TIMESTAMP NULL, flag TINYINT(1) NOT NULL DEFAULT 1, e ENUM('a','b'), j JSON, bl BLOB, d DATE, f FLOAT, u INT UNSIGNED)", suffix),
		"CREATE TABLE `" + odd + "` (id INT, `Odd.Col` TEXT, `it's` INT)",
		fmt.Sprintf("CREATE VIEW v_orders_%d AS SELECT id, amount FROM orders_%d", suffix, suffix),
		"CREATE DATABASE " + extra,
		"CREATE TABLE " + extra + ".t (x INT)",
		fmt.Sprintf("CREATE TABLE gone_%d (id INT)", suffix),
		fmt.Sprintf("CREATE VIEW broken_%d AS SELECT id FROM gone_%d", suffix, suffix),
		fmt.Sprintf("DROP TABLE gone_%d", suffix),
	} {
		exec(stmt)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			fmt.Sprintf("DROP VIEW v_orders_%d", suffix),
			fmt.Sprintf("DROP VIEW broken_%d", suffix),
			fmt.Sprintf("DROP TABLE orders_%d", suffix),
			"DROP TABLE `" + odd + "`",
			"DROP DATABASE " + extra,
		} {
			_, _ = conn.ExecContext(context.Background(), `CALL mysql_execute('myw', '`+common.EscapeSQLString(stmt)+`')`)
		}
	})

	attach(attachString(host, port), "my", "READ_ONLY")
	d := &driver{name: "my"}

	want, err := common.IntrospectCatalog(ctx, conn, "my")
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Schema(ctx, conn)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Schema differs from information_schema:\n got  %+v\n want %+v", got, want)
	}
	if !hasTable(got, database, odd) || !hasTable(got, extra, "t") {
		t.Fatalf("Schema lacks the fixture: %+v", got)
	}
	if hasTable(got, database, fmt.Sprintf("broken_%d", suffix)) {
		t.Fatalf("Schema lists the view whose base table is gone: %+v", got)
	}

	// DuckDB keeps the table list of a mysql catalog once read, so the
	// other catalog is attached only now and cut before its first read.
	attach(attachString(pHost, pPort), "other", "READ_ONLY")
	proxy.Stop()
	if _, err := common.IntrospectCatalog(ctx, conn, "my"); err == nil {
		t.Fatal("information_schema still readable; the other catalog is not down")
	}
	got, err = d.Schema(ctx, conn)
	if err != nil {
		t.Fatalf("Schema failed because another catalog is down: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Schema with the other catalog down:\n got  %+v\n want %+v", got, want)
	}
}

func hasTable(sch pkgds.Schema, schema, table string) bool {
	for _, ns := range sch.Schemas {
		if ns.Name != schema {
			continue
		}
		for _, tbl := range ns.Tables {
			if tbl.Name == table {
				return true
			}
		}
	}
	return false
}
