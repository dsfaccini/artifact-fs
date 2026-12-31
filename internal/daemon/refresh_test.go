package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cloudflare/artifact-fs/internal/model"
)

// lockedPreparation is an async repo whose refresh loop ticks only on ticks.
// atLock runs once, while the next preparation of the repo holds its prepare
// lock, and busy receives once a refresh or a fetch command finds that lock
// held.
type lockedPreparation struct {
	*servedAsyncRepo
	ticks chan time.Time
	busy  chan struct{}
}

func newLockedPreparation(t *testing.T, atLock func(*lockedPreparation)) *lockedPreparation {
	t.Helper()
	f := &lockedPreparation{ticks: make(chan time.Time), busy: make(chan struct{}, 1)}
	var armed atomic.Bool
	f.servedAsyncRepo = newServedAsyncRepo(t, func(svc *Service) {
		svc.refreshTicks = f.ticks
		svc.lockBusy = func(lockName string) {
			if lockName != "repo.prepare.lock" {
				return
			}
			select {
			case f.busy <- struct{}{}:
			default:
			}
		}
		// readyRecorded runs while the preparation holds the prepare lock.
		svc.readyRecorded = func() {
			if armed.CompareAndSwap(true, false) {
				atLock(f)
			}
		}
	}, nil)
	commitFile(t, f.remote, "README.md", "two\n")
	armed.Store(true)
	if err := f.requestPrepare(t.Context(), "again"); err != nil {
		t.Fatal(err)
	}
	f.svc.prepareWorkers.Wait()
	if armed.Load() {
		t.Fatal("the preparation never recorded ready")
	}
	return f
}

// A stop of the runtime while its refresh waits for the prepare lock ends
// the refresh without a fetch, so repo_runtime keeps no fetch failure. The
// stop's drain waits for the refresh loop, so any write of the refresh has
// landed once the stop returns.
func TestStopWhileARefreshWaitsForThePrepareLockRecordsNoFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var before model.RepoRuntimeRecord
	stopped := make(chan error, 1)
	f := newLockedPreparation(t, func(f *lockedPreparation) {
		rec, ok, err := f.svc.registry.GetRuntime(ctx, f.cfg.ID)
		if err != nil || !ok {
			t.Errorf("runtime record before the stop = %v, %v; want it recorded", ok, err)
		}
		before = rec
		f.ticks <- time.Now()
		select {
		case f.ticks <- time.Now():
			stopped <- errors.New("a refresh fetched while a preparation of its repo held the prepare lock")
			return
		case <-f.busy:
		}
		// The preparation is one of the runtime's workers, which the stop's
		// drain waits for, so it goes on once the stop ended rt.ctx, or once
		// a stop that failed before that returned.
		stopDone := make(chan struct{})
		go func() {
			stopped <- f.svc.unmount(f.cfg.ID)
			close(stopDone)
		}()
		select {
		case <-f.rt.ctx.Done():
		case <-stopDone:
		}
	})
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	rec, ok, err := f.svc.registry.GetRuntime(ctx, f.cfg.ID)
	if err != nil || !ok {
		t.Fatalf("runtime record after the stop = %v, %v; want it recorded", ok, err)
	}
	if rec.LastError != "" || rec.LastErrorPhase != "" || rec.Attempts != 0 || !rec.NextRetryAt.IsZero() {
		t.Fatalf("runtime record after the stop has error %q in phase %q, %d attempts, next retry %v; want no failure", rec.LastError, rec.LastErrorPhase, rec.Attempts, rec.NextRetryAt)
	}
	if rec.LastFetchResult != before.LastFetchResult || !rec.LastFetchAt.Equal(before.LastFetchAt) {
		t.Fatalf("last fetch after the stop = %q at %v, want %q at %v as before the refresh", rec.LastFetchResult, rec.LastFetchAt, before.LastFetchResult, before.LastFetchAt)
	}
}

// The fetch command reads the repo again once it holds the prepare lock: what
// held the lock can have changed the repo's fetch ref or refresh policy. Here
// set-refresh turns the refresh off while the command waits, and the command
// refuses the repo instead of fetching it.
func TestFetchCommandReadsTheRepoAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fetched := make(chan error, 1)
	newLockedPreparation(t, func(f *lockedPreparation) {
		go func() { fetched <- f.svc.ctl().FetchNow(ctx, f.cfg.Name) }()
		select {
		case err := <-fetched:
			fetched <- fmt.Errorf("the fetch command returned %v while a preparation of its repo held the prepare lock", err)
			return
		case <-f.busy:
		}
		if err := f.svc.ctl().SetRefresh(ctx, f.cfg.Name, model.RefreshPolicy{RemoteRefreshDisabled: true}); err != nil {
			t.Errorf("set-refresh while the fetch command waits: %v", err)
		}
	})
	if err := <-fetched; err == nil || !strings.Contains(err.Error(), "remote refresh is disabled") {
		t.Fatalf("fetch command after set-refresh turned the refresh off = %v, want it refused", err)
	}
}

type refreshCountGit struct {
	model.GitStore
	fetches atomic.Int32
}

func (g *refreshCountGit) FetchNonInteractive(context.Context, model.RepoConfig) error {
	g.fetches.Add(1)
	return nil
}

func (g *refreshCountGit) ComputeAheadBehind(context.Context, model.RepoConfig) (int, int, bool, error) {
	return 0, 0, false, nil
}

func TestRefreshLoopParksWhenDisabledAndResumesOnEnable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc, err := New(ctx, filepath.Join(t.TempDir(), "artifact-fs"), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	stub := &refreshCountGit{GitStore: svc.git}
	svc.git = stub

	cfg := model.RepoConfig{
		RepoPaths:     model.RepoPaths{ID: "repo", Name: "repo"},
		RefreshPolicy: model.RefreshPolicy{RefreshInterval: 50 * time.Millisecond, RemoteRefreshDisabled: true},
	}

	synctest.Test(t, func(t *testing.T) {
		rtCtx, cancel := context.WithCancel(t.Context())
		rt := &repoRuntime{
			ctx:     rtCtx,
			cancel:  cancel,
			refresh: make(chan time.Duration, 1),
			cfg:     cfg,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.refreshLoop(rt)
		}()

		// Disabled at startup: parks with zero timer wakeups and zero fetches.
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := stub.fetches.Load(); got != 0 {
			t.Fatalf("fetches while disabled at startup = %d, want 0", got)
		}

		// Re-enabling starts periodic ticking on the new interval.
		svc.updateRuntimeRefresh(rt, model.RefreshPolicy{
			RefreshInterval:       100 * time.Millisecond,
			RemoteRefreshDisabled: false,
		})
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if got := stub.fetches.Load(); got != 2 {
			t.Fatalf("fetches after re-enabling = %d, want 2", got)
		}

		// Disabling again stops the ticker and parks with zero further fetches.
		svc.updateRuntimeRefresh(rt, model.RefreshPolicy{
			RefreshInterval:       100 * time.Millisecond,
			RemoteRefreshDisabled: true,
		})
		synctest.Wait()
		before := stub.fetches.Load()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := stub.fetches.Load(); got != before {
			t.Fatalf("fetches after disabling = %d, want %d", got, before)
		}

		cancel()
		<-done
	})
}

func TestRefreshLoopStopsTickerWhenDisabledWithZeroInterval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc, err := New(ctx, filepath.Join(t.TempDir(), "artifact-fs"), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	stub := &refreshCountGit{GitStore: svc.git}
	svc.git = stub

	cfg := model.RepoConfig{
		RepoPaths:     model.RepoPaths{ID: "repo", Name: "repo"},
		RefreshPolicy: model.RefreshPolicy{RefreshInterval: 50 * time.Millisecond, RemoteRefreshDisabled: false},
	}

	synctest.Test(t, func(t *testing.T) {
		rtCtx, cancel := context.WithCancel(t.Context())
		rt := &repoRuntime{
			ctx:     rtCtx,
			cancel:  cancel,
			refresh: make(chan time.Duration, 1),
			cfg:     cfg,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.refreshLoop(rt)
		}()

		time.Sleep(75 * time.Millisecond)
		synctest.Wait()
		if got := stub.fetches.Load(); got != 1 {
			t.Fatalf("initial fetches = %d, want 1", got)
		}

		svc.updateRuntimeRefresh(rt, model.RefreshPolicy{RemoteRefreshDisabled: true})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := stub.fetches.Load(); got != 1 {
			t.Fatalf("fetches after disabling with zero interval = %d, want 1", got)
		}

		cancel()
		<-done
	})
}

func TestRefreshLoopStopsListeningImmediatelyWhenDisabledWithZeroInterval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc, err := New(ctx, filepath.Join(t.TempDir(), "artifact-fs"), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	stub := &refreshCountGit{GitStore: svc.git}
	svc.git = stub

	cfg := model.RepoConfig{
		RepoPaths:     model.RepoPaths{ID: "repo", Name: "repo"},
		RefreshPolicy: model.RefreshPolicy{RefreshInterval: time.Hour, RemoteRefreshDisabled: false},
	}

	synctest.Test(t, func(t *testing.T) {
		ticks := make(chan time.Time)
		svc.refreshTicks = ticks
		rtCtx, cancel := context.WithCancel(t.Context())
		rt := &repoRuntime{
			ctx:     rtCtx,
			cancel:  cancel,
			refresh: make(chan time.Duration, 1),
			cfg:     cfg,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.refreshLoop(rt)
		}()

		synctest.Wait()
		ticks <- time.Now()
		synctest.Wait()
		if got := stub.fetches.Load(); got != 1 {
			t.Fatalf("initial fetches = %d, want 1", got)
		}

		// Disabling with zero interval (as set-refresh never stores) must
		// wake refreshLoop and stop its ticker immediately instead of waiting
		// for one final tick.
		svc.updateRuntimeRefresh(rt, model.RefreshPolicy{RemoteRefreshDisabled: true})
		synctest.Wait()
		select {
		case ticks <- time.Now():
			t.Fatal("refreshLoop still accepted a tick after disabling with zero interval")
		default:
		}

		cancel()
		<-done
	})
}
