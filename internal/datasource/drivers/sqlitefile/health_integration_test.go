// SPDX-License-Identifier: AGPL-3.0-or-later
//go:build integration

package sqlitefile

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "modernc.org/sqlite"

	"github.com/bino-bi/sluice/internal/datasource/drivers/common"
	"github.com/bino-bi/sluice/internal/datasource/drivers/drivertest"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// TestHealthCheckIgnoresDeadPostgres attaches a SQLite source next to a
// Postgres catalog, then cuts the Postgres connection. The SQLite health
// check and schema read must still pass. Postgres is reached through a local TCP proxy so
// the test can take it down without stopping the server.
func TestHealthCheckIgnoresDeadPostgres(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse POSTGRES_DSN: %v", err)
	}
	proxy := drivertest.StartProxy(t, u.Host)
	u.Host = proxy.Addr()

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
	attach := `ATTACH '` + common.EscapeSQLString(u.String()) + `' AS pg (TYPE postgres, READ_ONLY)`
	if _, err := conn.ExecContext(ctx, attach); err != nil {
		t.Fatalf("attach postgres: %v", err)
	}

	path := filepath.Join(t.TempDir(), "shop.sqlite")
	fx, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.ExecContext(ctx, `CREATE TABLE customers (id INTEGER, email TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := fx.Close(); err != nil {
		t.Fatal(err)
	}
	shop, err := newDriver(ctx, pkgds.Spec{Name: "shop", Type: Type, Raw: map[string]any{"path": path}})
	if err != nil {
		t.Fatal(err)
	}
	if err := shop.Attach(ctx, conn, pkgds.AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := shop.HealthCheck(ctx, conn, pkgds.HealthOptions{}); err != nil {
		t.Fatalf("HealthCheck with Postgres up: %v", err)
	}

	proxy.Stop()
	// information_schema scans every catalog, so it now fails. This proves
	// the setup reproduces a dead Postgres catalog.
	var one int
	if err := conn.QueryRowContext(ctx,
		`SELECT 1 FROM information_schema.schemata WHERE catalog_name = 'shop' LIMIT 1`,
	).Scan(&one); err == nil {
		t.Fatal("information_schema still readable; Postgres is not down")
	}
	if err := shop.HealthCheck(ctx, conn, pkgds.HealthOptions{}); err != nil {
		t.Errorf("HealthCheck of shop failed because Postgres is down: %v", err)
	}
	sch, err := shop.Schema(ctx, conn)
	if err != nil {
		t.Fatalf("Schema of shop failed because Postgres is down: %v", err)
	}
	if len(sch.Schemas) != 1 || len(sch.Schemas[0].Tables) != 1 || sch.Schemas[0].Tables[0].Name != "customers" {
		t.Errorf("Schema of shop = %+v; want main.customers", sch)
	}
}
