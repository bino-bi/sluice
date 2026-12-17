// SPDX-License-Identifier: AGPL-3.0-or-later
//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/datasource/drivers/common"
	"github.com/bino-bi/sluice/internal/datasource/drivers/drivertest"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// TestSchemaIgnoresDeadCatalog checks that Schema reports what DuckDB's
// information_schema reports, and that it still works when another
// attached catalog is down. The other catalog is the same server, reached
// through a local TCP proxy that the test stops.
func TestSchemaIgnoresDeadCatalog(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse POSTGRES_DSN: %v", err)
	}
	proxy := drivertest.StartProxy(t, u.Host)
	other := *u
	other.Host = proxy.Addr()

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
	if err := common.EnsureExtension(ctx, conn, "postgres_scanner"); err != nil {
		t.Fatal(err)
	}
	attach := func(dsn, catalog, mode string) {
		t.Helper()
		stmt := fmt.Sprintf(`ATTACH '%s' AS %s (TYPE postgres, %s)`, common.EscapeSQLString(dsn), catalog, mode)
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("attach %s: %v", catalog, err)
		}
	}

	attach(dsn, "pgw", "READ_WRITE")
	schema := fmt.Sprintf("Sluice It %d", time.Now().UnixNano())
	qs := common.QuoteIdent(schema)
	exec := func(stmt string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, `CALL postgres_execute('pgw', '`+common.EscapeSQLString(stmt)+`')`); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	exec(`CREATE SCHEMA ` + qs)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(),
			`CALL postgres_execute('pgw', '`+common.EscapeSQLString(`DROP SCHEMA `+qs+` CASCADE`)+`')`)
	})
	for _, stmt := range []string{
		`CREATE TYPE ` + qs + `.mood AS ENUM ('sad', 'ok')`,
		`CREATE TABLE ` + qs + `.orders (id bigint PRIMARY KEY, amount numeric(10,2), note text, code varchar(20),
			at timestamptz, flag boolean NOT NULL DEFAULT true, tags text[], doc jsonb, u uuid, m ` + qs + `.mood, b bytea, d date, n numeric)`,
		`CREATE TABLE ` + qs + `."My Table" (id int, "Odd.Col" text, "it's" int)`,
		`CREATE TABLE ` + qs + `."a.b" (x int)`,
		`CREATE VIEW ` + qs + `.v_orders AS SELECT id, amount FROM ` + qs + `.orders`,
		`CREATE MATERIALIZED VIEW ` + qs + `.mv AS SELECT 1 AS one`,
		`CREATE TABLE ` + qs + `.part (id int, k int) PARTITION BY RANGE (k)`,
		`CREATE TABLE ` + qs + `.part_1 PARTITION OF ` + qs + `.part FOR VALUES FROM (0) TO (10)`,
		`CREATE TABLE ` + qs + `.no_columns ()`,
	} {
		exec(stmt)
	}

	attach(dsn, "pg", "READ_ONLY")
	attach(other.String(), "other", "READ_ONLY")
	d := &driver{name: "pg"}

	want, err := common.IntrospectCatalog(ctx, conn, "pg")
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
	if !hasTable(got, schema, "My Table") {
		t.Fatalf("Schema lacks the fixture: %+v", got)
	}

	proxy.Stop()
	if _, err := common.IntrospectCatalog(ctx, conn, "pg"); err == nil {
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

// TestSchemaSkipsSchemaCreatedLater creates a schema after the first
// Schema call. DuckDB keeps the schema list it read first, so it does not
// know the new schema. Schema leaves its tables out and still returns the
// rest, also while another attached catalog is down.
func TestSchemaSkipsSchemaCreatedLater(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse POSTGRES_DSN: %v", err)
	}
	proxy := drivertest.StartProxy(t, u.Host)
	other := *u
	other.Host = proxy.Addr()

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
	if err := common.EnsureExtension(ctx, conn, "postgres_scanner"); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][3]string{{dsn, "pgw", "READ_WRITE"}, {dsn, "pg", "READ_ONLY"}, {other.String(), "other", "READ_ONLY"}} {
		stmt := fmt.Sprintf(`ATTACH '%s' AS %s (TYPE postgres, %s)`, common.EscapeSQLString(a[0]), a[1], a[2])
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("attach %s: %v", a[1], err)
		}
	}
	exec := func(stmt string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, `CALL postgres_execute('pgw', '`+common.EscapeSQLString(stmt)+`')`); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	n := time.Now().UnixNano()
	early := fmt.Sprintf("sluice_early_%d", n)
	late := fmt.Sprintf("sluice_late_%d", n)
	t.Cleanup(func() {
		for _, s := range []string{early, late} {
			_, _ = conn.ExecContext(context.Background(),
				`CALL postgres_execute('pgw', 'DROP SCHEMA IF EXISTS `+s+` CASCADE')`)
		}
	})
	exec(`CREATE SCHEMA ` + early)
	exec(`CREATE TABLE ` + early + `.t (id int)`)

	d := &driver{name: "pg"}
	got, err := d.Schema(ctx, conn)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if !hasTable(got, early, "t") {
		t.Fatalf("Schema lacks %s.t: %+v", early, got)
	}

	exec(`CREATE SCHEMA ` + late)
	exec(`CREATE TABLE ` + late + `.t (id int)`)
	exec(`CREATE TABLE ` + early + `.t2 (id int)`)
	check := func(when string) {
		t.Helper()
		got, err := d.Schema(ctx, conn)
		if err != nil {
			t.Fatalf("Schema %s: %v", when, err)
		}
		if !hasTable(got, early, "t") || !hasTable(got, early, "t2") {
			t.Errorf("Schema %s lacks the tables of %s: %+v", when, early, got)
		}
		if hasTable(got, late, "t") {
			t.Errorf("Schema %s lists %s.t, which DuckDB cannot read", when, late)
		}
	}
	check("after the new schema")
	proxy.Stop()
	check("with the other catalog down")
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
