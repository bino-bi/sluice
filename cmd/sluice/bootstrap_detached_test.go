// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/parserbackend"
	"github.com/bino-bi/sluice/internal/queryservice"
	pkgerr "github.com/bino-bi/sluice/pkg/errors"
)

// detachedPolicies allows analytics to read both sources and masks the
// email column of the source that is down at start.
const detachedPolicies = `apiVersion: sluice.bino.bi/v1alpha1
kind: SqlAccessPolicy
metadata: { name: allow-both, priority: 100 }
spec:
  effect: allow
  match:
    any:
      - subjects: { groups: ["analytics"] }
        resources: { catalogs: ["good", "bad"] }
---
apiVersion: sluice.bino.bi/v1alpha1
kind: ColumnMaskPolicy
metadata: { name: mask-email, priority: 50 }
spec:
  match:
    any:
      - resources: { catalogs: ["bad"], columns: ["email"] }
  mask:
    type: "null"
`

// writeDuckDB writes a DuckDB file at path with the table main.people.
func writeDuckDB(t *testing.T, path string) {
	t.Helper()
	c, err := duckdb.NewConnector(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(c)
	_, err = db.Exec(`CREATE TABLE people AS SELECT 1 AS id, 'a@example.com' AS email`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
}

// detachedFixture writes the source good, the source bad as a file that
// is no DuckDB database, the policies and a server config. It returns
// the config, the policy directory and the path of bad.
func detachedFixture(t *testing.T, failFast bool) (cfg, policies, bad string) {
	t.Helper()
	if !parserbackend.Implemented {
		t.Skip("buildRuntime refuses the stub parser backend (-tags=pure_parser)")
	}
	dir := t.TempDir()
	good := filepath.Join(dir, "good.duckdb")
	writeDuckDB(t, good)
	bad = filepath.Join(dir, "bad.duckdb")
	if err := os.WriteFile(bad, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	policies = filepath.Join(dir, "policies.d")
	if err := os.MkdirAll(policies, 0o750); err != nil {
		t.Fatal(err)
	}
	sources := `apiVersion: sluice.bino.bi/v1alpha1
kind: DataSource
metadata: { name: good }
spec: { type: duckdb_file, path: ` + good + ` }
---
apiVersion: sluice.bino.bi/v1alpha1
kind: DataSource
metadata: { name: bad }
spec: { type: duckdb_file, path: ` + bad + ` }
`
	for name, body := range map[string]string{"sources.yaml": sources, "access.yaml": detachedPolicies} {
		if err := os.WriteFile(filepath.Join(policies, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ff := "false"
	if failFast {
		ff = "true"
	}
	cfg = filepath.Join(dir, "sluice.yaml")
	server := "policies:\n  directory: " + policies + "\n  reload: false" +
		"\naudit:\n  file:\n    path: " + filepath.Join(dir, "audit") +
		"\ndatasources:\n  failFast: " + ff +
		"\nrest:\n  readyDetails: true\n"
	if err := os.WriteFile(cfg, []byte(server), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, policies, bad
}

type readyBody struct {
	Status      string `json:"status"`
	DataSources struct {
		Healthy   int `json:"healthy"`
		Total     int `json:"total"`
		Unhealthy []struct {
			Name  string `json:"name"`
			Error string `json:"error"`
		} `json:"unhealthy"`
	} `json:"datasources"`
}

func getReady(t *testing.T, deps *runtimeDeps) (int, readyBody, string) {
	t.Helper()
	w := httptest.NewRecorder()
	deps.rest.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/ready", nil))
	raw := w.Body.String()
	var b readyBody
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return w.Code, b, raw
}

func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestStartWithASourceThatCannotAttach(t *testing.T) {
	cfg, policies, bad := detachedFixture(t, false)
	deps, _ := startRuntime(t, cfg, policies)

	// The good source works.
	res, err := sluiceQuery(t, deps, "SELECT id FROM good.main.people")
	if err != nil {
		t.Fatalf("query on good: %v", err)
	}
	if got := readAll(t, res.Rows); len(got) != 1 || got[0] != "1" {
		t.Fatalf("good rows = %v", got)
	}

	// The bad one fails closed and names the source.
	_, err = sluiceQuery(t, deps, "SELECT id FROM bad.main.people")
	apiErr := pkgerr.FromError(err)
	if err == nil || apiErr.Code != pkgerr.CodeDataSourceUnavailable || !strings.Contains(apiErr.Message, `"bad"`) {
		t.Fatalf("query on bad: %v, want ERR_DATASOURCE_UNAVAILABLE naming bad", err)
	}

	waitUntil(t, 5*time.Second, "good healthy", func() bool {
		_, b, _ := getReady(t, deps)
		return b.DataSources.Healthy == 1
	})
	code, body, raw := getReady(t, deps)
	if code != http.StatusServiceUnavailable || body.Status != "degraded" || body.DataSources.Total != 2 {
		t.Fatalf("ready = %d %s, want 503 degraded 1/2", code, raw)
	}
	if len(body.DataSources.Unhealthy) != 1 || body.DataSources.Unhealthy[0].Name != "bad" ||
		!strings.HasPrefix(body.DataSources.Unhealthy[0].Error, "attach: ") {
		t.Fatalf("ready unhealthy = %s, want bad with its attach error", raw)
	}

	// No table of bad is listed as readable.
	if _, _, err := deps.service.ListTables(context.Background(), "bad", "", analyst, nil, queryservice.Page{}); pkgerr.FromError(err).Code != pkgerr.CodeDataSourceUnavailable {
		t.Fatalf("ListTables(bad) = %v, want ERR_DATASOURCE_UNAVAILABLE", err)
	}
	tables, _, err := deps.service.AccessibleTables(context.Background(), analyst, nil, "", queryservice.Page{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tables {
		if tb.Catalog == "bad" {
			t.Fatalf("AccessibleTables lists %v of the detached source", tb)
		}
	}
	if _, err := deps.service.DescribeTable(context.Background(), parser.TableRef{Catalog: "bad", Schema: "main", Table: "people"}, analyst, nil); pkgerr.FromError(err).Code != pkgerr.CodeDataSourceUnavailable {
		t.Fatalf("DescribeTable(bad) = %v, want ERR_DATASOURCE_UNAVAILABLE", err)
	}

	// The source comes back: it turns healthy without a restart.
	tmp := bad + ".new"
	writeDuckDB(t, tmp)
	if err := os.Rename(tmp, bad); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, "bad healthy", func() bool {
		code, _, _ := getReady(t, deps)
		return code == http.StatusOK
	})
	if _, b, raw := getReady(t, deps); b.DataSources.Healthy != 2 || strings.Contains(raw, "unhealthy") {
		t.Fatalf("ready after recovery = %s", raw)
	}

	// Queries work again, and the mask still applies.
	res, err = sluiceQuery(t, deps, "SELECT email FROM bad.main.people")
	if err != nil {
		t.Fatalf("query on bad after recovery: %v", err)
	}
	if got := readAll(t, res.Rows); len(got) != 1 || got[0] == "a@example.com" {
		t.Fatalf("bad email = %v, want the masked value", got)
	}
	res, err = sluiceQuery(t, deps, "SELECT id FROM good.main.people")
	if err != nil {
		t.Fatalf("query on good after recovery: %v", err)
	}
	_ = readAll(t, res.Rows)
}

func TestStartWithASourceThatCannotAttach_FailFastStops(t *testing.T) {
	cfg, policies, _ := detachedFixture(t, true)
	_, err := buildRuntime(context.Background(), cfg, policies)
	if err == nil || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("start = %v, want a failure that names bad", err)
	}
}

func TestStartWithAConfigError_StopsInBothModes(t *testing.T) {
	for _, failFast := range []bool{true, false} {
		for name, spec := range map[string]string{
			"unknown type":       "{ type: oracle, connection: x }",
			"missing connection": "{ type: postgres }",
		} {
			cfg, policies, _ := detachedFixture(t, failFast)
			body := "apiVersion: sluice.bino.bi/v1alpha1\nkind: DataSource\nmetadata: { name: broken }\nspec: " + spec + "\n"
			if err := os.WriteFile(filepath.Join(policies, "broken.yaml"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			deps, err := buildRuntime(context.Background(), cfg, policies)
			if err == nil {
				closeDeps(t, deps)
				t.Errorf("failFast=%v %s: start succeeded", failFast, name)
			} else if !strings.Contains(err.Error(), "DataSource/broken") {
				t.Errorf("failFast=%v %s: start = %v, want the error of broken", failFast, name, err)
			}
		}
	}
}
