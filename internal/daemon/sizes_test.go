package daemon

import (
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cloudflare/artifact-fs/internal/model"
	"github.com/cloudflare/artifact-fs/internal/snapshot"
)

func TestSizeUpdateBatcherFlushNoAllocWhenEmpty(t *testing.T) {
	batcher := newSizeUpdateBatcher(nil, nil, "repo")
	allocs := testing.AllocsPerRun(100, func() {
		batcher.Flush()
	})
	if allocs != 0 {
		t.Fatalf("empty Flush allocated %.2f times/op, want 0", allocs)
	}
	if batcher.pending != nil {
		t.Fatalf("pending = %v, want nil", batcher.pending)
	}
}

func TestSizeUpdateBatcherZeroIdleFlushesAndCoalesces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	snap, err := snapshot.New(ctx, filepath.Join(t.TempDir(), "snap.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	gen, err := snap.PublishGeneration(ctx, "head", "main", []model.BaseNode{
		{RepoID: "repo", Path: ".", Type: "dir", Mode: 0o755, SizeState: "known"},
		{RepoID: "repo", Path: "a.txt", Type: "file", Mode: 0o644, ObjectOID: "a", SizeState: "unknown"},
		{RepoID: "repo", Path: "b.txt", Type: "file", Mode: 0o644, ObjectOID: "b", SizeState: "unknown"},
		{RepoID: "repo", Path: "c.txt", Type: "file", Mode: 0o644, ObjectOID: "c", SizeState: "unknown"},
	})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		var flushes atomic.Int32
		batcher := newSizeUpdateBatcher(snap, slog.New(slog.NewTextHandler(io.Discard, nil)), "repo")
		batcher.onFlush = func() {
			flushes.Add(1)
		}
		batcher.Start(t.Context())

		// Idle for 10 seconds (100x flush interval): zero flushes.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := flushes.Load(); got != 0 {
			t.Fatalf("idle flushes = %d, want 0", got)
		}

		// Two adds within one flush interval coalesce into a single flush.
		batcher.Add(gen, "a", 10)
		time.Sleep(batcher.interval / 2)
		batcher.Add(gen, "b", 20)
		synctest.Wait()
		if got := flushes.Load(); got != 0 {
			t.Fatalf("flushes before interval elapsed = %d, want 0", got)
		}

		time.Sleep(batcher.interval)
		synctest.Wait()
		if got := flushes.Load(); got != 1 {
			t.Fatalf("coalesced flushes = %d, want 1", got)
		}

		// Returning to idle triggers no further flushes.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := flushes.Load(); got != 1 {
			t.Fatalf("flushes after returning to idle = %d, want 1", got)
		}

		// Pending update added right before Stop is flushed cleanly on shutdown.
		batcher.Add(gen, "c", 30)
		batcher.Stop()
		if got := flushes.Load(); got != 2 {
			t.Fatalf("flushes after Stop = %d, want 2", got)
		}
	})

	for path, want := range map[string]int64{"a.txt": 10, "b.txt": 20, "c.txt": 30} {
		n, ok := lookupNode(t, snap, gen, path)
		if !ok {
			t.Fatalf("%s not found", path)
		}
		if n.SizeState != "known" || n.SizeBytes != want {
			t.Fatalf("%s size = %s/%d, want known/%d", path, n.SizeState, n.SizeBytes, want)
		}
	}
}

func TestSizeUpdateBatcherFlushesItemAddedDuringFlush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	snap, err := snapshot.New(ctx, filepath.Join(t.TempDir(), "snap.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	gen, err := snap.PublishGeneration(ctx, "head", "main", []model.BaseNode{
		{RepoID: "repo", Path: ".", Type: "dir", Mode: 0o755, SizeState: "known"},
		{RepoID: "repo", Path: "a.txt", Type: "file", Mode: 0o644, ObjectOID: "a", SizeState: "unknown"},
		{RepoID: "repo", Path: "b.txt", Type: "file", Mode: 0o644, ObjectOID: "b", SizeState: "unknown"},
	})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		var flushes atomic.Int32
		batcher := newSizeUpdateBatcher(snap, slog.New(slog.NewTextHandler(io.Discard, nil)), "repo")
		batcher.onFlush = func() {
			if flushes.Add(1) == 1 {
				batcher.Add(gen, "b", 20)
			}
		}
		batcher.Start(t.Context())
		defer batcher.Stop()

		batcher.Add(gen, "a", 10)
		time.Sleep(batcher.interval)
		synctest.Wait()
		if got := flushes.Load(); got != 1 {
			t.Fatalf("flushes after first interval = %d, want 1", got)
		}

		time.Sleep(batcher.interval)
		synctest.Wait()
		if got := flushes.Load(); got != 2 {
			t.Fatalf("flushes after second interval = %d, want 2", got)
		}
	})

	for path, want := range map[string]int64{"a.txt": 10, "b.txt": 20} {
		n, ok := lookupNode(t, snap, gen, path)
		if !ok {
			t.Fatalf("%s not found", path)
		}
		if n.SizeState != "known" || n.SizeBytes != want {
			t.Fatalf("%s size = %s/%d, want known/%d", path, n.SizeState, n.SizeBytes, want)
		}
	}
}
