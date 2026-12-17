// SPDX-License-Identifier: AGPL-3.0-or-later

package datasource_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bino-bi/sluice/internal/datasource"
	"github.com/bino-bi/sluice/pkg/apitypes"
	pkgds "github.com/bino-bi/sluice/pkg/datasource"
	"github.com/bino-bi/sluice/pkg/datasource/testfakes"
)

// attachErrs dials a per-catalog attach result for the fake_attach_test
// driver. Tests must use unique catalog names to stay independent.
var attachErrs sync.Map // name -> error

const fakeAttachType = "fake_attach_test"

func init() {
	pkgds.Register(fakeAttachType, func(_ context.Context, spec pkgds.Spec) (pkgds.DataSource, error) {
		name := spec.Name
		return testfakes.New(name, pkgds.Schema{Catalog: name},
			testfakes.WithAttachHook(func(context.Context, *sql.Conn, pkgds.AttachOptions) error {
				if v, ok := attachErrs.Load(name); ok && v != nil {
					return v.(error)
				}
				return nil
			})), nil
	})
}

func attachSpec(name string) *apitypes.DataSource {
	return &apitypes.DataSource{
		TypeMeta: apitypes.TypeMeta{APIVersion: "sluice.dev/v1alpha1", Kind: apitypes.KindDataSource},
		Metadata: apitypes.ObjectMeta{Name: name},
		Spec:     apitypes.DataSourceSpec{Type: apitypes.DataSourceType(fakeAttachType)},
	}
}

func newAttachRegistry(t *testing.T, failFast bool, names ...string) *datasource.Registry {
	t.Helper()
	specs := make([]*apitypes.DataSource, 0, len(names))
	for _, n := range names {
		specs = append(specs, attachSpec(n))
	}
	r, err := datasource.New(context.Background(), datasource.Options{
		Snapshot:         &datasource.Snapshot{DataSources: specs},
		HealthInterval:   -1,
		FailFast:         failFast,
		AttachRetryStart: 10 * time.Millisecond,
		AttachRetryMax:   40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func statusOf(r *datasource.Registry, name string) datasource.Status {
	for _, s := range r.Statuses() {
		if s.Name == name {
			return s
		}
	}
	return datasource.Status{}
}

func TestAttachHook_FailFastStopsOnAttachError(t *testing.T) {
	attachErrs.Store("af-bad", errors.New("connection refused"))
	r := newAttachRegistry(t, true, "af-good", "af-bad")
	err := r.AttachHook()(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), `"af-bad"`) {
		t.Fatalf("AttachHook = %v, want the error of af-bad", err)
	}
	if r.Detached("af-bad") {
		t.Error("failFast marked af-bad detached")
	}
}

func TestAttachHook_DegradedSkipsSourceThatFails(t *testing.T) {
	attachErrs.Store("dg-bad", errors.New("connection refused"))
	r := newAttachRegistry(t, false, "dg-good", "dg-bad")
	if err := r.AttachHook()(context.Background(), nil); err != nil {
		t.Fatalf("AttachHook = %v, want nil in degraded mode", err)
	}
	if !r.Detached("dg-bad") || !r.Detached("DG-BAD") {
		t.Error("dg-bad not detached")
	}
	if r.Detached("dg-good") {
		t.Error("dg-good detached")
	}
	st := statusOf(r, "dg-bad")
	if st.Healthy || st.LastError != "attach: connection refused" {
		t.Fatalf("dg-bad status = %+v, want unhealthy with the attach error", st)
	}

	// A health probe must not hide the attach error or mark it healthy.
	if err := r.Probe(context.Background(), "dg-bad", fakePool{}); err == nil {
		t.Fatal("Probe of a detached source succeeded")
	}
	if st := statusOf(r, "dg-bad"); st.Healthy || st.LastError != "attach: connection refused" {
		t.Fatalf("status after probe = %+v", st)
	}
	if err := r.Probe(context.Background(), "dg-good", fakePool{}); err != nil {
		t.Fatalf("Probe dg-good: %v", err)
	}
	if !r.Healthy("DG-GOOD") {
		t.Error("Healthy(DG-GOOD) = false after a good probe")
	}
	if r.Healthy("dg-bad") || r.Healthy("nope") {
		t.Error("Healthy is true for a detached or unknown source")
	}
}

func TestSetRecovery_RetriesWithGrowingPauseThenAttaches(t *testing.T) {
	attachErrs.Store("rc-bad", errors.New("connection refused"))
	r := newAttachRegistry(t, false, "rc-good", "rc-bad")
	hook := r.AttachHook()
	if err := hook(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	r.SetPool(context.Background(), fakePool{})

	var (
		mu       sync.Mutex
		tries    []time.Time
		rebuilds int
		attached []string
	)
	r.SetRecovery(datasource.Recovery{
		Scratch: func(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
			mu.Lock()
			tries = append(tries, time.Now())
			mu.Unlock()
			return fn(ctx, nil)
		},
		Rebuild: func(ctx context.Context) error {
			mu.Lock()
			rebuilds++
			mu.Unlock()
			return hook(ctx, nil)
		},
		Attached: func(c string) {
			mu.Lock()
			attached = append(attached, c)
			mu.Unlock()
		},
	})

	waitFor(t, "five failed tries", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(tries) >= 5
	})
	mu.Lock()
	gaps := make([]time.Duration, 0, 4)
	for i := 1; i < 5; i++ {
		gaps = append(gaps, tries[i].Sub(tries[i-1]))
	}
	if rebuilds != 0 {
		t.Errorf("rebuilds = %d while the source is down, want 0", rebuilds)
	}
	mu.Unlock()
	// 10ms, 20ms, 40ms, 40ms: the pause doubles and stops at the max.
	if gaps[1] < 20*time.Millisecond || gaps[2] < 40*time.Millisecond || gaps[3] < 40*time.Millisecond {
		t.Errorf("pauses %v do not grow to the max", gaps)
	}
	if st := statusOf(r, "rc-bad"); st.Healthy || !strings.HasPrefix(st.LastError, "attach: ") {
		t.Fatalf("status while down = %+v", st)
	}

	attachErrs.Store("rc-bad", nil)
	waitFor(t, "rc-bad healthy", func() bool {
		return !r.Detached("rc-bad") && statusOf(r, "rc-bad").Healthy
	})
	mu.Lock()
	defer mu.Unlock()
	if rebuilds != 1 {
		t.Errorf("rebuilds = %d, want 1", rebuilds)
	}
	if len(attached) != 1 || attached[0] != "rc-bad" {
		t.Errorf("Attached calls = %v, want [rc-bad]", attached)
	}
	if st := statusOf(r, "rc-bad"); st.LastError != "" {
		t.Errorf("LastError = %q after recovery", st.LastError)
	}
}

func TestSetRecovery_FailFastDoesNothing(t *testing.T) {
	r := newAttachRegistry(t, true, "ff-only")
	called := make(chan struct{}, 1)
	r.SetRecovery(datasource.Recovery{
		Scratch: func(context.Context, func(context.Context, *sql.Conn) error) error {
			called <- struct{}{}
			return nil
		},
		Rebuild: func(context.Context) error { return nil },
	})
	select {
	case <-called:
		t.Fatal("failFast registry ran the attach loop")
	case <-time.After(50 * time.Millisecond):
	}
}

// A rebuild must not trade a source that works for one that came back.
// The recovered source comes first, so AttachHook sees it attach before
// the working source fails: that result must not count.
func TestSetRecovery_FailedRebuildKeepsTheDetachedSet(t *testing.T) {
	attachErrs.Store("kp-bad", errors.New("connection refused"))
	r := newAttachRegistry(t, false, "kp-bad", "kp-good")
	hook := r.AttachHook()
	if err := hook(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	rebuilds := 0
	r.SetRecovery(datasource.Recovery{
		Scratch: func(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
			return fn(ctx, nil)
		},
		Rebuild: func(ctx context.Context) error {
			// kp-bad works again, kp-good fails on the new instance.
			attachErrs.Store("kp-good", errors.New("gone"))
			defer attachErrs.Store("kp-good", nil)
			err := hook(ctx, nil)
			if err == nil || !strings.Contains(err.Error(), `"kp-good"`) {
				t.Errorf("rebuild hook = %v, want the error of kp-good", err)
			}
			mu.Lock()
			rebuilds++
			mu.Unlock()
			return err
		},
	})
	attachErrs.Store("kp-bad", nil)
	// The loop keeps trying after a failed rebuild.
	waitFor(t, "two rebuilds", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return rebuilds >= 2
	})
	if !r.Detached("kp-bad") {
		t.Error("kp-bad attached although every rebuild failed")
	}
	if r.Detached("kp-good") {
		t.Error("kp-good detached by a failed rebuild")
	}
}
