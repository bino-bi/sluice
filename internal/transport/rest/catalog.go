// SPDX-License-Identifier: AGPL-3.0-or-later

package rest

import (
	"encoding/base64"
	stderrors "errors"
	"net/http"
	"strconv"

	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/policy"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/internal/schema"
	"github.com/bino-bi/sluice/pkg/apitypes"
	pkgerr "github.com/bino-bi/sluice/pkg/errors"
)

// The catalog routes call the same service methods as the MCP tools
// list_catalogs, list_tables and describe_table, so a client sees the
// same tables over both. Policy filtering lives in the service.

// handleListCatalogs is GET /v1/catalogs.
func (s *Server) handleListCatalogs(w http.ResponseWriter, r *http.Request) {
	user, _ := identity.FromContext(r.Context())
	if s.deps.Catalogs == nil {
		s.writeError(w, r, pkgerr.New(pkgerr.CodeInternal).WithMessage("catalog lister not configured"))
		return
	}
	catalogs, err := s.deps.Service.ListCatalogs(r.Context(), s.deps.Catalogs, user, requestFacts(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := apitypes.CatalogList{Catalogs: make([]apitypes.CatalogEntry, 0, len(catalogs))}
	for _, c := range catalogs {
		out.Catalogs = append(out.Catalogs, apitypes.CatalogEntry{Name: c.Name, Type: c.Type, Healthy: c.Healthy})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleListTables is GET /v1/catalogs/{catalog}/tables, with the query
// parameters schema, limit and cursor.
func (s *Server) handleListTables(w http.ResponseWriter, r *http.Request) {
	user, _ := identity.FromContext(r.Context())
	q := r.URL.Query()
	page, err := decodePage(q.Get("limit"), q.Get("cursor"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	tables, next, err := s.deps.Service.ListTables(r.Context(), r.PathValue("catalog"), q.Get("schema"), user, requestFacts(r), page)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := apitypes.TableList{Tables: make([]string, 0, len(tables))}
	for _, t := range tables {
		out.Tables = append(out.Tables, qualifiedName(t))
	}
	if next != "" {
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(next))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDescribeTable is GET /v1/tables/{table}, where table is a name as
// the table list returns it.
func (s *Server) handleDescribeTable(w http.ResponseWriter, r *http.Request) {
	user, _ := identity.FromContext(r.Context())
	name := r.PathValue("table")
	ref, err := parser.ParseTableName(name)
	if err != nil {
		s.writeError(w, r, pkgerr.Newf(pkgerr.CodeSyntax, "%s", err.Error()))
		return
	}
	entry, masks, err := s.deps.Service.DescribeTableMasks(r.Context(), ref, user, requestFacts(r))
	if err != nil {
		if stderrors.Is(err, schema.ErrUnknownTable) || stderrors.Is(err, schema.ErrUnknownCatalog) {
			err = pkgerr.Newf(pkgerr.CodeSyntax, "unknown table %s", name)
		}
		s.writeError(w, r, err)
		return
	}
	out := apitypes.TableDescription{Table: name, Columns: make([]apitypes.TableColumnInfo, 0, len(entry.Columns))}
	for _, c := range entry.Columns {
		mask, masked := masks[c.Name]
		out.Columns = append(out.Columns, apitypes.TableColumnInfo{
			Name: c.Name, Type: c.SQLType, Nullable: c.Nullable, Masked: masked, Mask: mask,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// decodePage reads limit and cursor. The cursor is base64url of the
// service cursor, as in the MCP tools.
func decodePage(limit, cursor string) (queryservice.Page, error) {
	var page queryservice.Page
	if limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil {
			return page, pkgerr.New(pkgerr.CodeSyntax).WithMessage("invalid limit")
		}
		page.Limit = n
	}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return page, pkgerr.New(pkgerr.CodeSyntax).WithMessage("invalid cursor")
		}
		page.After = string(raw)
	}
	return page, nil
}

// qualifiedName renders t as the MCP tools do: catalog[.schema].table.
func qualifiedName(t parser.TableRef) string {
	if t.Schema == "" {
		return t.Catalog + "." + t.Table
	}
	return t.Catalog + "." + t.Schema + "." + t.Table
}

func requestFacts(r *http.Request) *policy.RequestFacts {
	return policy.NewRequestFacts(r.Header, identity.RemoteIP(r))
}
