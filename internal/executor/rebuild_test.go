// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bino-bi/sluice/internal/executor"
)

// hasCatalog reports whether the current instance has catalog name.
func hasCatalog(t *testing.T, e *executor.Executor, name string) bool {
	t.Helper()
	n, err := runQuery(context.Background(), e,
		fmt.Sprintf("SELECT 1 FROM duckdb_databases() WHERE database_name = '%s'", name))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return n == 1
}

func TestRebuildSwapsToANewHardenedInstance(t *testing.T) {
	var gen atomic.Int32
	var fail atomic.Bool
	e := newExec(t, executor.Config{
		MaxOpen: 4,
		AttachHook: func(ctx context.Context, conn *sql.Conn) error {
			if fail.Load() {
				return errors.New("source down")
			}
			_, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH ':memory:' AS cat_%d", gen.Add(1)))
			return err
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !hasCatalog(t, e, "cat_1") {
		t.Fatal("first instance lacks cat_1")
	}

	// A result opened on the old instance stays readable.
	resp, err := e.Execute(ctx, executor.Request{SQL: "SELECT * FROM range(100000)"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	defer func() { _ = resp.Rows.Close() }()
	if !resp.Rows.Next() {
		t.Fatalf("no first row: %v", resp.Rows.Err())
	}

	if err := e.Rebuild(ctx); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !hasCatalog(t, e, "cat_2") || hasCatalog(t, e, "cat_1") {
		t.Fatal("new instance does not hold exactly cat_2")
	}
	n := 1
	for resp.Rows.Next() {
		n++
	}
	if err := resp.Rows.Err(); err != nil || n != 100000 {
		t.Fatalf("old result read %d rows, err %v", n, err)
	}

	// The new instance is hardened like the first.
	conn, err := e.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ext bool
	if err := conn.QueryRowContext(ctx, "SELECT current_setting('enable_external_access')").Scan(&ext); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if ext {
		t.Error("enable_external_access is true after Rebuild")
	}

	// A failed rebuild keeps the instance in use.
	fail.Store(true)
	if err := e.Rebuild(ctx); err == nil {
		t.Fatal("Rebuild with a failing hook succeeded")
	}
	if !hasCatalog(t, e, "cat_2") {
		t.Fatal("failed Rebuild replaced the instance")
	}
}

func TestScratchRunsOnAFreshInstance(t *testing.T) {
	ctx := context.Background()
	err := executor.Scratch(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "ATTACH ':memory:' AS probe")
		return err
	})
	if err != nil {
		t.Fatalf("Scratch: %v", err)
	}
	want := errors.New("boom")
	if err := executor.Scratch(ctx, func(context.Context, *sql.Conn) error { return want }); !errors.Is(err, want) {
		t.Fatalf("Scratch = %v, want the error of fn", err)
	}
}
