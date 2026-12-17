// SPDX-License-Identifier: AGPL-3.0-or-later

package rest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bino-bi/sluice/internal/executor"
	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/pgquery"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/internal/transport/rest"
)

// typedSQL returns one row of each type the typed answer must cover, and
// a row of NULLs. The BIGINT is above 2^53.
const typedSQL = `SELECT * FROM (VALUES
	(12.50::DECIMAL(18,2), DATE '2024-01-02', TIMESTAMPTZ '2024-01-02 03:04:05.123456+00', 9007199254740993::BIGINT, 'x'::VARCHAR, true),
	(NULL, NULL, NULL, NULL, NULL, NULL)
) t(d, dt, ts, big, s, b)`

var typedColumnTypes = []string{"DECIMAL(18,2)", "DATE", "TIMESTAMP WITH TIME ZONE", "BIGINT", "VARCHAR", "BOOLEAN"}

// newDuckServer serves the REST routes over a real DuckDB executor, so the
// column types and scanned values are the real ones.
func newDuckServer(t *testing.T) *rest.Server {
	t.Helper()
	ctx := context.Background()
	exec, err := executor.New(ctx, executor.Config{Harden: executor.HardenConfig{Threads: 1}})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	t.Cleanup(func() { _ = exec.Close() })
	svc := queryservice.New(queryservice.Options{
		Parser:   &fakeParser{},
		Policy:   &fakePolicy{},
		Rewriter: &fakeRewriter{},
		Executor: exec,
		Audit:    &fakeAudit{},
		Clock:    func() time.Time { return time.Unix(1713600000, 0) },
	})
	return rest.New(rest.Config{Listen: ":0"}, rest.Deps{
		Service:    svc,
		Identifier: &stubIdentifier{user: &identity.UserCtx{Subject: "x"}},
	})
}

func postJSON(t *testing.T, srv *rest.Server, path string, body any, accept string) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200: %s", w.Code, w.Body.String())
	}
	return w
}

func TestHandleQuery_TypedValues(t *testing.T) {
	t.Parallel()
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": typedSQL, "typed_values": true}, "")

	dec := json.NewDecoder(w.Body)
	dec.UseNumber()
	var body struct {
		QueryID     string   `json:"query_id"`
		Columns     []string `json:"columns"`
		ColumnTypes []string `json:"column_types"`
		Rows        [][]any  `json:"rows"`
		RowCount    int64    `json:"row_count"`
		Truncated   bool     `json:"truncated"`
	}
	if err := dec.Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(body.ColumnTypes, typedColumnTypes) {
		t.Fatalf("column_types: got %q want %q", body.ColumnTypes, typedColumnTypes)
	}
	if body.QueryID == "" || body.RowCount != 2 || body.Truncated {
		t.Fatalf("query_id/row_count/truncated: %+v", body)
	}
	want := []any{"12.50", "2024-01-02", "2024-01-02T03:04:05.123456Z", "9007199254740993", "x", "true"}
	if len(body.Rows) != 2 || !reflect.DeepEqual(body.Rows[0], want) {
		t.Fatalf("row 0: got %#v want %#v", body.Rows, want)
	}
	for i, v := range body.Rows[1] {
		if v != nil {
			t.Fatalf("row 1 column %d: got %#v want null", i, v)
		}
	}
}

// The order of the keys lets a streaming client read query_id and the
// types before the rows.
func TestHandleQuery_TypedValuesKeyOrder(t *testing.T) {
	t.Parallel()
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": "SELECT 1::INTEGER AS n", "typed_values": true}, "")
	body := w.Body.String()
	want := `"columns":["n"]` + "\n" + `,"column_types":["INTEGER"],"rows":[[1]],"row_count":1,"truncated":false}`
	if !strings.HasPrefix(body, `{"query_id":"`) || !strings.HasSuffix(body, want) {
		t.Fatalf("body: got %q, want it to end with %q", body, want)
	}
}

// Without typed_values the answer is the one clients got before the field
// existed, byte for byte.
func TestHandleQuery_WithoutTypedValuesUnchanged(t *testing.T) {
	t.Parallel()
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": typedSQL}, "")
	qid := w.Header().Get("X-Query-Id")
	want := `{"query_id":"` + qid + `","columns":["d","dt","ts","big","s","b"]` + "\n" +
		`,"rows":[[{"Width":18,"Scale":2,"Value":1250},"2024-01-02T00:00:00Z","2024-01-02T03:04:05.123456Z",9007199254740993,"x",true],` +
		`[null,null,null,null,null,null]],"row_count":2,"truncated":false}`
	if got := w.Body.String(); got != want {
		t.Fatalf("body:\n got %q\nwant %q", got, want)
	}
	if got := headerNames(w.Header()); !reflect.DeepEqual(got, jsonHeaderNames) {
		t.Fatalf("headers: got %q want %q", got, jsonHeaderNames)
	}

	w = postJSON(t, newRealServer(t), "/v1/query", map[string]any{"sql": "SELECT 1 AS id, 'hi' AS name"}, "")
	qid = w.Header().Get("X-Query-Id")
	want = `{"query_id":"` + qid + `","columns":["id","name"]` + "\n" + `,"rows":[[1,"hi"]],"row_count":1,"truncated":false}`
	if got := w.Body.String(); got != want {
		t.Fatalf("body:\n got %q\nwant %q", got, want)
	}
}

func TestHandleQuery_CSVColumnTypes(t *testing.T) {
	t.Parallel()
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": typedSQL, "format": "csv", "typed_values": true}, "")
	var got []string
	if err := json.Unmarshal([]byte(w.Header().Get("X-Sluice-Column-Types")), &got); err != nil {
		t.Fatalf("X-Sluice-Column-Types %q: %v", w.Header().Get("X-Sluice-Column-Types"), err)
	}
	if !reflect.DeepEqual(got, typedColumnTypes) {
		t.Fatalf("X-Sluice-Column-Types: got %q want %q", got, typedColumnTypes)
	}
	// The body is unchanged: NULL is still an empty field.
	want := "d,dt,ts,big,s,b\n12.5,2024-01-02T00:00:00Z,2024-01-02T03:04:05.123456Z,9007199254740993,x,true\n,,,,,\n"
	if w.Body.String() != want {
		t.Fatalf("body:\n got %q\nwant %q", w.Body.String(), want)
	}
}

// The headers of an answer without typed_values, as before the field
// existed. CSV adds its trailers.
var (
	jsonHeaderNames = []string{"Content-Type", "X-Query-Id", "X-Request-Id"}
	csvHeaderNames  = []string{"Content-Type", "Trailer", "X-Query-Id", "X-Request-Id", "X-Sluice-Row-Count", "X-Sluice-Truncated"}
)

func headerNames(h http.Header) []string {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Without typed_values the CSV answer has the headers and body it had
// before the field existed.
func TestHandleQuery_CSVWithoutTypedValuesUnchanged(t *testing.T) {
	t.Parallel()
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": typedSQL, "format": "csv"}, "")
	if got := headerNames(w.Header()); !reflect.DeepEqual(got, csvHeaderNames) {
		t.Fatalf("headers: got %q want %q", got, csvHeaderNames)
	}
	want := "d,dt,ts,big,s,b\n12.5,2024-01-02T00:00:00Z,2024-01-02T03:04:05.123456Z,9007199254740993,x,true\n,,,,,\n"
	if w.Body.String() != want {
		t.Fatalf("body:\n got %q\nwant %q", w.Body.String(), want)
	}
}

// Infinite dates and timestamps come out as the words DuckDB casts back.
func TestHandleQuery_TypedValuesInfinity(t *testing.T) {
	t.Parallel()
	sql := `SELECT DATE 'infinity' AS d1, DATE '-infinity' AS d2,
		TIMESTAMP 'infinity' AS t1, TIMESTAMP '-infinity' AS t2,
		TIMESTAMPTZ 'infinity' AS z1, TIMESTAMPTZ '-infinity' AS z2,
		'infinity'::TIMESTAMP_NS AS n1, '-infinity'::TIMESTAMP_NS AS n2`
	w := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{"sql": sql, "typed_values": true}, "")
	var body struct {
		ColumnTypes []string   `json:"column_types"`
		Rows        [][]string `json:"rows"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []string{"infinity", "-infinity", "infinity", "-infinity", "infinity", "-infinity", "infinity", "-infinity"}
	if len(body.Rows) != 1 || !reflect.DeepEqual(body.Rows[0], want) {
		t.Fatalf("rows: got %q want %q (types %q)", body.Rows, want, body.ColumnTypes)
	}

	// DuckDB casts each word back to the same value.
	back := postJSON(t, newDuckServer(t), "/v1/query", map[string]any{
		"sql": `SELECT 'infinity'::DATE = DATE 'infinity', '-infinity'::TIMESTAMPTZ = TIMESTAMPTZ '-infinity'`,
	}, "")
	if !strings.Contains(back.Body.String(), `"rows":[[true,true]]`) {
		t.Fatalf("cast back: %s", back.Body.String())
	}
}

func TestHandleSample_MetaInAuditRecord(t *testing.T) {
	t.Parallel()
	aud := &fakeAudit{}
	svc := queryservice.New(queryservice.Options{
		Parser:   pgquery.New(parser.Options{}),
		Policy:   &fakePolicy{},
		Rewriter: &fakeRewriter{},
		Executor: &fakeExec{},
		Audit:    aud,
		Clock:    func() time.Time { return time.Unix(1713600000, 0) },
	})
	srv := rest.New(rest.Config{Listen: ":0"}, rest.Deps{
		Service:    svc,
		Identifier: &stubIdentifier{user: &identity.UserCtx{Subject: "x"}},
	})
	w := postSample(srv, `{"table":"shop.main.products","rows":2,"meta":{"dashboard":"sales"},"typed_values":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"column_types":[""]`) {
		t.Fatalf("body has no column_types: %s", w.Body.String())
	}
	aud.mu.Lock()
	defer aud.mu.Unlock()
	found := false
	for _, r := range aud.records {
		if r.ClientMeta["dashboard"] == "sales" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no audit record carries client_meta dashboard=sales: %d records", len(aud.records))
	}
}

func newRealServer(t *testing.T) *rest.Server {
	t.Helper()
	return rest.New(rest.Config{Listen: ":0"}, rest.Deps{
		Service:    newRealService(t),
		Identifier: &stubIdentifier{user: &identity.UserCtx{Subject: "x"}},
	})
}
