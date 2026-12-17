// SPDX-License-Identifier: AGPL-3.0-or-later

package datasource

import (
	"context"
	"database/sql"
	"log/slog"
	"time"
)

// Recovery is what the attach loop needs from the executor to attach a
// detached source again. A hardened DuckDB instance refuses an ATTACH of
// postgres and mysql, so a source cannot be added to the running
// instance: the executor builds a new one with every source.
type Recovery struct {
	// Scratch runs fn on a connection of a throwaway DuckDB instance.
	// The loop tests there whether a detached source can be attached.
	Scratch func(ctx context.Context, fn func(ctx context.Context, conn *sql.Conn) error) error

	// Rebuild replaces the query instance with a new one. It runs
	// AttachHook, which records which sources are attached.
	Rebuild func(ctx context.Context) error

	// Attached is called for each source that is attached again, after
	// Rebuild. Nil skips it.
	Attached func(catalog string)
}

// SetRecovery starts the loop that attaches detached sources again. The
// pause between attempts starts at AttachRetryStart and doubles after each
// attempt that attaches nothing, up to AttachRetryMax. The loop ends with
// Close. With FailFast no source is ever detached, so it does nothing.
func (r *Registry) SetRecovery(rec Recovery) {
	if r.opts.FailFast || rec.Scratch == nil || rec.Rebuild == nil {
		return
	}
	r.mu.Lock()
	select {
	case <-r.stop:
		r.mu.Unlock()
		return
	default:
	}
	if r.recovery != nil {
		r.mu.Unlock()
		return
	}
	r.recovery = &rec
	r.attachWG.Add(1)
	r.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-r.stop
		cancel()
	}()
	go r.attachLoop(ctx)
}

// rebuildState collects what AttachHook sees on the new instance.
type rebuildState struct {
	must    map[string]bool  // attached on the old instance
	results map[string]error // attach result per source
}

func (r *Registry) attachLoop(ctx context.Context) {
	defer r.attachWG.Done()
	wait := r.opts.AttachRetryStart
	for {
		if len(r.detachedNames()) == 0 {
			wait = r.opts.AttachRetryStart
			select {
			case <-ctx.Done():
				return
			case <-r.kick:
			}
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if r.retryAttach(ctx) {
			wait = r.opts.AttachRetryStart
		} else {
			wait = min(2*wait, r.opts.AttachRetryMax)
		}
	}
}

// retryAttach tests each detached source on a scratch instance. When one
// attaches there, it rebuilds the query instance and reports true.
func (r *Registry) retryAttach(ctx context.Context) bool {
	r.mu.RLock()
	rec := r.recovery
	r.mu.RUnlock()

	var ready []string
	for _, name := range r.detachedNames() {
		ds, err := r.Lookup(name)
		if err != nil {
			continue
		}
		attachCtx, cancel := context.WithTimeout(ctx, r.opts.AttachTimeout)
		err = rec.Scratch(attachCtx, func(ctx context.Context, conn *sql.Conn) error {
			return r.attach(ctx, conn, ds)
		})
		cancel()
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			r.setDetached(ctx, name, err)
			continue
		}
		ready = append(ready, name)
	}
	if len(ready) == 0 {
		return false
	}
	rb := &rebuildState{must: map[string]bool{}, results: map[string]error{}}
	r.mu.Lock()
	for _, name := range r.order {
		if !r.detached[name] {
			rb.must[name] = true
		}
	}
	r.rebuild = rb
	r.mu.Unlock()
	err := rec.Rebuild(ctx)
	r.mu.Lock()
	r.rebuild = nil
	results := rb.results
	r.mu.Unlock()
	if err != nil {
		// The old instance stays, so the detached set stays as it was.
		r.log.WarnContext(ctx, "datasource: rebuild of the query instance failed",
			slog.String("error", err.Error()),
		)
		return false
	}
	for _, name := range r.order {
		if res, ok := results[name]; ok {
			r.setDetached(ctx, name, res)
		}
	}
	r.mu.RLock()
	pool := r.pool
	r.mu.RUnlock()
	for _, name := range ready {
		if r.Detached(name) {
			continue
		}
		r.log.InfoContext(ctx, "datasource: attached again", slog.String("name", name))
		if rec.Attached != nil {
			rec.Attached(name)
		}
		if pool != nil {
			// Records the status. A failed probe is logged there.
			_ = r.Probe(ctx, name, pool)
		}
	}
	return true
}
