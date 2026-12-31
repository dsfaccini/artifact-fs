package daemon

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/artifact-fs/internal/snapshot"
)

type sizeUpdateBatcher struct {
	snapshot *snapshot.Store
	logger   *slog.Logger
	repoName string
	interval time.Duration
	stopOnce sync.Once
	stopCh   chan struct{}
	wakeCh   chan struct{}
	done     chan struct{}
	mu       sync.Mutex
	pending  map[int64]map[string]int64
	stopped  bool
	onFlush  func()
}

func newSizeUpdateBatcher(snap *snapshot.Store, logger *slog.Logger, repoName string) *sizeUpdateBatcher {
	return &sizeUpdateBatcher{
		snapshot: snap,
		logger:   logger,
		repoName: repoName,
		interval: sizeUpdateFlushInterval,
		stopCh:   make(chan struct{}),
		wakeCh:   make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

func (b *sizeUpdateBatcher) Start(ctx context.Context) {
	go b.run(ctx)
}

func (b *sizeUpdateBatcher) Add(generation int64, objectOID string, size int64) {
	if generation <= 0 || strings.TrimSpace(objectOID) == "" {
		return
	}
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	wasEmpty := len(b.pending) == 0
	if b.pending == nil {
		b.pending = map[int64]map[string]int64{}
	}
	if b.pending[generation] == nil {
		b.pending[generation] = map[string]int64{}
	}
	b.pending[generation][objectOID] = size
	b.mu.Unlock()
	if wasEmpty {
		select {
		case b.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (b *sizeUpdateBatcher) Stop() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		b.stopped = true
		b.mu.Unlock()
		close(b.stopCh)
		<-b.done
		b.Flush()
	})
}

func (b *sizeUpdateBatcher) hasPending() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending) > 0
}

func (b *sizeUpdateBatcher) run(ctx context.Context) {
	defer close(b.done)
	defer b.Flush()
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.stopCh:
			return
		case <-b.wakeCh:
			if timerC != nil || !b.hasPending() {
				continue
			}
			if timer == nil {
				timer = time.NewTimer(b.interval)
			} else {
				timer.Reset(b.interval)
			}
			timerC = timer.C
		case <-timerC:
			timerC = nil
			b.Flush()
		}
	}
}

func (b *sizeUpdateBatcher) Flush() {
	b.mu.Lock()
	if len(b.pending) == 0 {
		b.mu.Unlock()
		return
	}
	pending := b.pending
	b.pending = nil
	onFlush := b.onFlush
	b.mu.Unlock()
	if onFlush != nil {
		onFlush()
	}
	for gen, sizes := range pending {
		if err := b.snapshot.UpdateSizes(context.Background(), gen, sizes); err != nil && b.logger != nil {
			b.logger.Warn("snapshot size backfill failed", "repo", b.repoName, "generation", gen, "error", err)
		}
	}
}
