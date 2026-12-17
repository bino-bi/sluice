// SPDX-License-Identifier: AGPL-3.0-or-later

package datasource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bino-bi/sluice/pkg/apitypes"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// Status reports the current state of a single attached catalog. It is
// updated by the health-check loop and read by the admin API + readiness
// probe.
type Status struct {
	Name        string
	Type        string
	Healthy     bool
	LastCheck   time.Time
	LastError   string
	LastLatency time.Duration
	// SchemaPulledAt is the most-recent time the schema cache finished
	// loading this catalog. Zero until the first successful Refresh.
	SchemaPulledAt time.Time
	// State is the build state of drivers that implement
	// pkgds.StateReporter, empty for the others.
	State string
}

// AttachHook is the callback the executor installs on every new DuckDB
// connection. It iterates every healthy data source in the Registry and
// runs DataSource.Attach against conn.
type AttachHook func(ctx context.Context, conn *sql.Conn) error

// Options configures a Registry.
type Options struct {
	// Snapshot is the current policy/config snapshot. Required at
	// construction; the Registry does not subscribe to updates itself —
	// the composition root wires that when hot-reload lands.
	Snapshot *Snapshot

	// Secrets resolves secret:// URIs referenced by data-source specs.
	// Required when any data source references a secret.
	Secrets pkgds.SecretResolver

	// Logger receives slog output. Nil uses slog.Default.
	Logger *slog.Logger

	// HealthInterval is the tick period for the health-check loop.
	// Zero means DefaultHealthInterval. Set to -1 to disable the loop
	// entirely (tests rely on this).
	HealthInterval time.Duration

	// HealthTimeout caps each individual HealthCheck call. Zero means
	// DefaultHealthTimeout.
	HealthTimeout time.Duration

	// FailFast rejects New with an error if any data source fails to
	// construct, and makes AttachHook fail on the first attach error.
	// Otherwise failing data sources are skipped and the Registry starts
	// in "degraded" mode: a source that cannot be attached stays
	// unhealthy and is attached again later (see SetRecovery).
	FailFast bool

	// AttachTimeout caps each Attach call in degraded mode. Zero means
	// DefaultAttachTimeout.
	AttachTimeout time.Duration

	// AttachRetryStart and AttachRetryMax bound the pause between two
	// attempts to attach a source again. The pause starts at the start value
	// and doubles after each failed attempt up to the maximum. Zero means
	// DefaultAttachRetryStart and DefaultAttachRetryMax.
	AttachRetryStart time.Duration
	AttachRetryMax   time.Duration

	// Clock returns "now". Nil uses time.Now.
	Clock func() time.Time

	// SyntheticDir is synthetic.dir, the folder of the synthetic
	// snapshots. Only synthetic sources receive it.
	SyntheticDir string
}

// Snapshot is the subset of the config snapshot this package reads.
// Declared locally to avoid importing internal/config (which would
// create a layering inversion — config is infrastructure, datasource is
// a core service).
type Snapshot struct {
	DataSources []*apitypes.DataSource
}

// Defaults — tuned for the MVP workload.
const (
	DefaultHealthInterval   = 30 * time.Second
	DefaultHealthTimeout    = 5 * time.Second
	DefaultAttachTimeout    = 30 * time.Second
	DefaultAttachRetryStart = 2 * time.Second
	DefaultAttachRetryMax   = time.Minute
)

// ErrUnknownCatalog is returned by Lookup when no DataSource with the
// requested name is registered.
var ErrUnknownCatalog = errors.New("datasource: unknown catalog")

// Registry owns every instantiated DataSource.
type Registry struct {
	opts Options
	log  *slog.Logger

	mu       sync.RWMutex
	sources  map[string]pkgds.DataSource
	statuses map[string]*Status
	order    []string // insertion order for deterministic iteration
	// pool hands out probe connections for the health sweep; nil until
	// the composition root calls SetPool (the executor is built after
	// the Registry because it needs the AttachHook).
	pool ConnProvider

	// detached holds the sources whose last attach failed. They are
	// not in DuckDB, so queries on them are refused and the health
	// sweep skips them.
	detached map[string]bool
	// recovery attaches detached sources again; nil until SetRecovery.
	recovery *Recovery
	// rebuild is set while the executor builds a new instance. AttachHook
	// then records its results there instead of in detached: they only
	// hold once the new instance is in use.
	rebuild *rebuildState
	// kick wakes the attach loop when a source becomes detached.
	kick     chan struct{}
	attachWG sync.WaitGroup

	// healthTicker can be nil when HealthInterval <= 0.
	healthTicker *time.Ticker
	stop         chan struct{}
	stopped      chan struct{}
}

// New builds a Registry from the supplied Options. Every data source
// declared in opts.Snapshot is resolved to a Factory via pkg/datasource
// and instantiated. Instantiation errors are aggregated; when
// opts.FailFast is true the first error is returned.
func New(ctx context.Context, opts Options) (*Registry, error) {
	if opts.Snapshot == nil {
		return nil, errors.New("datasource: Options.Snapshot is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.HealthInterval == 0 {
		opts.HealthInterval = DefaultHealthInterval
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = DefaultHealthTimeout
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.AttachTimeout <= 0 {
		opts.AttachTimeout = DefaultAttachTimeout
	}
	if opts.AttachRetryStart <= 0 {
		opts.AttachRetryStart = DefaultAttachRetryStart
	}
	if opts.AttachRetryMax < opts.AttachRetryStart {
		opts.AttachRetryMax = max(DefaultAttachRetryMax, opts.AttachRetryStart)
	}

	r := &Registry{
		opts:     opts,
		log:      opts.Logger,
		sources:  make(map[string]pkgds.DataSource),
		statuses: make(map[string]*Status),
		detached: make(map[string]bool),
		kick:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}

	var firstErr error
	for _, spec := range opts.Snapshot.DataSources {
		if err := r.addDataSource(ctx, spec); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if opts.FailFast {
				_ = r.Close()
				return nil, err
			}
			r.log.WarnContext(ctx, "datasource: skipped (degraded mode)",
				slog.String("name", spec.Metadata.Name),
				slog.String("type", string(spec.Spec.Type)),
				slog.String("error", err.Error()),
			)
			continue
		}
	}

	if opts.HealthInterval > 0 {
		r.healthTicker = time.NewTicker(opts.HealthInterval)
		go r.healthLoop(context.Background())
	} else {
		close(r.stopped)
	}

	// Non-fatal bootstrap errors propagate as a nil Registry value when
	// FailFast was set; otherwise they've been logged and the Registry
	// is returned in degraded mode.
	_ = firstErr
	return r, nil
}

// addDataSource instantiates and records a single data source. Caller
// holds no lock; this function takes the write lock internally.
func (r *Registry) addDataSource(ctx context.Context, spec *apitypes.DataSource) error {
	if spec == nil || spec.Metadata.Name == "" {
		return errors.New("datasource: spec missing metadata.name")
	}
	typ := string(spec.Spec.Type)
	factory, ok := pkgds.Lookup(typ)
	if !ok {
		return fmt.Errorf("datasource %q: unknown type %q (registered: %v)", spec.Metadata.Name, typ, pkgds.Types())
	}
	driverSpec := pkgds.Spec{
		Name:    spec.Metadata.Name,
		Type:    typ,
		Raw:     marshalSpec(spec.Spec, r.opts.SyntheticDir),
		Secrets: r.opts.Secrets,
	}

	ds, err := factory(ctx, driverSpec)
	if err != nil {
		return fmt.Errorf("datasource %q: factory: %w", spec.Metadata.Name, err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.sources[spec.Metadata.Name]; dup {
		_ = ds.Close()
		return fmt.Errorf("datasource %q: duplicate name", spec.Metadata.Name)
	}
	r.sources[spec.Metadata.Name] = ds
	r.statuses[spec.Metadata.Name] = &Status{
		Name:    spec.Metadata.Name,
		Type:    typ,
		Healthy: false, // first health check populates this.
	}
	r.order = append(r.order, spec.Metadata.Name)
	return nil
}

// marshalSpec flattens apitypes.DataSourceSpec into the free-form Raw
// map drivers consume. We deliberately avoid round-tripping through JSON
// so this stays allocation-light on the composition hot path.
func marshalSpec(s apitypes.DataSourceSpec, syntheticDir string) map[string]any {
	raw := map[string]any{
		"type": string(s.Type),
	}
	if s.Connection != "" {
		raw["connection"] = s.Connection
	}
	if s.CredentialsRef != "" {
		raw["credentialsRef"] = s.CredentialsRef
	}
	if s.Path != "" {
		raw["path"] = s.Path
	}
	if s.Bucket != "" {
		raw["bucket"] = s.Bucket
	}
	if s.Region != "" {
		raw["region"] = s.Region
	}
	if len(s.AllowedPaths) > 0 {
		raw["allowedPaths"] = append([]string(nil), s.AllowedPaths...)
	}
	if s.Endpoint != "" {
		raw["endpoint"] = s.Endpoint
	}
	if len(s.URLs) > 0 {
		raw["urls"] = append([]string(nil), s.URLs...)
	}
	if s.HeadersRef != "" {
		raw["headersRef"] = s.HeadersRef
	}
	if s.Format != "" {
		raw["format"] = string(s.Format)
	}
	if s.Database != "" {
		raw["database"] = s.Database
	}
	if s.TokenRef != "" {
		raw["tokenRef"] = s.TokenRef
	}
	if s.Synthetic != nil {
		raw["synthetic"] = s.Synthetic
	}
	if s.Type == apitypes.DSSynthetic {
		raw["syntheticDir"] = syntheticDir
	}
	return raw
}

// Lookup returns the DataSource for the given catalog name, or
// ErrUnknownCatalog when unregistered. The schema cache's
// DataSourceResolver interface is satisfied by this method.
func (r *Registry) Lookup(name string) (pkgds.DataSource, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ds, ok := r.sources[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownCatalog, name)
	}
	return ds, nil
}

// Catalogs returns the sorted list of registered catalog names.
func (r *Registry) Catalogs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.sources))
	for name := range r.sources {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Statuses returns a snapshot of every catalog's current status in
// insertion order (so admin UIs stay stable between reloads).
func (r *Registry) Statuses() []Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Status, 0, len(r.order))
	for _, name := range r.order {
		if s, ok := r.statuses[name]; ok {
			st := *s
			if sr, ok := r.sources[name].(pkgds.StateReporter); ok {
				st.State = sr.State()
			}
			out = append(out, st)
		}
	}
	return out
}

// ExternalPaths returns the union of remote URI prefixes reported by
// sources implementing pkgds.ExternalPather, in registration order. The
// composition root feeds this into the executor's hardening config so
// query-time reads through httpfs-backed views stay possible under
// enable_external_access=false.
func (r *Registry) ExternalPaths() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for _, name := range r.order {
		if ep, ok := r.sources[name].(pkgds.ExternalPather); ok {
			out = append(out, ep.ExternalPaths()...)
		}
	}
	return out
}

// AttachHook returns a hook suitable for installing on every fresh
// DuckDB connection. It iterates every catalog and calls Attach. With
// FailFast the first failure aborts subsequent attachments: the executor
// treats any error from AttachHook as a fatal connection error. Without
// it a source that fails is marked detached and unhealthy, and the
// others are attached.
func (r *Registry) AttachHook() AttachHook {
	return func(ctx context.Context, conn *sql.Conn) error {
		r.mu.RLock()
		order := append([]string(nil), r.order...)
		sources := make(map[string]pkgds.DataSource, len(r.sources))
		for k, v := range r.sources {
			sources[k] = v
		}
		rb := r.rebuild
		r.mu.RUnlock()

		for _, name := range order {
			ds := sources[name]
			if ds == nil {
				continue
			}
			if r.opts.FailFast {
				if err := r.attach(ctx, conn, ds); err != nil {
					return fmt.Errorf("datasource %q: attach: %w", name, err)
				}
				continue
			}
			attachCtx, cancel := context.WithTimeout(ctx, r.opts.AttachTimeout)
			err := r.attach(attachCtx, conn, ds)
			cancel()
			if rb == nil {
				r.setDetached(ctx, name, err)
				continue
			}
			// A source the old instance has must not get lost: the
			// rebuild fails and the old instance stays.
			if err != nil && rb.must[name] {
				return fmt.Errorf("datasource %q: attach: %w", name, err)
			}
			r.mu.Lock()
			rb.results[name] = err
			r.mu.Unlock()
		}
		return nil
	}
}

func (r *Registry) attach(ctx context.Context, conn *sql.Conn, ds pkgds.DataSource) error {
	return ds.Attach(ctx, conn, pkgds.AttachOptions{
		CatalogName:    ds.Name(),
		SecretResolver: r.opts.Secrets,
	})
}

// setDetached records the result of an attach of name. An error marks
// the source detached and unhealthy and wakes the attach loop.
func (r *Registry) setDetached(ctx context.Context, name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.detached, name)
		return
	}
	r.detached[name] = true
	if s := r.statuses[name]; s != nil {
		s.Healthy = false
		s.LastCheck = r.opts.Clock()
		s.LastError = "attach: " + err.Error()
	}
	r.log.WarnContext(ctx, "datasource: not attached (degraded mode)",
		slog.String("name", name),
		slog.String("error", err.Error()),
	)
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Detached reports whether the last attach of catalog failed. Catalog
// names compare without case, like DuckDB does.
func (r *Registry) Detached(catalog string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name := range r.detached {
		if strings.EqualFold(name, catalog) {
			return true
		}
	}
	return false
}

// Healthy reports whether catalog is attached and passed its last health
// test. Catalog names compare without case, like DuckDB does.
func (r *Registry) Healthy(catalog string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name, s := range r.statuses {
		if strings.EqualFold(name, catalog) {
			return s.Healthy && !r.detached[name]
		}
	}
	return false
}

func (r *Registry) detachedNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for _, name := range r.order {
		if r.detached[name] {
			out = append(out, name)
		}
	}
	return out
}

// Close stops the health loop and closes every data source. Safe to call
// multiple times; subsequent calls are no-ops.
func (r *Registry) Close() error {
	r.mu.Lock()
	select {
	case <-r.stop:
		// already stopped
		r.mu.Unlock()
		return nil
	default:
		close(r.stop)
	}
	sources := r.sources
	r.sources = nil
	r.mu.Unlock()

	r.attachWG.Wait()
	if r.healthTicker != nil {
		r.healthTicker.Stop()
		<-r.stopped
	}
	var firstErr error
	for _, ds := range sources {
		if err := ds.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// MarkSchemaPulled records that the schema cache finished an
// introspection for a catalog. Consumed by the admin status view.
func (r *Registry) MarkSchemaPulled(catalog string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.statuses[catalog]; ok {
		s.SchemaPulledAt = at
	}
}
