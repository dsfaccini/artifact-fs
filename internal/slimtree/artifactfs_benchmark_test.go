package slimtree

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cloudflare/artifact-fs/internal/slimtree/state"
)

func BenchmarkRuntimeCopyCold(b *testing.B) {
	b.ReportAllocs()
	for i := range b.N {
		b.StopTimer()
		home, err := state.Open(filepath.Join(b.TempDir(), fmt.Sprintf("home-%d", i)))
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if _, err := runtimeCopy(home, runtime.GOOS); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRuntimeCopyWarm(b *testing.B) {
	home, err := state.Open(filepath.Join(b.TempDir(), "home"))
	if err != nil {
		b.Fatal(err)
	}
	if _, err := runtimeCopy(home, runtime.GOOS); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := runtimeCopy(home, runtime.GOOS); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteStateArchive(b *testing.B) {
	root := b.TempDir()
	stateDir := filepath.Join(root, "state")
	upperDir := filepath.Join(stateDir, "overlays", "wt", "upper")
	gitDir := filepath.Join(root, "gitdir")
	if err := os.MkdirAll(upperDir, 0o700); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 4096)
	for i := range payload {
		payload[i] = byte(i%91 + 33)
	}
	for i := range 1000 {
		if err := os.WriteFile(filepath.Join(upperDir, fmt.Sprintf("entry-%04d", i)), payload, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/wt\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	r := state.Record{StateDir: stateDir, GitDir: gitDir}
	outPath := filepath.Join(root, "state.tar.gz")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	var lastSize int64
	for range b.N {
		f, err := os.Create(outPath)
		if err != nil {
			b.Fatal(err)
		}
		err = writeStateArchive(ctx, f, r, nil, io.Discard)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			b.Fatal(err)
		}
		if info, err := os.Stat(outPath); err == nil {
			lastSize = info.Size()
		}
	}
	b.ReportMetric(float64(lastSize), "archive-bytes")
}
