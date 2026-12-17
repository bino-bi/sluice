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
	e := newExec(t, executor.Config{})
	err := e.Scratch(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "ATTACH ':memory:' AS probe")
		return err
	})
	if err != nil {
		t.Fatalf("Scratch: %v", err)
	}
	want := errors.New("boom")
	if err := e.Scratch(ctx, func(context.Context, *sql.Conn) error { return want }); !errors.Is(err, want) {
		t.Fatalf("Scratch = %v, want the error of fn", err)
	}
}

// The images ship some extensions only in the configured directory, so
// the scratch instance must load them from there too.
func TestScratchUsesTheExtensionDirectory(t *testing.T) {
	dir := t.TempDir()
	e := newExec(t, executor.Config{Harden: executor.HardenConfig{ExtensionDirectory: dir}})
	var got string
	err := e.Scratch(context.Background(), func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT current_setting('extension_directory')").Scan(&got)
	})
	if err != nil {
		t.Fatalf("Scratch: %v", err)
	}
	if got != dir {
		t.Fatalf("extension_directory = %q, want %q", got, dir)
	}
}

// Queries keep running on the old instance while the new one attaches.
func TestRebuildDoesNotBlockQueriesWhileItAttaches(t *testing.T) {
	var block atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	e := newExec(t, executor.Config{
		MaxOpen: 4,
		AttachHook: func(context.Context, *sql.Conn) error {
			if block.Load() {
				close(entered)
				<-release
			}
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	block.Store(true)
	done := make(chan error, 1)
	go func() { done <- e.Rebuild(ctx) }()
	<-entered
	if _, err := runQuery(ctx, e, "SELECT 1"); err != nil {
		t.Fatalf("query during rebuild: %v", err)
	}
	if err := e.Ping(ctx); err != nil {
		t.Fatalf("ping during rebuild: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
}

// An Exclusive call that runs while the new instance attaches may change
// a catalog the new instance has as before, so the rebuild is dropped.
func TestRebuildDropsTheNewInstanceAfterAnExclusiveCall(t *testing.T) {
	var gen atomic.Int32
	var block atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	e := newExec(t, executor.Config{
		MaxOpen: 4,
		AttachHook: func(ctx context.Context, conn *sql.Conn) error {
			if block.Load() {
				close(entered)
				<-release
			}
			_, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH ':memory:' AS cat_%d", gen.Add(1)))
			return err
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	block.Store(true)
	done := make(chan error, 1)
	go func() { done <- e.Rebuild(ctx) }()
	<-entered
	if err := e.Exclusive(ctx, func(context.Context, *sql.Conn) error { return nil }); err != nil {
		t.Fatalf("Exclusive: %v", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("Rebuild succeeded after an Exclusive call")
	}
	if !hasCatalog(t, e, "cat_1") {
		t.Fatal("the old instance was replaced")
	}
}
