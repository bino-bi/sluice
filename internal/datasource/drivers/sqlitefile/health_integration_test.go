// SPDX-License-Identifier: AGPL-3.0-or-later
//go:build integration

package sqlitefile

import (
	"context"
	"database/sql"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/datasource/drivers/common"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// TestHealthCheckIgnoresDeadPostgres attaches a SQLite source next to a
// Postgres catalog, then cuts the Postgres connection. The SQLite health
// check must still pass. Postgres is reached through a local TCP proxy so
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
	proxy := startProxy(t, u.Host)
	u.Host = proxy.addr()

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
	if err := os.WriteFile(path, nil, 0o600); err != nil {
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

	proxy.stop()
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
}

type tcpProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func startProxy(t *testing.T, upstream string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &tcpProxy{ln: ln}
	t.Cleanup(p.stop)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, up)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()
	return p
}

func (p *tcpProxy) addr() string { return p.ln.Addr().String() }

// stop closes the listener and every open connection, so new and
// existing Postgres connections fail.
func (p *tcpProxy) stop() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
