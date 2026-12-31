package execfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// A fork while Write holds the file open would hand the child the write
// descriptor, and an exec of the file would fail with ETXTBSY until the child
// execs.
func TestWriteExcludesForksWhileTheFileIsOpen(t *testing.T) {
	ran, forkable := false, false
	testHookWhileOpen = func() {
		ran = true
		if syscall.ForkLock.TryLock() {
			forkable = true
			syscall.ForkLock.Unlock()
		}
	}
	t.Cleanup(func() { testHookWhileOpen = nil })
	path := filepath.Join(t.TempDir(), "script")
	if err := Write(path, []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("Write never ran the hook")
	}
	if forkable {
		t.Fatal("a fork could start while Write held the file open for writing")
	}
	out, err := exec.Command(path).Output()
	if err != nil || string(out) != "ran\n" {
		t.Fatalf("script output = %q, %v, want %q", out, err, "ran\n")
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	content := []byte("#!/bin/sh\necho copied\n")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatal(err)
	}
	openedForWrite := false
	testHookWhileOpen = func() { openedForWrite = true }
	t.Cleanup(func() { testHookWhileOpen = nil })

	if err := CopyFile(dst, src, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("dst mode = %v, want regular file", info.Mode())
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("dst perm = %o, want 700", got)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("dst content = %q, %v; want %q", got, err, content)
	}
	if runtime.GOOS == "darwin" && openedForWrite {
		t.Fatal("CopyFile on Darwin opened a writable descriptor instead of using clonefile")
	}
	out, err := exec.Command(dst).Output()
	if err != nil || string(out) != "copied\n" {
		t.Fatalf("script output = %q, %v, want %q", out, err, "copied\n")
	}
}

func TestCopyFileResolvesSymlinkSource(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	dst := filepath.Join(dir, "dst")
	content := []byte("#!/bin/sh\necho via-symlink\n")
	if err := os.WriteFile(target, content, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := CopyFile(dst, link, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("dst mode = %v, want regular file (not symlink)", info.Mode())
	}
	out, err := exec.Command(dst).Output()
	if err != nil || string(out) != "via-symlink\n" {
		t.Fatalf("script output = %q, %v, want %q", out, err, "via-symlink\n")
	}
}

// When clonefile is unavailable or fails, CopyFile falls back to streaming
// while holding syscall.ForkLock for reading so no forked child inherits the
// write descriptor.
func TestCopyFileFallbackExcludesForksWhileTheFileIsOpen(t *testing.T) {
	testHookCloneFile = func(string, string) error { return errors.ErrUnsupported }
	t.Cleanup(func() { testHookCloneFile = nil })
	ran, forkable := false, false
	testHookWhileOpen = func() {
		ran = true
		if syscall.ForkLock.TryLock() {
			forkable = true
			syscall.ForkLock.Unlock()
		}
	}
	t.Cleanup(func() { testHookWhileOpen = nil })

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	// Exceed copyBufSize to exercise multiple buffer iterations.
	content := []byte("#!/bin/sh\necho fallback\n#" + strings.Repeat("x", copyBufSize+4096) + "\n")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CopyFile(dst, src, 0o700); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("CopyFile fallback never ran the hook")
	}
	if forkable {
		t.Fatal("a fork could start while CopyFile held dst open for writing")
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("dst length = %d (%v), want %d", len(got), err, len(content))
	}
	out, err := exec.Command(dst).Output()
	if err != nil || string(out) != "fallback\n" {
		t.Fatalf("script output = %q, %v, want %q", out, err, "fallback\n")
	}
}

func TestCopyFileFallbackConcurrentForks(t *testing.T) {
	testHookCloneFile = func(string, string) error { return errors.ErrUnsupported }
	t.Cleanup(func() { testHookCloneFile = nil })

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = exec.Command("true").Run()
			}
		}
	})
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for i := range 20 {
		dst := filepath.Join(dir, "bin-"+string(rune('a'+i)))
		if err := CopyFile(dst, src, 0o700); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(dst).Output()
		if err != nil || string(out) != "ok\n" {
			t.Fatalf("iter %d: output = %q, %v; want %q", i, out, err, "ok\n")
		}
	}
}

func TestCopyFileMissingSourceLeavesNoDestination(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	if err := CopyFile(dst, filepath.Join(dir, "missing"), 0o700); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CopyFile(missing) = %v, want ErrNotExist", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dst exists after failed CopyFile: %v", err)
	}
}

func TestCopyFileRemovesDestinationOnCopyError(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src-dir")
	if err := os.Mkdir(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	if err := CopyFile(dst, srcDir, 0o700); err == nil {
		t.Fatal("CopyFile(dir) succeeded, want error")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dst exists after failed CopyFile: %v", err)
	}
}
