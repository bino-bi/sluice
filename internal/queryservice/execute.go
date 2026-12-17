// SPDX-License-Identifier: AGPL-3.0-or-later

package queryservice

import (
	"context"
	stderrors "errors"
	"fmt"
	"runtime/debug"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/bino-bi/sluice/internal/audit"
	"github.com/bino-bi/sluice/internal/executor"
	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/parser"
	"github.com/bino-bi/sluice/internal/policy"
	"github.com/bino-bi/sluice/internal/policycache"
	"github.com/bino-bi/sluice/internal/rewriter"
	pkgapi "github.com/bino-bi/sluice/pkg/apitypes"
	pkgerr "github.com/bino-bi/sluice/pkg/errors"
)

// Execute runs the full pipeline. On allow, it returns a QueryResult
// whose Rows iterator emits the success audit record when Close is
// called. On deny / reject / error, it emits the audit record inline
// and returns an APIError.
func (s *Service) Execute(ctx context.Context, req QueryRequest) (*QueryResult, error) {
	return s.execute(ctx, req, false)
}

// execute is the pipeline body. resumed is true on the second pass after
// an approval was granted: it consumes the grant instead of parking again,
// which bounds recursion to one level.
func (s *Service) execute(ctx context.Context, req QueryRequest, resumed bool) (out *QueryResult, outErr error) {
	start := s.opts.Clock()
	qid := pkgerr.NewQueryID()

	// Enclosing pipeline span. Attributes carry identifiers and codes
	// only — never raw SQL, never secret bytes. finalRec is stamped onto
	// the span at End so every exit path reports its decision.
	ctx, span := s.tracer.Start(ctx, "query", trace.WithAttributes(
		attribute.String("sluice.query.id", qid),
		attribute.String("sluice.query.origin", string(req.Origin)),
	))
	var finalRec *audit.Record
	defer func() { endQuerySpan(span, finalRec) }()

	// 0. Admission: concurrency slot and per-subject rate limit.
	releaseSlot, admErr := s.admit(ctx, req.User)
	if admErr != nil {
		rec := s.buildAuditBase(req, qid, nil)
		finalRec = rec
		rec.Decision = audit.DecisionError
		setErrorCode(rec, admErr)
		s.emit(ctx, rec, start)
		return nil, pkgerr.FromError(admErr).WithQueryID(qid)
	}
	defer releaseSlot()
	// openRows is a result not yet handed to the caller, closed on a panic.
	var openRows executor.RowIterator
	// What the panic record knows of the statement.
	var (
		panicTables      []parser.TableRef
		panicFingerprint string
	)
	// A panic in a stage (cgo parser, DuckDB, a mask provider, CEL) must
	// not skip the audit record. The REST and MCP transports then get a
	// normal ERR_INTERNAL.
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		s.opts.Logger.Error("query pipeline panic",
			"query_id", qid,
			"panic", fmt.Sprint(p),
			"stack", string(debug.Stack()),
		)
		if openRows != nil {
			_ = openRows.Close()
		}
		// A fresh record: finalRec can be queued already, and the audit
		// worker owns it then.
		rec := s.buildAuditBase(req, qid, panicTables)
		rec.SQLFingerprint = panicFingerprint
		finalRec = rec
		rec.Decision = audit.DecisionError
		rec.ErrorCode = string(pkgerr.CodeInternal)
		s.emit(ctx, rec, start)
		out, outErr = nil, pkgerr.New(pkgerr.CodeInternal).WithQueryID(qid)
	}()

	// 0c. Per-subject daily budget (pre-admission). A subject over its
	// budget is refused before any work. Every later exit is charged: the
	// wall time with 0 rows here, unless the result iterator took over.
	budgetDone := false
	if s.opts.Budget != nil && req.User != nil {
		if err := s.opts.Budget.Check(ctx, req.User.Subject, req.User.Issuer); err != nil {
			rec := s.buildAuditBase(req, qid, nil)
			finalRec = rec
			rec.Decision = audit.DecisionError
			rec.ErrorCode = string(pkgerr.CodeBudgetExceeded)
			s.emit(ctx, rec, start)
			return nil, pkgerr.FromError(err).WithQueryID(qid)
		}
		subject, issuer := req.User.Subject, req.User.Issuer
		defer func() {
			if !budgetDone {
				s.opts.Budget.Record(subject, issuer, s.opts.Clock().Sub(start), 0)
			}
		}()
	}

	if len(req.SQL) > s.opts.Limits.MaxSQLBytes {
		rec := s.buildAuditBase(req, qid, nil)
		finalRec = rec
		rec.Decision = audit.DecisionError
		rec.ErrorCode = string(pkgerr.CodePayloadTooLarge)
		s.emit(ctx, rec, start)
		return nil, pkgerr.New(pkgerr.CodePayloadTooLarge).WithQueryID(qid)
	}
	if req.Timeout <= 0 {
		req.Timeout = s.opts.Limits.DefaultTimeout
	}
	if req.Timeout > s.opts.Limits.MaxTimeout {
		req.Timeout = s.opts.Limits.MaxTimeout
	}
	if req.MaxRows <= 0 {
		req.MaxRows = s.opts.Limits.DefaultMaxRows
	}
	if req.MaxRows > s.opts.Limits.MaxRowsCeiling {
		req.MaxRows = s.opts.Limits.MaxRowsCeiling
	}

	// 1. Parse. On a parse error the best-effort regex fallback gives policy
	// some table names, so a deny can win over the syntax error.
	parseCtx, parseSpan := s.tracer.Start(ctx, "query.parse")
	ast, parseErr := s.opts.Parser.Parse(parseCtx, req.SQL)
	var shape parser.QueryShape
	var tables []parser.TableRef
	if parseErr == nil {
		shape = ast.Shape()
		tables = ast.Tables()
	} else {
		tables = parser.ExtractTablesRegex(req.SQL)
	}
	parseSpan.End()

	rec := s.buildAuditBase(req, qid, tables)
	finalRec = rec
	if ast != nil {
		rec.SQLFingerprint = ast.Fingerprint()
	}
	panicTables, panicFingerprint = tables, rec.SQLFingerprint

	// 1a. Shape of a sample endpoint statement. Before the approval gate,
	// so a where that changes the statement opens no approval ticket.
	if req.Sample != nil && parseErr == nil {
		if err := checkSampleAST(ast); err != nil {
			apiErr := toAPIError(err, qid)
			setErrorCode(rec, apiErr)
			rec.Decision = audit.DecisionError
			s.emit(ctx, rec, start)
			return nil, apiErr
		}
		sampleRequestsMetric().WithLabelValues(string(req.Sample.Method)).Inc()
	}

	// 1b. Cross-catalog gate. Runs before the rewrite cache and policy so
	// a memoised Allow cannot bypass it. Only three-part
	// (catalog.schema.table) names carry a catalog, matching the policy
	// rule size(query.catalogs) > 1.
	if s.opts.Limits.DisableCrossCatalog {
		if cats := catalogsFromTables(tables); len(cats) > 1 {
			rec.Decision = audit.DecisionReject
			rec.Message = "cross-catalog queries are disabled (limits.disableCrossCatalog)"
			s.emit(ctx, rec, start)
			return nil, pkgerr.New(pkgerr.CodeACLRejected).WithQueryID(qid).
				WithMessage("cross-catalog queries are disabled (limits.disableCrossCatalog)")
		}
	}

	// 1c. Function gate. Runs before the rewrite cache and policy so a
	// memoised Allow cannot bypass it. Policy keys on table references and
	// cannot see what a function reads. shape is empty on a parse error;
	// such a request never executes.
	if reason := parser.CheckFunctions(shape); reason != "" {
		rec.Decision = audit.DecisionReject
		rec.Message = reason
		s.emit(ctx, rec, start)
		return nil, pkgerr.New(pkgerr.CodeACLRejected).WithQueryID(qid).WithMessage(reason)
	}
	// Also before the cache: a $n reads the values the rewriter binds (row
	// filter values, a hash salt). Caller params are never bound.
	if shape.HasParams {
		apiErr := pkgerr.New(pkgerr.CodeUnsupportedSyntax).WithQueryID(qid).WithMessage(parser.ErrParamRef.Error())
		setErrorCode(rec, apiErr)
		rec.Decision = audit.DecisionError
		s.emit(ctx, rec, start)
		return nil, apiErr
	}

	// 1d. Catalog used as schema. DuckDB resolves `shop.customers` as
	// catalog shop with its default schema. The table walker and every
	// policy read the same name as schema.table, so no filter or mask
	// written for shop.main.customers would match it.
	if name := s.catalogAsSchema(tables); name != "" {
		reason := fmt.Sprintf("table name %q is ambiguous, write catalog.schema.table", name)
		rec.Decision = audit.DecisionReject
		rec.Message = reason
		s.emit(ctx, rec, start)
		return nil, pkgerr.New(pkgerr.CodeACLRejected).WithQueryID(qid).WithMessage(reason)
	}

	// 1e. DuckDB system objects. Views such as duckdb_columns list the
	// tables and columns of every catalog, and a policy keyed on table names
	// cannot tell them from user data. The list endpoints serve metadata
	// filtered by policy instead.
	if i := slices.IndexFunc(tables, parser.IsSystemObject); i >= 0 {
		reason := fmt.Sprintf("table %q is a DuckDB system object and cannot be queried", tables[i].Table)
		rec.Decision = audit.DecisionDeny
		rec.Message = reason
		s.emit(ctx, rec, start)
		return nil, pkgerr.New(pkgerr.CodeACLDenied).WithQueryID(qid).WithMessage(reason)
	}

	// 2. Policy evaluation + rewrite, memoised when the cache is enabled.
	// The key binds the raw SQL text and full identity to the active
	// snapshot; a hit skips both Evaluate and Rewrite. Everything else
	// (rate limit, budget, deny/reject short-circuit, clamps, post-masks,
	// audit) still runs per request. Only a clean parse is cacheable.
	cacheKey, cacheable := s.cacheKey(req, parseErr)
	var (
		dec         *policy.Decision
		rewriteResp *rewriter.RewriteResult
		fromCache   bool
	)
	if cacheable {
		if entry, ok := s.opts.Cache.Get(cacheKey); ok {
			dec = entry.Decision
			rewriteResp = entry.Rewrite
			fromCache = true
		}
	}
	if dec == nil {
		polCtx, polSpan := s.tracer.Start(ctx, "query.policy")
		var polErr error
		dec, polErr = s.opts.Policy.Evaluate(polCtx, policy.Input{
			User: req.User, AST: ast, Shape: shape, Tables: tables,
			Request: req.Facts, Now: start,
		})
		polSpan.End()
		if polErr != nil {
			// Map first so the audit record carries the client code.
			apiErr := s.policyErrToAPI(polErr, qid)
			setErrorCode(rec, apiErr)
			rec.Decision = audit.DecisionError
			s.emit(ctx, rec, start)
			return nil, apiErr
		}
	}
	applyDecisionToAudit(rec, dec)

	// 3. Surface a parse error only when policy didn't already veto the
	// request. If policy denies or rejects, the deny/reject takes
	// precedence.
	if dec.Outcome == policy.OutcomeDeny {
		if cacheable && !fromCache {
			s.opts.Cache.Put(cacheKey, &policycache.Entry{Decision: dec})
		}
		s.emit(ctx, rec, start)
		return nil, denyToAPIError(dec, qid)
	}
	if dec.Outcome == policy.OutcomeReject {
		if cacheable && !fromCache {
			s.opts.Cache.Put(cacheKey, &policycache.Entry{Decision: dec})
		}
		s.emit(ctx, rec, start)
		return nil, rejectToAPIError(dec, qid)
	}

	// Parse errors after the policy decision — a successful Allow still
	// requires a parseable query to proceed. (Unreachable on a cache hit:
	// caching requires a clean parse.)
	if parseErr != nil {
		// Audit the same code the client receives; the raw sentinel maps to
		// ERR_INTERNAL otherwise.
		apiErr := parseErrToAPI(parseErr, qid)
		setErrorCode(rec, apiErr)
		rec.Decision = audit.DecisionError
		s.emit(ctx, rec, start)
		return nil, apiErr
	}

	// 3a. A data source that is not attached. DuckDB would only say that
	// the catalog does not exist, so name the source and run nothing.
	if name := s.detachedCatalog(rec.Catalogs); name != "" {
		apiErr := pkgerr.New(pkgerr.CodeDataSourceUnavailable).WithQueryID(qid).
			WithMessage(fmt.Sprintf("data source %q is not attached", name))
		setErrorCode(rec, apiErr)
		rec.Decision = audit.DecisionError
		s.emit(ctx, rec, start)
		return nil, apiErr
	}

	// 3b. Approval gate. A decision carrying an approval requirement holds
	// the query until a human decides. With a grant we proceed and consume
	// it right before execution; otherwise we park (releasing the admission
	// slot first) and either resolve inline or return ERR_APPROVAL_PENDING.
	var sqlHash, subjectKey string
	if dec.Approval != nil {
		if s.opts.Approvals == nil {
			// Policy requires approval but no broker is wired — fail closed.
			rec.Decision = audit.DecisionError
			rec.ErrorCode = string(pkgerr.CodeInternal)
			s.emit(ctx, rec, start)
			return nil, pkgerr.New(pkgerr.CodeInternal).WithQueryID(qid).
				WithMessage("approval required but no approval broker configured")
		}
		sqlHash = approvalHash(req)
		subjectKey = subjectKeyOf(req.User)
		// With a grant, fall through to rewrite. A rewrite error must not
		// use up the approval, so the grant is consumed before step 5.
		if !s.opts.Approvals.HasGrant(subjectKey, sqlHash) {
			if resumed {
				// Resumed pass but the grant vanished (expired/raced). Do
				// not re-park — that would recurse. Surface pending.
				s.emit(ctx, rec, start)
				return nil, pkgerr.New(pkgerr.CodeApprovalPending).WithQueryID(qid)
			}
			releaseSlot() // never hold the admission slot while parked
			// The wait is no usage. The resumed pass charges its own run.
			budgetDone = true
			return s.awaitApproval(ctx, req, dec, rec, qid, start, sqlHash, subjectKey)
		}
	}

	// 4. Rewrite (skipped on a cache hit, which already carries the result).
	if rewriteResp == nil {
		rwCtx, rwSpan := s.tracer.Start(ctx, "query.rewrite")
		var reErr error
		rewriteResp, reErr = s.opts.Rewriter.Rewrite(rwCtx, rewriter.RewriteRequest{
			AST: ast, Decision: dec, User: req.User, Facts: req.Facts, Raw: req.SQL,
			Sample: req.Sample,
			// One row over the limit shows the result was cut.
			RowCap: req.MaxRows + 1,
		})
		rwSpan.End()
		if reErr != nil {
			// Never cache error paths. Map first so the audit record
			// carries the client code.
			apiErr := toAPIError(reErr, qid)
			if stderrors.Is(reErr, policy.ErrTemplateVarMissing) {
				// A row filter value the subject lacks is a deny, not a
				// fault. Like a policy deny, the record has no error code.
				// The reason goes to the record, not to the client.
				rec.Decision = audit.DecisionDeny
				rec.Message = reErr.Error()
			} else {
				setErrorCode(rec, apiErr)
				rec.Decision = audit.DecisionError
			}
			s.emit(ctx, rec, start)
			return nil, apiErr
		}
		if cacheable {
			s.opts.Cache.Put(cacheKey, &policycache.Entry{Decision: dec, Rewrite: rewriteResp})
		}
	}
	rec.RewrittenFingerprint = rewriteResp.Fingerprint

	// 4b. QueryRewritePolicy effects that live outside the SQL: the
	// timeout override and the belt-and-braces row cap. Both only ever
	// tighten — the ceilings clamped in step 0 still hold.
	if eff := dec.Rewrite; eff != nil {
		if eff.Timeout > 0 && eff.Timeout < req.Timeout {
			req.Timeout = eff.Timeout
		}
		if eff.LimitMax > 0 && eff.LimitMax < req.MaxRows {
			req.MaxRows = eff.LimitMax
		}
		if rec.Extras == nil {
			rec.Extras = map[string]any{}
		}
		rec.Extras["rewrite"] = map[string]any{
			"limit":      eff.LimitMax,
			"timeout_ms": eff.Timeout.Milliseconds(),
			"sample":     eff.Sample != nil,
			"policies":   eff.Policies,
		}
	}

	// 5a. Consume the grant. It can be gone since the check: expired, or
	// used by a parallel request.
	if dec.Approval != nil {
		apprID, ok := s.opts.Approvals.ConsumeGrant(subjectKey, sqlHash)
		if !ok {
			rec.Decision = audit.DecisionError
			rec.ErrorCode = string(pkgerr.CodeApprovalPending)
			s.emit(ctx, rec, start)
			return nil, pkgerr.New(pkgerr.CodeApprovalPending).WithQueryID(qid)
		}
		if rec.Extras == nil {
			rec.Extras = map[string]any{}
		}
		rec.Extras["approval_id"] = apprID
	}

	// 5. Execute.
	execReq := executor.Request{
		QueryID:  qid,
		SQL:      rewriteResp.SQL,
		Params:   rewriteResp.Params,
		MaxRows:  req.MaxRows,
		MaxBytes: s.opts.Limits.MaxResultBytes,
		Timeout:  req.Timeout,
		Format:   req.Format,
	}
	execCtx, execSpan := s.tracer.Start(ctx, "query.execute")
	resp, execErr := s.opts.Executor.Execute(execCtx, execReq)
	execSpan.End()
	if execErr != nil {
		// Map first so the audit record carries the client code.
		apiErr := execErrToAPI(execErr, qid)
		if !rewriteResp.Changed && stderrors.Is(execErr, executor.ErrSyntax) {
			// The statement ran as the client wrote it: pg_query read it,
			// DuckDB does not.
			apiErr = pkgerr.Wrap(pkgerr.CodeSyntax, execErr).WithQueryID(qid).
				WithMessage("DuckDB cannot parse the statement")
		}
		if name := s.sourceDown(rec.Catalogs); name != "" && pkgerr.FromError(apiErr).Code == pkgerr.CodeInternal {
			apiErr = pkgerr.Wrap(pkgerr.CodeDataSourceUnavailable, execErr).WithQueryID(qid).
				WithMessage(fmt.Sprintf("data source %q is unavailable", name))
		}
		setErrorCode(rec, apiErr)
		rec.Decision = audit.DecisionError
		s.emit(ctx, rec, start)
		if stderrors.Is(execErr, executor.ErrRejected) {
			// The client only gets the code. The fault can also be in the
			// SQL sluice wrote, so the cause must be in the log.
			s.opts.Logger.Warn("query rejected by duckdb",
				"query_id", qid,
				"error", execErr.Error(),
			)
		}
		return nil, apiErr
	}
	openRows = resp.Rows

	// 5b. Post-query mask decorators (FPE, fake, jitter, hmac). Build them
	// before the audit gate so a construction failure refuses the query
	// with nothing served and nothing falsely audited as allowed.
	if len(rewriteResp.PostMasks) > 0 {
		maskCtx, maskSpan := s.tracer.Start(ctx, "query.mask")
		var masked executor.RowIterator
		mErr := checkResultShape(resp.Columns, rewriteResp)
		if mErr == nil {
			masked, mErr = s.buildMaskedRows(maskCtx, resp.Rows, identityView{req.User}, rewriteResp.PostMasks)
		}
		maskSpan.End()
		if mErr != nil {
			_ = resp.Rows.Close()
			setErrorCode(rec, mErr)
			rec.Decision = audit.DecisionError
			s.emit(ctx, rec, start)
			return nil, toAPIError(mErr, qid)
		}
		resp.Rows = masked
		if rec.Extras == nil {
			rec.Extras = map[string]any{}
		}
		labels := make([]string, 0, len(rewriteResp.PostMasks))
		for _, pm := range rewriteResp.PostMasks {
			labels = append(labels, pm.TableKey+"."+pm.Column+"="+string(pm.Type))
		}
		rec.Extras["post_masks"] = labels
	}

	// 6. Fail-closed audit gate. Durably record the access decision BEFORE
	// any row reaches the caller. When fail-closed (the default) an enqueue
	// failure refuses the query so no data is served unaudited. A completion
	// record carrying the final RowCount is emitted best-effort at Close.
	rec.Decision = audit.DecisionAllow
	if err := s.emitAccess(ctx, rec, start); err != nil {
		_ = resp.Rows.Close()
		return nil, err
	}

	qr := &QueryResult{
		QueryID:    qid,
		Columns:    resp.Columns,
		RowCount:   resp.RowCount,
		Truncated:  resp.Truncated,
		Rewrites:   rewriteResp.Rewrites,
		Applied:    dec.Applied,
		Decision:   audit.DecisionAllow,
		DurationMs: 0,
	}
	if len(rewriteResp.PostMasks) > 0 {
		qr.PostMasked = make(map[int]pkgapi.MaskType, len(rewriteResp.PostMasks))
		for _, pm := range rewriteResp.PostMasks {
			qr.PostMasked[pm.ColumnIndex] = pm.Type
		}
	}
	ar := &auditedRows{
		inner:    resp.Rows,
		svc:      s,
		qid:      qid,
		start:    start,
		parent:   qr,
		truncSrc: &resp.Truncated,
		subject:  rec.Subject,
		origin:   rec.Origin,
		remoteIP: rec.RemoteIP,
	}
	// Budget usage: the executor's run time, without the wait for a pool
	// connection and without client streaming. Rows are known at Close,
	// which records once.
	if s.opts.Budget != nil && req.User != nil {
		ar.budgetSubject = req.User.Subject
		ar.budgetIssuer = req.User.Issuer
		ar.execDur = resp.ExecTime
		ar.recordBudget = true
		budgetDone = true
	}
	qr.Rows = ar
	openRows = nil
	// The deferred release frees the slot now, not at Close: the slot gates
	// request throughput, and the DuckDB pool bounds the connections.
	return qr, nil
}

// admit is the admission step of a query and of the metadata calls: a
// concurrency slot, then a token of the subject's rate limit. The caller
// must call release; it is idempotent. A nil user skips the rate limit.
func (s *Service) admit(ctx context.Context, user *identity.UserCtx) (release func(), err error) {
	if !s.acquireSlot(ctx) {
		return nil, pkgerr.New(pkgerr.CodeRateLimited).WithMessage("service saturated")
	}
	release = s.releaseFn()
	if s.opts.RateLimiter != nil && user != nil && !s.opts.RateLimiter.Allow(user.Subject, user.Issuer) {
		release()
		return nil, pkgerr.New(pkgerr.CodeRateLimited).WithMessage("per-subject rate limit exceeded")
	}
	return release, nil
}

// acquireSlot grabs a semaphore token when MaxConcurrent is set. Returns
// ERR_RATE_LIMITED when the limit is reached and the context's deadline
// fires (or immediately when no deadline is set).
func (s *Service) acquireSlot(ctx context.Context) bool {
	if s.sem == nil {
		return true
	}
	select {
	case s.sem <- struct{}{}:
		return true
	default:
	}
	// Wait up to ctx or a short grace period.
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case s.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (s *Service) releaseFn() func() {
	if s.sem == nil {
		return func() {}
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		<-s.sem
	}
}

// denyToAPIError maps a policy deny decision to an APIError.
func denyToAPIError(dec *policy.Decision, qid string) error {
	e := pkgerr.New(pkgerr.CodeACLDenied).WithQueryID(qid)
	if dec.DenyReason != nil {
		if dec.DenyReason.Message != "" {
			e = e.WithMessage(dec.DenyReason.Message)
		}
		if dec.DenyReason.PolicyName != "" {
			e = e.WithPolicy(dec.DenyReason.PolicyName)
		}
		if dec.DenyReason.Code != "" {
			// DenyReason.Code uses pkg/errors string codes.
			e.Code = pkgerr.Code(dec.DenyReason.Code)
		}
	}
	return e
}

func rejectToAPIError(dec *policy.Decision, qid string) error {
	e := pkgerr.New(pkgerr.CodeACLRejected).WithQueryID(qid)
	if len(dec.Rejections) > 0 {
		top := dec.Rejections[0]
		if top.Message != "" {
			e = e.WithMessage(top.Message)
		}
		if top.PolicyName != "" {
			e = e.WithPolicy(top.PolicyName)
		}
		if top.Code != "" {
			e.Code = pkgerr.Code(top.Code)
		}
	}
	return e
}

// toAPIError is the fallback used for rewriter / policy / unexpected
// errors. It preserves an existing APIError, otherwise maps sentinels to
// canonical codes.
func toAPIError(err error, qid string) error {
	if err == nil {
		return nil
	}
	if ae := pkgerr.FromError(err); ae != nil && ae.Code != pkgerr.CodeInternal {
		return ae.WithQueryID(qid)
	}
	switch {
	case stderrors.Is(err, policy.ErrDeny):
		return pkgerr.New(pkgerr.CodeACLDenied).WithQueryID(qid)
	case stderrors.Is(err, policy.ErrReject):
		return pkgerr.New(pkgerr.CodeACLRejected).WithQueryID(qid)
	}
	// Rewriter sentinels, context and schema cache errors.
	return pkgerr.Wrap(rewriter.ErrorCode(err), err).WithQueryID(qid)
}

func parseErrToAPI(err error, qid string) error {
	if err == nil {
		return nil
	}
	switch {
	case stderrors.Is(err, parser.ErrMultipleStatements):
		return pkgerr.Wrap(pkgerr.CodeMultipleStatements, err).WithQueryID(qid)
	case stderrors.Is(err, parser.ErrInputTooLarge):
		return pkgerr.Wrap(pkgerr.CodePayloadTooLarge, err).WithQueryID(qid)
	case stderrors.Is(err, parser.ErrUnsupported):
		return pkgerr.Wrap(pkgerr.CodeUnsupportedSyntax, err).WithQueryID(qid)
	case stderrors.Is(err, parser.ErrTooDeep):
		return pkgerr.Wrap(pkgerr.CodeUnsupportedSyntax, err).WithQueryID(qid).WithMessage(parser.ErrTooDeep.Error())
	case stderrors.Is(err, parser.ErrIdentifierTooLong):
		return pkgerr.Wrap(pkgerr.CodeUnsupportedSyntax, err).WithQueryID(qid).WithMessage(parser.ErrIdentifierTooLong.Error())
	case stderrors.Is(err, parser.ErrIdentifierChars):
		return pkgerr.Wrap(pkgerr.CodeSyntax, err).WithQueryID(qid).WithMessage(parser.ErrIdentifierChars.Error())
	case stderrors.Is(err, parser.ErrAliasKeyword):
		return pkgerr.Wrap(pkgerr.CodeSyntax, err).WithQueryID(qid).WithMessage(parser.ErrAliasKeyword.Error())
	case stderrors.Is(err, parser.ErrSyntax):
		return pkgerr.Wrap(pkgerr.CodeSyntax, err).WithQueryID(qid)
	}
	return pkgerr.Wrap(pkgerr.CodeSyntax, err).WithQueryID(qid)
}

// endQuerySpan stamps the finished pipeline's outcome onto the span and
// ends it. Only identifiers, fingerprints, and error codes — never raw
// SQL or secret bytes.
func endQuerySpan(span trace.Span, rec *audit.Record) {
	if rec != nil {
		if rec.Decision != "" {
			span.SetAttributes(attribute.String("sluice.query.decision", rec.Decision))
		}
		if rec.SQLFingerprint != "" {
			span.SetAttributes(attribute.String("sluice.sql.fingerprint", rec.SQLFingerprint))
		}
		if len(rec.Catalogs) > 0 {
			span.SetAttributes(attribute.StringSlice("sluice.query.catalogs", rec.Catalogs))
		}
		if rec.ErrorCode != "" {
			span.SetAttributes(attribute.String("sluice.query.error_code", rec.ErrorCode))
			span.SetStatus(codes.Error, rec.ErrorCode)
		}
	}
	span.End()
}

// policyErrToAPI maps an error of the policy engine. An engine that cannot
// decide, such as a ReBAC or OPA backend that is down, is an outage: no
// deny, and no ERR_INTERNAL. The client gets no cause, so it is logged.
func (s *Service) policyErrToAPI(err error, qid string) error {
	apiErr := toAPIError(err, qid)
	if pkgerr.FromError(apiErr).Code != pkgerr.CodeInternal {
		return apiErr
	}
	s.opts.Logger.Error("policy engine failed",
		"query_id", qid,
		"error", err.Error(),
	)
	return pkgerr.Wrap(pkgerr.CodePolicyUnavailable, err).WithQueryID(qid)
}

// sourceDown returns a data source of a failed query that is known to be
// down, or "". DuckDB reports a source that went away with an error type that
// says nothing: a removed SQLite file gives "Invalid Error". So the result
// of the periodic health test decides whether the failure is an outage.
func (s *Service) sourceDown(catalogs []string) string {
	return firstMatch(catalogs, s.opts.SourceDown)
}

// detachedCatalog returns the first of catalogs that is not attached.
func (s *Service) detachedCatalog(catalogs []string) string {
	return firstMatch(catalogs, s.opts.SourceDetached)
}

func firstMatch(catalogs []string, pred func(string) bool) string {
	if pred == nil {
		return ""
	}
	if i := slices.IndexFunc(catalogs, pred); i >= 0 {
		return catalogs[i]
	}
	return ""
}

func execErrToAPI(err error, qid string) error {
	if err == nil {
		return nil
	}
	switch {
	case stderrors.Is(err, context.Canceled), stderrors.Is(err, executor.ErrCanceled):
		return pkgerr.Wrap(pkgerr.CodeCanceled, err).WithQueryID(qid)
	case stderrors.Is(err, context.DeadlineExceeded):
		return pkgerr.Wrap(pkgerr.CodeTimeout, err).WithQueryID(qid)
	case stderrors.Is(err, executor.ErrAttach), stderrors.Is(err, executor.ErrConnUnavailable):
		return pkgerr.Wrap(pkgerr.CodeDataSourceUnavailable, err).WithQueryID(qid)
	case stderrors.Is(err, executor.ErrRejected):
		return pkgerr.Wrap(pkgerr.CodeQueryFailed, err).WithQueryID(qid)
	}
	return pkgerr.Wrap(pkgerr.CodeInternal, err).WithQueryID(qid)
}

// catalogAsSchema returns the first two-part table name whose schema part
// is the name of an attached catalog, or "".
func (s *Service) catalogAsSchema(tables []parser.TableRef) string {
	if s.opts.Catalogs == nil {
		return ""
	}
	var catalogs []string
	for _, t := range tables {
		if t.Catalog != "" || t.Schema == "" {
			continue
		}
		if catalogs == nil {
			catalogs = s.opts.Catalogs()
		}
		for _, c := range catalogs {
			if parser.FoldASCII(c) == parser.FoldASCII(t.Schema) {
				return t.Schema + "." + t.Table
			}
		}
	}
	return ""
}
