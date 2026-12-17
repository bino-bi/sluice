// SPDX-License-Identifier: AGPL-3.0-or-later

package queryservice

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/bino-bi/sluice/internal/audit"
	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/policy"
	"github.com/bino-bi/sluice/internal/rewriter"
	"github.com/bino-bi/sluice/internal/schema"
	pkgapi "github.com/bino-bi/sluice/pkg/apitypes"
	pkgerr "github.com/bino-bi/sluice/pkg/errors"
)

// ExplainInput captures a "would this query be allowed?" request. Either
// Table or SimulatedSQL must be set.
type ExplainInput struct {
	User         *identity.UserCtx
	Facts        *policy.RequestFacts
	Table        parser.TableRef
	SimulatedSQL string
	Origin       Origin
}

// Explain delegates to the policy engine, wrapping the call in an
// admin-action audit event. The engine renders the same decision the
// live path would produce.
func (s *Service) Explain(ctx context.Context, in ExplainInput) (*pkgapi.ExplainResult, error) {
	start := s.opts.Clock()
	qid := pkgerr.NewQueryID()

	// The admin API asks about another subject, so its call must not use
	// up that subject's rate limit.
	limited := in.User
	if in.Origin == OriginAdmin {
		limited = nil
	}
	release, err := s.admit(ctx, limited)
	if err != nil {
		rec := &audit.Record{
			EventType: audit.EventAdminAction,
			QueryID:   qid,
			Origin:    string(in.Origin),
			Subject:   subjectFromUser(in.User),
			Message:   "policy explain",
			Decision:  audit.DecisionError,
		}
		setErrorCode(rec, err)
		s.emit(ctx, rec, start)
		return nil, pkgerr.FromError(err).WithQueryID(qid)
	}
	defer release()

	var (
		ast    parser.AST
		shape  parser.QueryShape
		tables []parser.TableRef
	)
	if in.SimulatedSQL != "" {
		a, err := s.opts.Parser.Parse(ctx, in.SimulatedSQL)
		if err != nil {
			return nil, parseErrToAPI(err, qid)
		}
		ast = a
		shape = a.Shape()
		tables = a.Tables()
	}
	if in.Table.Table != "" {
		tables = append(tables, in.Table)
	}

	// Without SQL the question is about a read of the table.
	result, err := s.opts.Policy.Explain(ctx, policy.Input{
		User: in.User, AST: ast, Shape: shape, Tables: tables, Now: start,
		Action: pkgapi.ActionSelect, Request: in.Facts,
	})
	rec := &audit.Record{
		EventType: audit.EventAdminAction,
		QueryID:   qid,
		Origin:    string(in.Origin),
		Subject:   subjectFromUser(in.User),
		Tables:    tablesToStrings(tables),
		Catalogs:  catalogsFromTables(tables),
		Message:   "policy explain",
	}
	if err != nil {
		err = s.policyErrToAPI(err, qid)
		setErrorCode(rec, err)
		rec.Decision = audit.DecisionError
	} else if result != nil {
		rec.Decision = result.Effective.Decision
	}
	s.emit(ctx, rec, start)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CatalogInfo summarises one attached data source. The queryservice
// doesn't own datasource state; the transport layer feeds a CatalogLister
// implementation that wraps *datasource.Registry.
type CatalogInfo struct {
	Name        string
	Type        string
	Healthy     bool
	SchemaCount int
}

// CatalogLister is the narrow interface the transport provides to expose
// catalogs without forcing internal/queryservice to depend on
// internal/datasource.
type CatalogLister interface {
	List(ctx context.Context) []CatalogInfo
}

// ListCatalogs returns the attached catalogs the user is able to see. A
// catalog is hidden when every table the schema cache knows about in it is
// denied to the user; catalogs with no known tables stay visible (the
// operator attached them and we cannot prove they are off-limits).
func (s *Service) ListCatalogs(ctx context.Context, lister CatalogLister, user *identity.UserCtx, facts *policy.RequestFacts) ([]CatalogInfo, error) {
	if lister == nil {
		return nil, pkgerr.New(pkgerr.CodeInternal).WithMessage("catalog lister not configured")
	}
	release, err := s.admit(ctx, user)
	if err != nil {
		return nil, err
	}
	defer release()
	all := lister.List(ctx)
	if s.opts.Schema == nil {
		return all, nil
	}
	s.loadCatalogs(ctx, "")
	known := map[string]bool{}
	visible := map[string]bool{}
	for _, e := range s.opts.Schema.All() {
		if e == nil {
			continue
		}
		known[e.Key.Catalog] = true
		// One visible table shows the catalog.
		if visible[e.Key.Catalog] {
			continue
		}
		if s.tableVisible(ctx, user, facts, parser.TableRef{Catalog: e.Key.Catalog, Schema: e.Key.Schema, Table: e.Key.Table}) {
			visible[e.Key.Catalog] = true
		}
	}
	out := make([]CatalogInfo, 0, len(all))
	for _, c := range all {
		if known[c.Name] && !visible[c.Name] {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// Page bounds a table listing. Limit <= 0 selects DefaultListLimit and
// values above MaxListLimit are clamped. After is the qualified name of
// the last table already seen ("" starts from the beginning).
type Page struct {
	Limit int
	After string
}

// Listing bounds. Unbounded dumps are an agent-context hazard; callers
// page with the returned cursor instead.
const (
	DefaultListLimit = 500
	MaxListLimit     = 1000
)

// ListTables reports the tables in (catalog, schemaName) that user is
// allowed to read. Backed by schema.Cache; each candidate is checked
// against the policy engine so schema discovery respects access control.
// The second return value is the cursor for the next page ("" when the
// listing is exhausted).
func (s *Service) ListTables(ctx context.Context, catalog, schemaName string, user *identity.UserCtx, facts *policy.RequestFacts, page Page) ([]parser.TableRef, string, error) {
	release, err := s.admit(ctx, user)
	if err != nil {
		return nil, "", err
	}
	defer release()
	if s.catalogDown(catalog) {
		// A caller who cannot see the catalog gets the empty list it got
		// before, so the error does not tell it that the catalog exists.
		if s.catalogHidden(ctx, user, facts, catalog) {
			return []parser.TableRef{}, "", nil
		}
		return nil, "", sourceUnavailable(catalog)
	}
	s.loadCatalogs(ctx, catalog)
	return s.listVisible(ctx, user, facts, page, func(e *schema.Entry) bool {
		if e.Key.Catalog != catalog {
			return false
		}
		return schemaName == "" || e.Key.Schema == schemaName
	})
}

// listVisible walks the schema cache in stable qualified-name order,
// applies match and the policy visibility gate, and returns up to one
// page. Pagination happens after visibility filtering so pages are dense
// (a page of N is N tables the caller can actually query). The cursor is
// the qualified name of the last returned table.
func (s *Service) listVisible(ctx context.Context, user *identity.UserCtx, facts *policy.RequestFacts, page Page, match func(*schema.Entry) bool) ([]parser.TableRef, string, error) {
	if s.opts.Schema == nil {
		return nil, "", pkgerr.New(pkgerr.CodeInternal).WithMessage("schema cache not configured")
	}
	limit := page.Limit
	switch {
	case limit <= 0:
		limit = DefaultListLimit
	case limit > MaxListLimit:
		limit = MaxListLimit
	}

	candidates := make([]parser.TableRef, 0, 64)
	down := map[string]bool{}
	for _, e := range s.opts.Schema.All() {
		if e == nil || !match(e) {
			continue
		}
		// The cache may still hold the tables of a source that is down.
		// They cannot be read, so they are not listed.
		isDown, ok := down[e.Key.Catalog]
		if !ok {
			isDown = s.catalogDown(e.Key.Catalog)
			down[e.Key.Catalog] = isDown
		}
		if isDown {
			continue
		}
		candidates = append(candidates, parser.TableRef{
			Catalog: e.Key.Catalog,
			Schema:  e.Key.Schema,
			Table:   e.Key.Table,
		})
	}
	// All() is sorted by Key.String(); re-sort by the qualified rendering
	// the cursor uses so the walk order and the cursor comparison can
	// never disagree (they differ only around empty schema names).
	sort.Slice(candidates, func(i, j int) bool {
		return qualifiedName(candidates[i]) < qualifiedName(candidates[j])
	})

	// limit comes from the client. It is clamped above; the explicit
	// guard keeps the bound visible at the allocation for static analysis.
	capacity := len(candidates)
	if limit < capacity {
		capacity = limit
	}
	if capacity > MaxListLimit {
		capacity = MaxListLimit
	}
	out := make([]parser.TableRef, 0, capacity)
	next := ""
	for _, ref := range candidates {
		if page.After != "" && qualifiedName(ref) <= page.After {
			continue
		}
		if !s.tableVisible(ctx, user, facts, ref) {
			continue
		}
		if len(out) == limit {
			// One more visible entry exists beyond the page: hand out a
			// cursor pointing at the last returned table.
			next = qualifiedName(out[len(out)-1])
			break
		}
		out = append(out, ref)
	}
	return out, next, nil
}

// qualifiedName renders ref as catalog[.schema].table, collapsing an
// empty schema. Must match the MCP transport's rendering: cursors are
// compared against these strings.
func qualifiedName(t parser.TableRef) string {
	if t.Schema == "" {
		return t.Catalog + "." + t.Table
	}
	return t.Catalog + "." + t.Schema + "." + t.Table
}

// DescribeTable returns the cached schema.Entry for ref, refreshing on
// miss. Access is checked first so an agent cannot enumerate the columns
// of a table policy denies it. Errors propagate untouched (schema.Cache
// already returns domain-appropriate sentinels).
func (s *Service) DescribeTable(ctx context.Context, ref parser.TableRef, user *identity.UserCtx, facts *policy.RequestFacts) (*schema.Entry, error) {
	entry, _, err := s.describe(ctx, ref, user, facts)
	return entry, err
}

// DescribeTableMasks is DescribeTable plus the enforced column masks that
// apply to user on ref, keyed by column name as the entry lists it. The
// masks come from the same policy decision as the access check.
func (s *Service) DescribeTableMasks(ctx context.Context, ref parser.TableRef, user *identity.UserCtx, facts *policy.RequestFacts) (*schema.Entry, map[string]pkgapi.MaskType, error) {
	entry, dec, err := s.describe(ctx, ref, user, facts)
	if err != nil {
		return nil, nil, err
	}
	key := parser.FoldASCII(ref.Catalog + "." + ref.Schema + "." + ref.Table)
	masks := map[string]pkgapi.MaskType{}
	for _, c := range entry.Columns {
		if m, ok := rewriter.MaskForColumn(dec.ColumnMasks, key, c.Name); ok {
			masks[c.Name] = m.Type
		}
	}
	return entry, masks, nil
}

func (s *Service) describe(ctx context.Context, ref parser.TableRef, user *identity.UserCtx, facts *policy.RequestFacts) (*schema.Entry, *policy.Decision, error) {
	if s.opts.Schema == nil {
		return nil, nil, pkgerr.New(pkgerr.CodeInternal).WithMessage("schema cache not configured")
	}
	release, err := s.admit(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	dec, ok := s.tableDecision(ctx, user, facts, ref)
	if !ok {
		return nil, nil, pkgerr.New(pkgerr.CodeACLDenied).WithMessage("access to table denied")
	}
	if s.catalogDown(ref.Catalog) {
		return nil, nil, sourceUnavailable(ref.Catalog)
	}
	key := schema.Key{Catalog: ref.Catalog, Schema: ref.Schema, Table: ref.Table}
	entry, err := s.opts.Schema.Get(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	return entry, dec, nil
}

// AccessibleTables returns one page of the tables (optionally restricted
// to catalog) that user is allowed to read, across all known catalogs.
// Backs the MCP list_accessible_tables tool so an agent can discover what
// it may query without probing by trial and error. The second return
// value is the next-page cursor ("" when exhausted).
func (s *Service) AccessibleTables(ctx context.Context, user *identity.UserCtx, facts *policy.RequestFacts, catalog string, page Page) ([]parser.TableRef, string, error) {
	release, err := s.admit(ctx, user)
	if err != nil {
		return nil, "", err
	}
	defer release()
	s.loadCatalogs(ctx, catalog)
	return s.listVisible(ctx, user, facts, page, func(e *schema.Entry) bool {
		return catalog == "" || e.Key.Catalog == catalog
	})
}

// loadCatalogs makes the schema cache read the tables of every attached
// catalog, or only of catalog when that is set. A query loads a schema
// only for a filtered or masked table, so without this a listing shows
// nothing after a start or a reload. A data source that is down is left
// out.
func (s *Service) loadCatalogs(ctx context.Context, catalog string) {
	if s.opts.Schema == nil || s.opts.Catalogs == nil {
		return
	}
	var want []string
	for _, c := range s.opts.Catalogs() {
		if catalog != "" && c != catalog {
			continue
		}
		if s.catalogDown(c) {
			continue
		}
		want = append(want, c)
	}
	s.opts.Schema.Load(ctx, want)
}

// tableVisible reports whether user may read ref — i.e. the policy engine
// does not deny an access to it. Used by every metadata surface so schema
// discovery cannot leak tables the caller could not query. facts are those
// of the request, so a policy on headers or the client IP decides as for a
// query.
func (s *Service) tableVisible(ctx context.Context, user *identity.UserCtx, facts *policy.RequestFacts, ref parser.TableRef) bool {
	_, ok := s.tableDecision(ctx, user, facts, ref)
	return ok
}

// tableDecision returns the policy decision for a read of ref and whether
// it lets user see the table.
func (s *Service) tableDecision(ctx context.Context, user *identity.UserCtx, facts *policy.RequestFacts, ref parser.TableRef) (*policy.Decision, bool) {
	if s.opts.Policy == nil {
		return nil, false
	}
	dec, err := s.opts.Policy.Evaluate(ctx, policy.Input{
		User: user, Tables: []parser.TableRef{ref}, Action: pkgapi.ActionSelect,
		Request: facts,
	})
	if err != nil || dec == nil {
		return nil, false
	}
	return dec, dec.Outcome != policy.OutcomeDeny
}

// catalogHidden applies the rule of ListCatalogs: a catalog is hidden from
// user when the schema cache knows tables of it and policy denies all of
// them.
func (s *Service) catalogHidden(ctx context.Context, user *identity.UserCtx, facts *policy.RequestFacts, catalog string) bool {
	if s.opts.Schema == nil {
		return false
	}
	known := false
	for _, e := range s.opts.Schema.All() {
		// The same case rule as catalogDown, or a miscased name would
		// skip the policy check and reveal the catalog.
		if e == nil || !strings.EqualFold(e.Key.Catalog, catalog) {
			continue
		}
		known = true
		if s.tableVisible(ctx, user, facts, parser.TableRef{Catalog: e.Key.Catalog, Schema: e.Key.Schema, Table: e.Key.Table}) {
			return false
		}
	}
	return known
}

// catalogDown reports whether the data source of catalog is not attached
// or failed its last health test.
func (s *Service) catalogDown(catalog string) bool {
	if s.opts.SourceDetached != nil && s.opts.SourceDetached(catalog) {
		return true
	}
	return s.opts.SourceDown != nil && s.opts.SourceDown(catalog)
}

func sourceUnavailable(catalog string) error {
	return pkgerr.New(pkgerr.CodeDataSourceUnavailable).
		WithMessage(fmt.Sprintf("data source %q is unavailable", catalog))
}
