package mounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func writeFakeProcEntry(t *testing.T, procRoot string, pid, ppid int, comm string) string {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Fields 1..22; statFields splits after the last ")" and expects >= 20 fields.
	stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 0 0 0 20 0 1 0 100 0\n", pid, comm, ppid)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestHoldersAtParallelAndDisappearingPIDs(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(tmp, "workspace")
	sub := filepath.Join(target, "sub")
	file := filepath.Join(target, "notes.txt")
	sibling := filepath.Join(tmp, "workspace-sibling")
	for _, dir := range []string{sub, sibling} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key, err := KeyOf(target)
	if err != nil {
		t.Fatal(err)
	}
	devHex := fmt.Sprintf("%02x:%02x", unix.Major(key.Dev), unix.Minor(key.Dev))

	procRoot := filepath.Join(tmp, "proc")
	if err := os.MkdirAll(procRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// Non-numeric /proc entries that scanners must skip cleanly.
	for _, name := range []string{"self", "cpuinfo", "net"} {
		if err := os.MkdirAll(filepath.Join(procRoot, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Parent init process.
	writeFakeProcEntry(t, procRoot, 1, 0, "init")

	// Ignored daemon (pid 50), child (51), grandchild (52) all holding target.
	const ignorePID = 50
	for _, p := range []struct {
		pid, ppid int
		comm      string
	}{
		{50, 1, "slimtree"},
		{51, 50, "git"},
		{52, 51, "ssh"},
	} {
		d := writeFakeProcEntry(t, procRoot, p.pid, p.ppid, p.comm)
		if err := os.Symlink(sub, filepath.Join(d, "cwd")); err != nil {
			t.Fatal(err)
		}
	}

	// Non-holder processes in sibling dir or holding nothing.
	for pid := 200; pid < 220; pid++ {
		d := writeFakeProcEntry(t, procRoot, pid, 1, "idle")
		if err := os.Symlink(sibling, filepath.Join(d, "cwd")); err != nil {
			t.Fatal(err)
		}
	}

	// Live holders using cwd, root, fd, and maps across PID numbers that sort
	// differently lexicographically vs numerically to pin deterministic order.
	cwdHolder := writeFakeProcEntry(t, procRoot, 1000, 1, "shell")
	if err := os.Symlink(sub, filepath.Join(cwdHolder, "cwd")); err != nil {
		t.Fatal(err)
	}
	rootHolder := writeFakeProcEntry(t, procRoot, 2000, 1000, "chroot")
	if err := os.Symlink(target, filepath.Join(rootHolder, "root")); err != nil {
		t.Fatal(err)
	}
	fdHolder := writeFakeProcEntry(t, procRoot, 300, 1, "editor")
	if err := os.Symlink(file, filepath.Join(fdHolder, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	mapHolder := writeFakeProcEntry(t, procRoot, 45, 300, "mapper")
	mapLine := fmt.Sprintf("7f000000-7f001000 r--p 00000000 %s 12345 %s\n", devHex, file)
	if err := os.WriteFile(filepath.Join(mapHolder, "maps"), []byte(mapLine), 0o644); err != nil {
		t.Fatal(err)
	}

	// Vanishing PIDs: present during ReadDir, deleted before workers inspect them.
	vanishWhole := []int{60, 61, 62, 63, 64, 65}
	for _, pid := range vanishWhole {
		d := writeFakeProcEntry(t, procRoot, pid, 1, "ephemeral")
		if err := os.Symlink(sub, filepath.Join(d, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
	// Partially vanished PID: stat and maps disappear right after ReadDir.
	vanishPartialDir := writeFakeProcEntry(t, procRoot, 66, 1, "partial")
	if err := os.WriteFile(filepath.Join(vanishPartialDir, "maps"), []byte(mapLine), 0o644); err != nil {
		t.Fatal(err)
	}

	// os.ReadDir sorts lexicographically: "1000", "2000", "300", "45".
	want := []Holder{
		{PID: 1000, Command: "shell", ParentPID: 1, ParentCommand: "init"},
		{PID: 2000, Command: "chroot", ParentPID: 1000, ParentCommand: "shell"},
		{PID: 300, Command: "editor", ParentPID: 1, ParentCommand: "init"},
		{PID: 45, Command: "mapper", ParentPID: 300, ParentCommand: "editor"},
	}

	got, err := holdersAt(t.Context(), procRoot, target, key, ignorePID, func() {
		for _, pid := range vanishWhole {
			_ = os.RemoveAll(filepath.Join(procRoot, strconv.Itoa(pid)))
		}
		_ = os.Remove(filepath.Join(vanishPartialDir, "stat"))
		_ = os.Remove(filepath.Join(vanishPartialDir, "maps"))
		_ = os.RemoveAll(filepath.Join(vanishPartialDir, "fd"))
	})
	if err != nil {
		t.Fatalf("holdersAt with vanishing PIDs: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("holdersAt = %+v, want %+v", got, want)
	}

	// Repeated parallel scans must preserve exact deterministic order.
	for range 10 {
		again, err := holdersAt(t.Context(), procRoot, target, key, ignorePID, nil)
		if err != nil {
			t.Fatalf("repeated holdersAt: %v", err)
		}
		if !slices.Equal(again, want) {
			t.Fatalf("repeated holdersAt = %+v, want %+v", again, want)
		}
	}

	// Canceled context before and mid-scan must fail cleanly.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := holdersAt(canceled, procRoot, target, key, ignorePID, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("holdersAt(canceled) error = %v, want %v", err, context.Canceled)
	}
	midCtx, midCancel := context.WithCancel(t.Context())
	if _, err := holdersAt(midCtx, procRoot, target, key, ignorePID, midCancel); !errors.Is(err, context.Canceled) {
		t.Fatalf("holdersAt(mid-scan cancel) error = %v, want %v", err, context.Canceled)
	}
}

func BenchmarkHolders(b *testing.B) {
	dir, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	key, err := KeyOf(dir)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := Holders(ctx, dir, key, 0); err != nil {
			b.Fatal(err)
		}
	}
}
