// SPDX-License-Identifier: AGPL-3.0-or-later

package queryservice_test

import (
	"context"
	"maps"
	"testing"

	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/internal/schema"
	pkgapi "github.com/bino-bi/sluice/pkg/apitypes"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// describeMaskPolicies masks customers.name for interns only, and every
// placed_* column of orders by a wildcard.
const describeMaskPolicies = `
apiVersion: sluice.bino.bi/v1alpha1
kind: ColumnMaskPolicy
metadata:
  name: mask-intern-name
  priority: 50
spec:
  match:
    any:
      - subjects:
          groups: ["interns"]
        resources: { catalogs: ["shop"], schemas: ["main"], tables: ["customers"], columns: ["name"] }
  mask:
    type: "null"
---
apiVersion: sluice.bino.bi/v1alpha1
kind: ColumnMaskPolicy
metadata:
  name: mask-placed
  priority: 50
spec:
  match:
    any:
      - resources: { catalogs: ["shop"], schemas: ["main"], tables: ["orders"], columns: ["placed_*"] }
  mask:
    type: "null"
`

// DescribeTableMasks reports the masks the real policy engine applies to
// the subject, so a masked column never reads as unmasked.
func TestDescribeTableMasks_RealEngine(t *testing.T) {
	cols := func(names ...string) []pkgds.Column {
		out := make([]pkgds.Column, len(names))
		for i, n := range names {
			out[i] = pkgds.Column{Name: n, SQLType: "VARCHAR"}
		}
		return out
	}
	cache := &fakeSchemaCache{entries: []*schema.Entry{
		{Key: schema.Key{Catalog: "shop", Schema: "main", Table: "customers"}, Columns: cols("id", "name", "email", "tenant_id", "created_at")},
		{Key: schema.Key{Catalog: "shop", Schema: "main", Table: "orders"}, Columns: cols("id", "customer_id", "total_cents", "tenant_id", "placed_at")},
	}}
	svc, _, _ := newSeededHelloSluiceServiceOpts(t, nil, "", func(o *queryservice.Options) { o.Schema = cache }, describeMaskPolicies)
	intern := &identity.UserCtx{Subject: "ivy", Groups: []string{"analytics", "interns"}, Claims: map[string]any{"tenantId": "acme"}}
	for _, tc := range []struct {
		name  string
		user  *identity.UserCtx
		table string
		want  map[string]pkgapi.MaskType
	}{
		{"mask for every subject", helloUser(), "customers", map[string]pkgapi.MaskType{"email": pkgapi.MaskNull}},
		{"mask for the matching subject", intern, "customers", map[string]pkgapi.MaskType{"email": pkgapi.MaskNull, "name": pkgapi.MaskNull}},
		{"wildcard column pattern", helloUser(), "orders", map[string]pkgapi.MaskType{"placed_at": pkgapi.MaskNull}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := parser.TableRef{Catalog: "shop", Schema: "main", Table: tc.table}
			entry, masks, err := svc.DescribeTableMasks(context.Background(), ref, tc.user, nil)
			if err != nil {
				t.Fatalf("DescribeTableMasks: %v", err)
			}
			if len(entry.Columns) == 0 {
				t.Fatal("no columns")
			}
			if !maps.Equal(masks, tc.want) {
				t.Fatalf("masks = %v, want %v", masks, tc.want)
			}
		})
	}
}

// The query result names the columns a post-query mask rewrites, with the
// mask type, so a transport can report their real value type.
func TestExecute_PostMaskedColumns(t *testing.T) {
	svc, _, _ := newHelloSluiceService(t, jitterTotalPolicy)
	res, err := svc.Execute(context.Background(), queryservice.QueryRequest{
		SQL:    "SELECT id, total_cents FROM shop.main.orders",
		User:   helloUser(),
		Origin: queryservice.OriginREST,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	drainRows(t, res)
	if want := map[int]pkgapi.MaskType{1: pkgapi.MaskJitter}; !maps.Equal(res.PostMasked, want) {
		t.Fatalf("PostMasked = %v, want %v", res.PostMasked, want)
	}
}
