package overlay

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cloudflare/artifact-fs/internal/model"
)

func benchStore(b *testing.B) *Store {
	dir := b.TempDir()
	s, err := New(context.Background(), model.RepoPaths{ID: "bench", OverlayDir: dir, OverlayDBPath: filepath.Join(dir, "overlay.sqlite")})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	return s
}

func benchWriteChunks(b *testing.B, size int) {
	s := benchStore(b)
	ctx := context.Background()
	if _, err := s.CreateFile(ctx, "out.bin", 0o644); err != nil {
		b.Fatal(err)
	}
	chunk := make([]byte, size)
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := range b.N {
		if _, err := s.WriteFile(ctx, "out.bin", int64(i)*int64(size), chunk); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOverlayWriteFile4KiBChunks(b *testing.B)   { benchWriteChunks(b, 4096) }
func BenchmarkOverlayWriteFile128KiBChunks(b *testing.B) { benchWriteChunks(b, 128*1024) }

func BenchmarkOverlayUpsert(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := range b.N {
		e := model.OverlayEntry{Path: "x.txt", Kind: model.OverlayKindCreate, Mode: 0o644, SizeBytes: int64(i), MtimeUnixNs: int64(i), CtimeUnixNs: int64(i)}
		if err := s.upsertEntry(ctx, e); err != nil {
			b.Fatal(err)
		}
	}
}

// One 4 KiB write per new file, then the flush of its close.
func BenchmarkOverlayCreateWriteClose4KiB(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	chunk := make([]byte, 4096)
	b.ResetTimer()
	for i := range b.N {
		path := "f" + strconv.Itoa(i)
		if _, err := s.CreateFile(ctx, path, 0o644); err != nil {
			b.Fatal(err)
		}
		if _, err := s.WriteFile(ctx, path, 0, chunk); err != nil {
			b.Fatal(err)
		}
		if err := s.FlushFile(ctx, path); err != nil {
			b.Fatal(err)
		}
	}
}

// One 4 KiB write, then an fsync.
func BenchmarkOverlayWriteSync4KiB(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	if _, err := s.CreateFile(ctx, "out.bin", 0o644); err != nil {
		b.Fatal(err)
	}
	chunk := make([]byte, 4096)
	b.ResetTimer()
	for i := range b.N {
		if _, err := s.WriteFile(ctx, "out.bin", int64(i)*4096, chunk); err != nil {
			b.Fatal(err)
		}
		if err := s.SyncFile(ctx, "out.bin"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadChangesSince(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	for i := range 20 {
		path := "f" + strconv.Itoa(i)
		if _, err := s.CreateFile(ctx, path, 0o644); err != nil {
			b.Fatal(err)
		}
		if err := s.FlushFile(ctx, path); err != nil {
			b.Fatal(err)
		}
	}
	initial, ok, err := ReadChangesSince(ctx, s.repo, 0)
	if err != nil || !ok {
		b.Fatalf("ReadChangesSince = %v, %v", ok, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, ok, err := ReadChangesSince(ctx, s.repo, initial.Seq)
		if err != nil || !ok || got.Instance != initial.Instance {
			b.Fatalf("ReadChangesSince = %+v, %v, %v", got, ok, err)
		}
	}
}

func BenchmarkReadChangesSince45k(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO overlay_changes(path) VALUES (?)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 45000 {
		if _, err := stmt.ExecContext(ctx, "dir/sub/file-"+strconv.Itoa(i)); err != nil {
			b.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	initial, ok, err := ReadChangesSince(ctx, s.repo, 0)
	if err != nil || !ok || len(initial.Paths) != 45000 {
		b.Fatalf("ReadChangesSince(0) = %d paths, %v, %v", len(initial.Paths), ok, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got, ok, err := ReadChangesSince(ctx, s.repo, initial.Seq)
		if err != nil || !ok || got.Instance != initial.Instance || len(got.Paths) != 0 {
			b.Fatalf("ReadChangesSince = %+v, %v, %v", got, ok, err)
		}
	}
}
