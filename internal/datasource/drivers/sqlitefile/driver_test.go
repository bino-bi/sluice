// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlitefile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "modernc.org/sqlite"

	"github.com/bino-bi/sluice/internal/datasource/drivers/common"

	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

func TestNewDriverRequiresPath(t *testing.T) {
	_, err := newDriver(context.Background(), pkgds.Spec{Name: "x", Type: Type, Raw: map[string]any{}})
	if err == nil {
		t.Fatal("expected error when path is missing")
	}
}

func TestNewDriverRequiresExistingFile(t *testing.T) {
	_, err := newDriver(context.Background(), pkgds.Spec{
		Name: "x",
		Type: Type,
		Raw:  map[string]any{"path": "/tmp/nope-this-file-does-not-exist-12345.sqlite"},
	})
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err not os.ErrNotExist: %v", err)
	}
}

func TestNewDriverSuccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "smoke.sqlite")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	ds, err := newDriver(context.Background(), pkgds.Spec{
		Name: "mydata",
		Type: Type,
		Raw:  map[string]any{"path": path},
	})
	if err != nil {
		t.Fatalf("newDriver: %v", err)
	}
	if ds.Name() != "mydata" {
		t.Errorf("Name = %q; want mydata", ds.Name())
	}
	if ds.Type() != Type {
		t.Errorf("Type = %q; want %q", ds.Type(), Type)
	}
	if !ds.Readonly() {
		t.Error("Readonly = false; want true (MVP is read-only)")
	}
	if err := ds.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestValidateIdentifier(t *testing.T) {
	ok := []string{"pg", "my_cat", "_x", "A$b", "cat_42"}
	bad := []string{"", "1cat", "my-cat", "cat;drop", `"quoted"`, "foo bar"}
	for _, s := range ok {
		if err := validateIdentifier(s); err != nil {
			t.Errorf("validateIdentifier(%q) = %v; want nil", s, err)
		}
	}
	for _, s := range bad {
		if err := validateIdentifier(s); err == nil {
			t.Errorf("validateIdentifier(%q) = nil; want error", s)
		}
	}
}

func TestEscapeSQLString(t *testing.T) {
	cases := map[string]string{
		`hello`:          `hello`,
		`it's tricky`:    `it''s tricky`,
		`'leading quote`: `''leading quote`,
	}
	for in, want := range cases {
		if got := escapeSQLString(in); got != want {
			t.Errorf("escapeSQLString(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestIsAlreadyAttached(t *testing.T) {
	if !isAlreadyAttached(errors.New("catalog my_cat is already attached")) {
		t.Error("should match 'already attached'")
	}
	if !isAlreadyAttached(errors.New("relation already exists")) {
		t.Error("should match 'already exists'")
	}
	if isAlreadyAttached(errors.New("something else")) {
		t.Error("should not match unrelated error")
	}
	if isAlreadyAttached(nil) {
		t.Error("nil error must not match")
	}
}

func TestFactoryRegisteredViaInit(t *testing.T) {
	_, ok := pkgds.Lookup(Type)
	if !ok {
		t.Fatal("sqlitefile driver did not self-register via init()")
	}
}

func TestHealthCheckMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gone.sqlite")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	ds, err := newDriver(context.Background(), pkgds.Spec{Name: "gone", Type: Type, Raw: map[string]any{"path": path}})
	if err != nil {
		t.Fatalf("newDriver: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// The file check runs before the query, so no connection is needed.
	if err := ds.HealthCheck(context.Background(), nil, pkgds.HealthOptions{}); err == nil {
		t.Fatal("HealthCheck passed for a removed file")
	}
	if ds.(*driver).lastProbeOK {
		t.Error("lastProbeOK = true after a failed check")
	}
}

// TestHealthCheckPerCatalog attaches two sources on one connection and
// breaks one of them. Only the broken one may report unhealthy.
func TestHealthCheckPerCatalog(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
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

	sources := map[string]pkgds.DataSource{}
	for _, name := range []string{"shop", "other"} {
		path := filepath.Join(dir, name+".sqlite")
		// An empty file is a valid, empty SQLite database.
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ds, err := newDriver(ctx, pkgds.Spec{Name: name, Type: Type, Raw: map[string]any{"path": path}})
		if err != nil {
			t.Fatalf("newDriver %s: %v", name, err)
		}
		if err := ds.Attach(ctx, conn, pkgds.AttachOptions{}); err != nil {
			t.Fatalf("Attach %s: %v", name, err)
		}
		if err := ds.HealthCheck(ctx, conn, pkgds.HealthOptions{}); err != nil {
			t.Fatalf("HealthCheck %s on a valid file: %v", name, err)
		}
		sources[name] = ds
	}

	garbage := []byte("this is not a sqlite database, just some bytes that fill the header")
	if err := os.WriteFile(filepath.Join(dir, "other.sqlite"), garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sources["other"].HealthCheck(ctx, conn, pkgds.HealthOptions{}); err == nil {
		t.Error("HealthCheck passed for a file that is not a database")
	}
	if err := sources["shop"].HealthCheck(ctx, conn, pkgds.HealthOptions{}); err != nil {
		t.Errorf("HealthCheck shop failed because of another catalog: %v", err)
	}
}

// TestSchemaMatchesInformationSchema compares Schema with what DuckDB's
// information_schema reports for the same file, the query Schema used
// before it stopped reading other catalogs.
func TestSchemaMatchesInformationSchema(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	full := filepath.Join(dir, "full.sqlite")
	fx, err := sql.Open("sqlite", full)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE orders (id INTEGER PRIMARY KEY AUTOINCREMENT, amount NUMERIC(10,2), note TEXT NOT NULL, at TIMESTAMP, f REAL, b BLOB, x)`,
		`CREATE TABLE "My Table" (id INT, "Odd.Col" TEXT, "it's" INT)`,
		`CREATE TABLE "a.b" (x INT)`,
		`CREATE TABLE "Quote""d" (x INT)`,
		`CREATE TABLE wr (k TEXT PRIMARY KEY, v INT) WITHOUT ROWID`,
		`CREATE VIEW v_orders AS SELECT id, amount FROM orders`,
		`CREATE INDEX ix ON orders (note)`,
		`INSERT INTO orders (amount, note) VALUES (1.5, 'n')`,
		`ANALYZE`,
	} {
		if _, err := fx.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := fx.Close(); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.sqlite")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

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

	for name, path := range map[string]string{"shop": full, "nothing": empty} {
		ds, err := newDriver(ctx, pkgds.Spec{Name: name, Type: Type, Raw: map[string]any{"path": path}})
		if err != nil {
			t.Fatal(err)
		}
		if err := ds.Attach(ctx, conn, pkgds.AttachOptions{}); err != nil {
			t.Fatal(err)
		}
		want, err := common.IntrospectCatalog(ctx, conn, name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ds.Schema(ctx, conn)
		if err != nil {
			t.Fatalf("Schema %s: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Schema %s:\n got  %+v\n want %+v", name, got, want)
		}
	}
}

// attachTables writes a SQLite file with n small tables, attaches it as
// catalog wide and returns the driver and the connection.
func attachTables(tb testing.TB, n int) (pkgds.DataSource, *sql.Conn) {
	tb.Helper()
	ctx := context.Background()
	path := filepath.Join(tb.TempDir(), "wide.sqlite")
	fx, err := sql.Open("sqlite", path)
	if err != nil {
		tb.Fatal(err)
	}
	tx, err := fx.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	for i := range n {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE t%d (id INTEGER, name TEXT, v REAL)`, i)); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	if err := fx.Close(); err != nil {
		tb.Fatal(err)
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	ds, err := newDriver(ctx, pkgds.Spec{Name: "wide", Type: Type, Raw: map[string]any{"path": path}})
	if err != nil {
		tb.Fatal(err)
	}
	if err := ds.Attach(ctx, conn, pkgds.AttachOptions{}); err != nil {
		tb.Fatal(err)
	}
	return ds, conn
}

// fastestSchema returns the shortest of three Schema runs.
func fastestSchema(t *testing.T, ds pkgds.DataSource, conn *sql.Conn) time.Duration {
	t.Helper()
	best := time.Duration(math.MaxInt64)
	for range 3 {
		start := time.Now()
		if _, err := ds.Schema(context.Background(), conn); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(start))
	}
	return best
}

// TestSchemaTimeGrowsLinearly reads 100 and 800 tables. Linear work takes
// about 8 times as long for 800. One statement per table outside a
// transaction made it about 30 times, because each statement read the
// table list of the file again.
func TestSchemaTimeGrowsLinearly(t *testing.T) {
	small, smallConn := attachTables(t, 100)
	large, largeConn := attachTables(t, 800)
	ts := fastestSchema(t, small, smallConn)
	tl := fastestSchema(t, large, largeConn)
	ratio := float64(tl) / float64(ts)
	t.Logf("100 tables: %v, 800 tables: %v, ratio %.1f", ts, tl, ratio)
	if ratio > 16 {
		t.Errorf("800 tables took %v, 100 took %v: ratio %.1f, want about 8", tl, ts, ratio)
	}
}

func BenchmarkSchema2000Tables(b *testing.B) {
	ds, conn := attachTables(b, 2000)
	ctx := context.Background()
	b.Run("pragma_table_info", func(b *testing.B) {
		for b.Loop() {
			if _, err := ds.Schema(ctx, conn); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("information_schema", func(b *testing.B) {
		for b.Loop() {
			if _, err := common.IntrospectCatalog(ctx, conn, "wide"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
