// SPDX-License-Identifier: Apache-2.0

package apitypes

// QueryRequest is the REST + MCP wire shape for a query.
type QueryRequest struct {
	SQL       string         `json:"sql"`
	Params    []any          `json:"params,omitempty"`
	MaxRows   int            `json:"max_rows,omitempty"`
	TimeoutMS int            `json:"timeout_ms,omitempty"`
	Format    ResponseFormat `json:"format,omitempty"`
	// Meta carries free-form correlation key/values (dashboard id,
	// upstream user, ticket ref). Recorded on the audit access record as
	// client_meta, size-capped server-side.
	Meta map[string]string `json:"meta,omitempty"`
	// TypedValues asks for column_types in the JSON answer and for every
	// value as null, a string or a number in a fixed text form.
	TypedValues bool `json:"typed_values,omitempty"`
}

// SampleRequest is the REST wire shape of POST /v1/sample. Rows and Rate
// of 0 read as absent. Seed is a pointer because 0 is a valid seed.
type SampleRequest struct {
	Table      string         `json:"table"`
	Columns    []string       `json:"columns,omitempty"`
	Rows       int64          `json:"rows,omitempty"`
	Rate       float64        `json:"rate,omitempty"`
	Method     SampleMethod   `json:"method,omitempty"`
	StratifyBy []string       `json:"stratify_by,omitempty"`
	Seed       *int64         `json:"seed,omitempty"`
	Where      string         `json:"where,omitempty"`
	Format     ResponseFormat `json:"format,omitempty"`
	// Meta and TypedValues mean the same as on QueryRequest.
	Meta        map[string]string `json:"meta,omitempty"`
	TypedValues bool              `json:"typed_values,omitempty"`
}

// SampleMethod names a method of the sample endpoint. It is not a
// SampleMode: a policy must not accept stratified.
type SampleMethod string

const (
	SampleMethodReservoir  SampleMethod = "reservoir"
	SampleMethodBernoulli  SampleMethod = "bernoulli"
	SampleMethodSystem     SampleMethod = "system"
	SampleMethodStratified SampleMethod = "stratified"
)

// ResponseFormat names the response encoding. FormatJSON is the default
// used when a client does not set Format explicitly.
type ResponseFormat string

const (
	FormatJSON  ResponseFormat = "json"
	FormatCSV   ResponseFormat = "csv"
	FormatArrow ResponseFormat = "arrow"
)

// QueryResponse is the successful wire shape for a query.
type QueryResponse struct {
	QueryID string   `json:"query_id"`
	Columns []string `json:"columns"`
	// ColumnTypes holds one DuckDB type name per column. It is set only
	// when the request sets TypedValues.
	ColumnTypes []string `json:"column_types,omitempty"`
	Rows        [][]any  `json:"rows"`
	RowCount    int64    `json:"row_count"`
	Truncated   bool     `json:"truncated"`
	// Warning is set on 200 responses that completed with a caveat,
	// e.g. ERR_RESULT_TRUNCATED when a row cap stopped the stream.
	Warning *QueryWarning `json:"warning,omitempty"`
}

// CatalogList is the body of GET /v1/catalogs.
type CatalogList struct {
	Catalogs []CatalogEntry `json:"catalogs"`
}

// CatalogEntry is one attached data source.
type CatalogEntry struct {
	Name    string `json:"name"`
	Type    string `json:"type,omitempty"`
	Healthy bool   `json:"healthy"`
}

// TableList is the body of GET /v1/catalogs/{catalog}/tables. NextCursor
// is empty on the last page.
type TableList struct {
	Tables     []string `json:"tables"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// TableDescription is the body of GET /v1/tables/{table}.
type TableDescription struct {
	Table   string            `json:"table"`
	Columns []TableColumnInfo `json:"columns"`
}

// TableColumnInfo is one column of a described table. Mask names the mask
// type when a column mask applies to the client.
type TableColumnInfo struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Nullable bool     `json:"nullable"`
	Masked   bool     `json:"masked"`
	Mask     MaskType `json:"mask,omitempty"`
}

// QueryWarning carries a non-fatal error-catalog code alongside a
// successful response body.
type QueryWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HealthStatus is the body of /v1/health.
type HealthStatus struct {
	Status      string            `json:"status"`
	Version     string            `json:"version"`
	Commit      string            `json:"commit"`
	DuckDB      string            `json:"duckdb"`
	DataSources map[string]string `json:"datasources"`
	Uptime      Duration          `json:"uptime"`
}

// ExplainResult is returned by the admin "explain" endpoint and by the CLI
// `policy explain` subcommand. It reports which policies would have
// matched a given (subject, resource) pair.
type ExplainResult struct {
	Subject   string            `json:"subject"`
	Resource  string            `json:"resource"`
	Matched   []AppliedPolicy   `json:"matched"`
	Rejected  []RejectedPolicy  `json:"rejected"`
	Effective EffectiveDecision `json:"effective"`
	// Shadow lists policies that matched but ran in Audit / DryRun mode and
	// therefore did not affect the effective decision.
	Shadow []AppliedPolicy `json:"shadow,omitempty"`
	// ApprovalRequired lists ApprovalPolicies that would gate this request
	// on human approval before it runs.
	ApprovalRequired []AppliedPolicy `json:"approval_required,omitempty"`
}

// AppliedPolicy names a policy whose selector matched.
type AppliedPolicy struct {
	Kind     Kind   `json:"kind"`
	Name     string `json:"name"`
	Priority int32  `json:"priority"`
	// Would is set on a policy in Audit or DryRun mode that would have
	// stopped the query: "deny" or "reject". A policy that would only
	// shape the query (filter, mask, rewrite) leaves it empty.
	Would string `json:"would,omitempty"`
}

// RejectedPolicy names a policy whose selector matched and whose decision
// was to reject the request.
type RejectedPolicy struct {
	Kind   Kind   `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// EffectiveDecision summarizes the resolution of all applied policies.
type EffectiveDecision struct {
	Decision    string          `json:"decision"`
	RowFilters  []string        `json:"row_filters,omitempty"`
	ColumnMasks []ColumnMaskRef `json:"column_masks,omitempty"`
}

// ColumnMaskRef identifies a mask that was or would be applied.
type ColumnMaskRef struct {
	Column   string   `json:"column"`
	MaskType MaskType `json:"mask_type"`
	Policy   string   `json:"policy"`
}
