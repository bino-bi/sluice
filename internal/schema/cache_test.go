// SPDX-License-Identifier: AGPL-3.0-or-later

package schema_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgds "github.com/bino-bi/sluice/pkg/datasource"

	"github.com/bino-bi/sluice/internal/schema"
)

// fakeLoader is a Loader that records call counts and can be primed with
// successes and failures per catalog.
type fakeLoader struct {
	mu       sync.Mutex
	calls    map[string]int
	catalogs map[string]pkgds.Schema
	failOnce map[string]error
}

func newFakeLoader() *fakeLoader {
	return &fakeLoader{
		calls:    map[string]int{},
		catalogs: map[string]pkgds.Schema{},
		failOnce: map[string]error{},
	}
}

func (f *fakeLoader) set(cat string, sch pkgds.Schema) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.catalogs[cat] = sch
}

func (f *fakeLoader) primeErr(cat string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failOnce[cat] = err
}

func (f *fakeLoader) Load(_ context.Context, catalog string) (pkgds.Schema, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[catalog]++
	if err, ok := f.failOnce[catalog]; ok {
		delete(f.failOnce, catalog)
		return pkgds.Schema{}, err
	}
	if sch, ok := f.catalogs[catalog]; ok {
		return sch, nil
	}
	return pkgds.Schema{}, schema.ErrUnknownCatalog
}

func (f *fakeLoader) callCount(cat string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[cat]
}

func sampleSchema(cat string) pkgds.Schema {
	return pkgds.Schema{
		Catalog: cat,
		Schemas: []pkgds.SchemaNS{
			{
				Name: "public",
				Tables: []pkgds.Table{
					{Name: "orders", Columns: []pkgds.Column{
						{Name: "id", SQLType: "bigint", Position: 1},
						{Name: "customer_id", SQLType: "bigint", Position: 2},
					}},
					{Name: "customers", Columns: []pkgds.Column{
						{Name: "id", SQLType: "bigint", Position: 1},
						{Name: "email", SQLType: "text", Position: 2, Comment: "@pii:email"},
					}},
				},
			},
		},
	}
}

func TestCacheHitAfterFirstMiss(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})

	key := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	for i := range 5 {
		if _, err := c.Get(context.Background(), key); err != nil {
			t.Fatalf("Get #%d: %v", i, err)
		}
	}
	if n := loader.callCount("pg"); n != 1 {
		t.Errorf("Load called %d times; want exactly 1", n)
	}
}

func TestCacheMissUnknownTable(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})

	_, err := c.Get(context.Background(), schema.Key{Catalog: "pg", Schema: "public", Table: "ghosts"})
	if !errors.Is(err, schema.ErrUnknownTable) {
		t.Fatalf("err = %v; want ErrUnknownTable", err)
	}
}

func TestCacheUnknownCatalogPropagates(t *testing.T) {
	loader := newFakeLoader()
	c := schema.New(schema.Options{Loader: loader})

	_, err := c.Get(context.Background(), schema.Key{Catalog: "nosuch", Schema: "public", Table: "orders"})
	if !errors.Is(err, schema.ErrLoadFailed) {
		t.Fatalf("err = %v; want ErrLoadFailed", err)
	}
	if !errors.Is(err, schema.ErrUnknownCatalog) {
		t.Fatalf("err = %v; should also wrap ErrUnknownCatalog", err)
	}
}

func TestCacheInvalidate(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})

	key := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	c.Invalidate(key)
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	// Individual Invalidate forces the catalog to re-introspect on the
	// next miss, so Load is called twice.
	if n := loader.callCount("pg"); n != 2 {
		t.Errorf("Load called %d times; want 2 (initial + after-invalidate)", n)
	}
}

func TestCacheInvalidateCatalogForcesReload(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})

	key := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	c.InvalidateCatalog("pg")
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if n := loader.callCount("pg"); n != 2 {
		t.Errorf("Load called %d times; want 2", n)
	}
}

func TestCacheInvalidateAll(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	loader.set("mysql", sampleSchema("mysql"))
	c := schema.New(schema.Options{Loader: loader})

	ctx := context.Background()
	_, _ = c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "orders"})
	_, _ = c.Get(ctx, schema.Key{Catalog: "mysql", Schema: "public", Table: "orders"})
	c.InvalidateAll()
	if len(c.All()) != 0 {
		t.Fatalf("All() after InvalidateAll = %d entries; want 0", len(c.All()))
	}
}

func TestCacheConcurrentMissesDedupe(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})

	key := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	var wg sync.WaitGroup
	var errs atomic.Int32
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Get(context.Background(), key); err != nil {
				errs.Add(1)
			}
		}()
	}
	wg.Wait()
	if errs.Load() != 0 {
		t.Errorf("Get errored on %d goroutines", errs.Load())
	}
	if n := loader.callCount("pg"); n != 1 {
		t.Errorf("Load called %d times under contention; want 1", n)
	}
}

func TestCacheAllIsSorted(t *testing.T) {
	loader := newFakeLoader()
	loader.set("zeta", sampleSchema("zeta"))
	loader.set("alpha", sampleSchema("alpha"))
	c := schema.New(schema.Options{Loader: loader})

	c.Load(context.Background(), []string{"zeta", "alpha"})
	got := c.All()
	if len(got) == 0 {
		t.Fatal("All() is empty")
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Key.String() > got[i].Key.String() {
			t.Fatalf("All() not sorted: %s > %s", got[i-1].Key, got[i].Key)
		}
	}
}

func TestCacheServesStaleOnFailedReload(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()
	orders := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	customers := schema.Key{Catalog: "pg", Schema: "public", Table: "customers"}
	if _, err := c.Get(ctx, orders); err != nil {
		t.Fatal(err)
	}

	// The miss on the invalidated key reloads the catalog, and the reload fails.
	c.Invalidate(orders)
	loader.primeErr("pg", errors.New("network down"))
	if _, err := c.Get(ctx, orders); err == nil {
		t.Fatal("Get after failed reload: want error")
	}
	e, err := c.Get(ctx, customers)
	if err != nil {
		t.Fatalf("Get customers: %v", err)
	}
	if !e.Stale {
		t.Error("Entry.Stale = false; want true after failed reload")
	}
}

func TestNewPanicsWithoutLoader(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic")
		}
	}()
	_ = schema.New(schema.Options{})
}

// gatedLoader blocks every Load until release is closed. With firstEmpty
// the first Load returns a catalog without tables.
type gatedLoader struct {
	release    chan struct{}
	calls      atomic.Int32
	sch        pkgds.Schema
	firstEmpty bool
}

func (g *gatedLoader) Load(context.Context, string) (pkgds.Schema, error) {
	n := g.calls.Add(1)
	<-g.release
	if g.firstEmpty && n == 1 {
		return pkgds.Schema{}, nil
	}
	return g.sch, nil
}

// A lookup whose key differs from the cached one only in case, or names a
// table that does not exist, misses also after a load. Requests that
// waited for that load must not each run their own.
func TestCacheConcurrentMissesOfUncachedKeyDedupe(t *testing.T) {
	loader := &gatedLoader{release: make(chan struct{}), sch: pkgds.Schema{Schemas: []pkgds.SchemaNS{{
		Name:   "main",
		Tables: []pkgds.Table{{Name: "Customers", Columns: []pkgds.Column{{Name: "id"}}}},
	}}}}
	c := schema.New(schema.Options{Loader: loader})

	const n = 20
	var started, done sync.WaitGroup
	for range n {
		started.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			started.Done()
			_, err := c.Get(context.Background(), schema.Key{Catalog: "shop", Schema: "main", Table: "customers"})
			if !errors.Is(err, schema.ErrUnknownTable) {
				t.Errorf("err = %v, want ErrUnknownTable", err)
			}
		}()
	}
	started.Wait()
	// Let every goroutine reach the catalog lock before the first load ends.
	time.Sleep(50 * time.Millisecond)
	close(loader.release)
	done.Wait()

	if got := loader.calls.Load(); got != 1 {
		t.Errorf("Load called %d times for %d concurrent misses, want 1", got, n)
	}
	if len(c.All()) != 1 {
		t.Errorf("All() = %d entries, want the loaded table", len(c.All()))
	}
}

// A request that waited for a load must not skip its own when that load
// left the catalog without entries, as InvalidateAll does after a load.
// The first load here returns no tables, so the waiter must load again.
func TestCacheWaiterReloadsEmptyCatalog(t *testing.T) {
	loader := &gatedLoader{release: make(chan struct{}), firstEmpty: true, sch: pkgds.Schema{Schemas: []pkgds.SchemaNS{{
		Name:   "main",
		Tables: []pkgds.Table{{Name: "customers", Columns: []pkgds.Column{{Name: "id"}}}},
	}}}}
	c := schema.New(schema.Options{Loader: loader})

	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.Get(context.Background(), schema.Key{Catalog: "shop", Schema: "main", Table: "customers"})
			errs <- err
		}()
	}
	// Let both goroutines reach the catalog lock before the first load ends.
	time.Sleep(50 * time.Millisecond)
	close(loader.release)

	var found, unknown int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			found++
		case errors.Is(err, schema.ErrUnknownTable):
			unknown++
		default:
			t.Errorf("Get: %v", err)
		}
	}
	if found != 1 || unknown != 1 {
		t.Errorf("%d lookups found the table and %d did not, want 1 and 1", found, unknown)
	}
	if got := loader.calls.Load(); got != 2 {
		t.Errorf("Load called %d times, want 2", got)
	}
}

// A miss after InvalidateAll loads the catalog again.
func TestCacheMissAfterInvalidateAllReloads(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()
	key := schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}
	if _, err := c.Get(ctx, key); err != nil {
		t.Fatal(err)
	}
	c.InvalidateAll()
	if _, err := c.Get(ctx, key); err != nil {
		t.Fatalf("Get after InvalidateAll: %v", err)
	}
	if n := loader.callCount("pg"); n != 2 {
		t.Errorf("Load called %d times, want 2", n)
	}
}

// A reload must not take a table that still exists out of the cache, not
// even for a moment: a reader would see a masked table as unknown.
func TestCacheReloadKeepsEntriesVisible(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()
	if _, err := c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var missing atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if len(c.All()) != 2 {
				missing.Add(1)
			}
		}
	}()
	// Every miss of an unknown table reloads the catalog.
	for range 2000 {
		_, _ = c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "ghosts"})
	}
	close(stop)
	wg.Wait()
	if n := missing.Load(); n != 0 {
		t.Errorf("All() lost a table during a reload %d times", n)
	}
}

// A table dropped at the source leaves the cache on the next load.
func TestCacheReloadDropsRemovedTable(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()
	if _, err := c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "orders"}); err != nil {
		t.Fatal(err)
	}
	sch := sampleSchema("pg")
	sch.Schemas[0].Tables = sch.Schemas[0].Tables[:1] // orders only
	loader.set("pg", sch)
	_, _ = c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "ghosts"})
	if got := c.All(); len(got) != 1 || got[0].Key.Table != "orders" {
		t.Errorf("All() = %v, want orders only", got)
	}
}

// hookLoader runs a hook inside each Load, after it counted the call.
type hookLoader struct {
	*fakeLoader
	hook func()
}

func (h *hookLoader) Load(ctx context.Context, catalog string) (pkgds.Schema, error) {
	sch, err := h.fakeLoader.Load(ctx, catalog)
	if h.hook != nil {
		h.hook()
	}
	return sch, err
}

// Load is for callers that list tables. It must not read a catalog again
// that it already read: a listing tool would repeat the read on each call.
func TestCacheLoad_ReadsEachCatalogOnce(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	loader.set("empty", pkgds.Schema{Catalog: "empty"})
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()

	for range 3 {
		c.Load(ctx, []string{"pg", "empty"})
	}
	if got := len(c.All()); got != 2 {
		t.Fatalf("entries = %d, want the 2 tables of pg", got)
	}
	if loader.callCount("pg") != 1 || loader.callCount("empty") != 1 {
		t.Errorf("loads: pg=%d empty=%d, want 1 each", loader.callCount("pg"), loader.callCount("empty"))
	}

	// A catalog that Get loaded counts too.
	loader.set("my", sampleSchema("my"))
	if _, err := c.Get(ctx, schema.Key{Catalog: "my", Schema: "public", Table: "orders"}); err != nil {
		t.Fatal(err)
	}
	c.Load(ctx, []string{"my"})
	if loader.callCount("my") != 1 {
		t.Errorf("loads of my = %d, want 1", loader.callCount("my"))
	}

	// After the cache was emptied, every catalog is read again.
	c.InvalidateAll()
	c.Load(ctx, []string{"pg", "empty"})
	if loader.callCount("pg") != 2 || loader.callCount("empty") != 2 {
		t.Errorf("loads after InvalidateAll: pg=%d empty=%d, want 2 each", loader.callCount("pg"), loader.callCount("empty"))
	}
}

func TestCacheLoad_FailedCatalogWaitsBeforeRetry(t *testing.T) {
	loader := newFakeLoader() // knows no catalog: every load fails
	now := time.Now()
	c := schema.New(schema.Options{Loader: loader, Clock: func() time.Time { return now }})
	ctx := context.Background()

	for range 3 {
		c.Load(ctx, []string{"gone"})
	}
	if got := loader.callCount("gone"); got != 1 {
		t.Fatalf("loads = %d, want 1 before the retry time", got)
	}
	now = now.Add(schema.LoadRetry)
	c.Load(ctx, []string{"gone"})
	if got := loader.callCount("gone"); got != 2 {
		t.Errorf("loads = %d, want 2 after the retry time", got)
	}
	// A reload asks for a fresh read at once.
	c.InvalidateAll()
	c.Load(ctx, []string{"gone"})
	if got := loader.callCount("gone"); got != 3 {
		t.Errorf("loads = %d, want 3 after InvalidateAll", got)
	}
}

// A reload empties the cache. A load that was running then leaves only a
// part of the catalog behind, so the catalog must not count as read.
func TestCacheLoad_InvalidatedDuringLoadReadsAgain(t *testing.T) {
	loader := &hookLoader{fakeLoader: newFakeLoader()}
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()

	loader.hook = c.InvalidateAll
	c.Load(ctx, []string{"pg"})
	loader.hook = nil
	c.Load(ctx, []string{"pg"})
	if got := loader.callCount("pg"); got != 2 {
		t.Errorf("loads = %d, want a second read after the cache was emptied during the first", got)
	}
}

// ctxLoader fails with the error of the context when that has ended.
type ctxLoader struct{ *fakeLoader }

func (c *ctxLoader) Load(ctx context.Context, catalog string) (pkgds.Schema, error) {
	sch, err := c.fakeLoader.Load(ctx, catalog)
	if ctx.Err() != nil {
		return pkgds.Schema{}, ctx.Err()
	}
	return sch, err
}

// cancelLoader cancels the caller before the inner loader reads.
type cancelLoader struct {
	*ctxLoader
	cancel func()
}

func (c *cancelLoader) Load(ctx context.Context, catalog string) (pkgds.Schema, error) {
	if c.cancel != nil {
		c.cancel()
	}
	return c.ctxLoader.Load(ctx, catalog)
}

// A caller that goes away during the read must not make the next caller
// wait for LoadRetry: the data source did not fail.
func TestCacheLoad_CanceledCallerLeavesNoRetryWait(t *testing.T) {
	inner := &ctxLoader{fakeLoader: newFakeLoader()}
	inner.set("pg", sampleSchema("pg"))
	loader := &cancelLoader{ctxLoader: inner}
	c := schema.New(schema.Options{Loader: loader})

	// The caller is canceled while the read is in progress.
	live, stop := context.WithCancel(context.Background())
	loader.cancel = stop
	c.Load(live, []string{"pg"})
	loader.cancel = nil

	c.Load(context.Background(), []string{"pg"})
	if got := len(c.All()); got != 2 {
		t.Errorf("entries = %d, want the 2 tables of pg for the next caller", got)
	}
}

// A load that fails while a reload empties the cache must not leave a
// retry wait behind: the reload asked for a fresh read.
func TestCacheLoad_FailureDuringInvalidationIsForgotten(t *testing.T) {
	loader := &hookLoader{fakeLoader: newFakeLoader()} // knows no catalog
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()

	loader.hook = c.InvalidateAll
	c.Load(ctx, []string{"gone"})
	loader.hook = nil
	c.Load(ctx, []string{"gone"})
	if got := loader.callCount("gone"); got != 2 {
		t.Errorf("loads = %d, want a second read right after the reload", got)
	}
}

func TestCacheLoad_InvalidateCatalogReadsAgain(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{Loader: loader})
	ctx := context.Background()

	c.Load(ctx, []string{"pg", "gone"})
	c.InvalidateCatalog("pg")
	c.InvalidateCatalog("gone")
	c.Load(ctx, []string{"pg", "gone"})
	if loader.callCount("pg") != 2 || loader.callCount("gone") != 2 {
		t.Errorf("loads: pg=%d gone=%d, want 2 each after InvalidateCatalog", loader.callCount("pg"), loader.callCount("gone"))
	}
}

// Many listing calls at once read a catalog once.
func TestCacheLoad_ConcurrentCallersReadOnce(t *testing.T) {
	loader := &hookLoader{fakeLoader: newFakeLoader()}
	loader.set("pg", pkgds.Schema{Catalog: "pg"}) // no table: only the mark says it was read
	loader.hook = func() { time.Sleep(20 * time.Millisecond) }
	c := schema.New(schema.Options{Loader: loader})

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Load(context.Background(), []string{"pg"})
		}()
	}
	wg.Wait()
	if got := loader.callCount("pg"); got != 1 {
		t.Errorf("loads = %d, want 1", got)
	}
}

// A policy reload empties the cache. When the next load of a healthy
// catalog fails, its last good schema stays, marked stale, and the load
// is tried again after LoadRetry.
func TestCacheKeepsLastGoodSchemaOfHealthyCatalog(t *testing.T) {
	loader := newFakeLoader()
	loader.set("shop", sampleSchema("shop"))
	now := time.Now()
	c := schema.New(schema.Options{
		Loader:  loader,
		Clock:   func() time.Time { return now },
		Healthy: func(string) bool { return true },
	})
	ctx := context.Background()
	c.Load(ctx, []string{"shop"})

	c.InvalidateAll()
	loader.primeErr("shop", errors.New("IO Error: another catalog is down"))
	c.Load(ctx, []string{"shop"})
	if got := len(c.All()); got != 2 {
		t.Fatalf("entries after a failed load = %d, want 2", got)
	}
	e, err := c.Get(ctx, schema.Key{Catalog: "shop", Schema: "public", Table: "orders"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !e.Stale || len(e.Columns) != 2 {
		t.Errorf("entry = %+v, want the stale last good one", e)
	}
	if got := loader.callCount("shop"); got != 2 {
		t.Fatalf("loads = %d, want 2: the hit needs no load", got)
	}

	now = now.Add(schema.LoadRetry)
	c.Load(ctx, []string{"shop"})
	if got := loader.callCount("shop"); got != 3 {
		t.Fatalf("loads = %d, want 3 after the retry time", got)
	}
	e, err = c.Get(ctx, schema.Key{Catalog: "shop", Schema: "public", Table: "orders"})
	if err != nil || e.Stale {
		t.Errorf("after a good load: entry %+v, err %v; want fresh", e, err)
	}
}

// An unhealthy catalog fails closed: no last good schema.
func TestCacheDropsLastGoodSchemaOfUnhealthyCatalog(t *testing.T) {
	loader := newFakeLoader()
	loader.set("pg", sampleSchema("pg"))
	c := schema.New(schema.Options{
		Loader:  loader,
		Healthy: func(string) bool { return false },
	})
	ctx := context.Background()
	c.Load(ctx, []string{"pg"})
	c.InvalidateAll()
	loader.primeErr("pg", errors.New("IO Error: connection refused"))
	_, err := c.Get(ctx, schema.Key{Catalog: "pg", Schema: "public", Table: "orders"})
	if !errors.Is(err, schema.ErrLoadFailed) {
		t.Fatalf("Get = %v, want ErrLoadFailed", err)
	}
	if got := len(c.All()); got != 0 {
		t.Errorf("entries = %d, want 0", got)
	}
}

// InvalidateCatalog means the catalog changed, so its last good schema
// no longer holds.
func TestCacheInvalidateCatalogForgetsLastGoodSchema(t *testing.T) {
	loader := newFakeLoader()
	loader.set("shop", sampleSchema("shop"))
	c := schema.New(schema.Options{
		Loader:  loader,
		Healthy: func(string) bool { return true },
	})
	ctx := context.Background()
	c.Load(ctx, []string{"shop"})
	c.InvalidateCatalog("shop")
	loader.primeErr("shop", errors.New("IO Error"))
	c.Load(ctx, []string{"shop"})
	if got := len(c.All()); got != 0 {
		t.Errorf("entries = %d, want 0", got)
	}
}
