// SPDX-License-Identifier: AGPL-3.0-or-later

package common

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

// TestIntrospectTablesSkipsUnknownRelation lists a table and a schema that
// DuckDB does not know between known tables. They are left out, and the
// tables after them are still read although the failed read aborted the
// transaction.
func TestIntrospectTablesSkipsUnknownRelation(t *testing.T) {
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
	for _, stmt := range []string{
		`ATTACH ':memory:' AS cat`,
		`CREATE TABLE cat.main.a (id INTEGER NOT NULL, label VARCHAR)`,
		`CREATE SCHEMA cat.s2`,
		`CREATE TABLE cat.s2.z (x DECIMAL(10,2))`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	list := `SELECT * FROM (VALUES ('main', 'a'), ('main', 'gone'), ('nosuch', 'b'), ('s2', 'z')) v(s, t)`
	got, err := IntrospectTables(ctx, conn, "cat", list)
	if err != nil {
		t.Fatalf("IntrospectTables: %v", err)
	}
	want, err := IntrospectCatalog(ctx, conn, "cat")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// The connection is usable and not left in a transaction.
	if _, err := conn.ExecContext(ctx, `BEGIN TRANSACTION`); err != nil {
		t.Fatalf("connection left in a transaction: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `ROLLBACK`)
}
