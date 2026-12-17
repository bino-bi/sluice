// SPDX-License-Identifier: AGPL-3.0-or-later

package rest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/policy"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/internal/schema"
	"github.com/bino-bi/sluice/internal/transport/mcp"
	"github.com/bino-bi/sluice/internal/transport/rest"
	pkgapi "github.com/bino-bi/sluice/pkg/apitypes"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// fakeSchemaCache serves a fixed set of tables.
type fakeSchemaCache struct{ entries []*schema.Entry }

func (f *fakeSchemaCache) Get(_ context.Context, key schema.Key) (*schema.Entry, error) {
	for _, e := range f.entries {
		if e.Key == key {
			return e, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", schema.ErrUnknownTable, key)
}
func (f *fakeSchemaCache) All() []*schema.Entry           { return f.entries }
func (f *fakeSchemaCache) Invalidate(schema.Key)          {}
func (f *fakeSchemaCache) InvalidateCatalog(string)       {}
func (f *fakeSchemaCache) InvalidateAll()                 {}
func (f *fakeSchemaCache) Load(context.Context, []string) {}

// oneTablePolicy lets the client read shop.main.orders only, with a hash
// mask on its email column.
type oneTablePolicy struct{ fakePolicy }

func (*oneTablePolicy) Evaluate(_ context.Context, in policy.Input) (*policy.Decision, error) {
	for _, t := range in.Tables {
		if t.Catalog != "shop" || t.Schema != "main" || t.Table != "orders" {
			return &policy.Decision{Outcome: policy.OutcomeDeny}, nil
		}
	}
	return &policy.Decision{Outcome: policy.OutcomeAllow, ColumnMasks: map[string]*policy.CompiledMask{
		"shop.main.orders.email": {TableKey: "shop.main.orders", Column: "email", Type: pkgapi.MaskHash, Policy: "mask-email"},
	}}, nil
}

type fakeCatalogs struct{}

func (fakeCatalogs) List(context.Context) []queryservice.CatalogInfo {
	return []queryservice.CatalogInfo{
		{Name: "shop", Type: "duckdb", Healthy: true},
		{Name: "hr", Type: "postgres", Healthy: true},
	}
}

func catalogService(t *testing.T) *queryservice.Service {
	t.Helper()
	cols := []pkgds.Column{
		{Name: "id", SQLType: "INTEGER"},
		{Name: "email", SQLType: "VARCHAR", Nullable: true},
	}
	return queryservice.New(queryservice.Options{
		Parser:   &fakeParser{},
		Policy:   &oneTablePolicy{},
		Rewriter: &fakeRewriter{},
		Executor: &fakeExec{},
		Audit:    &fakeAudit{},
		Schema: &fakeSchemaCache{entries: []*schema.Entry{
			{Key: schema.Key{Catalog: "hr", Schema: "main", Table: "salaries"}, Columns: cols},
			{Key: schema.Key{Catalog: "shop", Schema: "main", Table: "customers"}, Columns: cols},
			{Key: schema.Key{Catalog: "shop", Schema: "main", Table: "orders"}, Columns: cols},
		}},
		Clock: func() time.Time { return time.Unix(1713600000, 0) },
	})
}

func getJSON(t *testing.T, srv *rest.Server, path string, out any) int {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if out != nil && w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s: %v", w.Body.String(), err)
		}
	}
	return w.Code
}

// callTool runs one MCP tool over Streamable HTTP and decodes its
// structured output into out.
func callTool(t *testing.T, session *sdkmcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s: tool error: %+v", name, res.Content)
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("%s: marshal: %v", name, err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("%s: decode %s: %v", name, b, err)
	}
}

// A client with access to one table sees that table and no other, over
// REST as over MCP.
func TestCatalogRoutes_SameAsMCP(t *testing.T) {
	t.Parallel()
	svc := catalogService(t)
	id := &stubIdentifier{user: &identity.UserCtx{Subject: "alice"}}
	srv := rest.New(rest.Config{Listen: ":0"}, rest.Deps{Service: svc, Identifier: id, Catalogs: fakeCatalogs{}})

	mcpSrv, err := mcp.New(mcp.Config{Transport: mcp.TransportStreamableHTTP, HTTPListen: "127.0.0.1:0"},
		mcp.Deps{Service: svc, Identifier: id, Catalogs: fakeCatalogs{}})
	if err != nil {
		t.Fatalf("mcp.New: %v", err)
	}
	ts := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(ts.Close)
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &sdkmcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	var restCatalogs, mcpCatalogs pkgapi.CatalogList
	if code := getJSON(t, srv, "/v1/catalogs", &restCatalogs); code != http.StatusOK {
		t.Fatalf("GET /v1/catalogs: %d", code)
	}
	callTool(t, session, "list_catalogs", map[string]any{}, &mcpCatalogs)
	want := []pkgapi.CatalogEntry{{Name: "shop", Type: "duckdb", Healthy: true}}
	if !reflect.DeepEqual(restCatalogs.Catalogs, want) || !reflect.DeepEqual(mcpCatalogs.Catalogs, want) {
		t.Fatalf("catalogs: rest %+v mcp %+v want %+v", restCatalogs.Catalogs, mcpCatalogs.Catalogs, want)
	}

	var restTables, mcpTables pkgapi.TableList
	if code := getJSON(t, srv, "/v1/catalogs/shop/tables", &restTables); code != http.StatusOK {
		t.Fatalf("GET tables: %d", code)
	}
	callTool(t, session, "list_tables", map[string]any{"catalog": "shop"}, &mcpTables)
	if !reflect.DeepEqual(restTables.Tables, []string{"shop.main.orders"}) || !reflect.DeepEqual(restTables, mcpTables) {
		t.Fatalf("tables: rest %+v mcp %+v", restTables, mcpTables)
	}
	var hrTables pkgapi.TableList
	if code := getJSON(t, srv, "/v1/catalogs/hr/tables", &hrTables); code != http.StatusOK || len(hrTables.Tables) != 0 {
		t.Fatalf("hr tables: %d %+v", code, hrTables)
	}

	var desc pkgapi.TableDescription
	if code := getJSON(t, srv, "/v1/tables/shop.main.orders", &desc); code != http.StatusOK {
		t.Fatalf("describe: %d", code)
	}
	var mcpDesc struct {
		Table   string `json:"table"`
		Columns []struct {
			Name     string `json:"name"`
			Type     string `json:"type"`
			Nullable bool   `json:"nullable"`
		} `json:"columns"`
	}
	callTool(t, session, "describe_table", map[string]any{"table": "shop.main.orders"}, &mcpDesc)
	wantCols := []pkgapi.TableColumnInfo{
		{Name: "id", Type: "INTEGER"},
		{Name: "email", Type: "VARCHAR", Nullable: true, Masked: true, Mask: pkgapi.MaskHash},
	}
	if desc.Table != "shop.main.orders" || !reflect.DeepEqual(desc.Columns, wantCols) {
		t.Fatalf("describe: got %+v", desc)
	}
	for i, c := range mcpDesc.Columns {
		if c.Name != desc.Columns[i].Name || c.Type != desc.Columns[i].Type || c.Nullable != desc.Columns[i].Nullable {
			t.Fatalf("describe column %d: rest %+v mcp %+v", i, desc.Columns[i], c)
		}
	}

	// A table the client may not read is denied, as over MCP.
	if code := getJSON(t, srv, "/v1/tables/shop.main.customers", nil); code != http.StatusForbidden {
		t.Fatalf("describe denied table: got %d want 403", code)
	}
}

func TestCatalogRoutes_Paging(t *testing.T) {
	t.Parallel()
	srv := rest.New(rest.Config{Listen: ":0"}, rest.Deps{
		Service:    newListingSvc(t),
		Identifier: &stubIdentifier{user: &identity.UserCtx{Subject: "x"}},
	})
	var walked []string
	path := "/v1/catalogs/shop/tables?limit=2"
	for range 10 {
		var page pkgapi.TableList
		if code := getJSON(t, srv, path, &page); code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, code)
		}
		walked = append(walked, page.Tables...)
		if page.NextCursor == "" {
			break
		}
		path = "/v1/catalogs/shop/tables?limit=2&cursor=" + page.NextCursor
	}
	if want := []string{"shop.main.t0", "shop.main.t1", "shop.main.t2", "shop.main.t3", "shop.main.t4"}; !reflect.DeepEqual(walked, want) {
		t.Fatalf("walked %q want %q", walked, want)
	}
	if code := getJSON(t, srv, "/v1/catalogs/shop/tables?cursor=!!!", nil); code != http.StatusBadRequest {
		t.Fatalf("bad cursor: got %d want 400", code)
	}
	if code := getJSON(t, srv, "/v1/tables/shop.main.nope", nil); code != http.StatusBadRequest {
		t.Fatalf("unknown table: got %d want 400", code)
	}
}

func newListingSvc(t *testing.T) *queryservice.Service {
	t.Helper()
	var entries []*schema.Entry
	for i := range 5 {
		entries = append(entries, &schema.Entry{Key: schema.Key{Catalog: "shop", Schema: "main", Table: fmt.Sprintf("t%d", i)}})
	}
	return queryservice.New(queryservice.Options{
		Parser:   &fakeParser{},
		Policy:   &fakePolicy{},
		Rewriter: &fakeRewriter{},
		Executor: &fakeExec{},
		Audit:    &fakeAudit{},
		Schema:   &fakeSchemaCache{entries: entries},
		Clock:    func() time.Time { return time.Unix(1713600000, 0) },
	})
}

func TestCatalogRoutes_Unauthorized401(t *testing.T) {
	t.Parallel()
	srv := rest.New(rest.Config{Listen: ":0"}, rest.Deps{
		Identifier: &stubIdentifier{err: identity.ErrNoCredential},
		Catalogs:   fakeCatalogs{},
	})
	for _, path := range []string{"/v1/catalogs", "/v1/catalogs/shop/tables", "/v1/tables/shop.main.orders"} {
		if code := getJSON(t, srv, path, nil); code != http.StatusUnauthorized {
			t.Fatalf("GET %s: got %d want 401", path, code)
		}
	}
}
