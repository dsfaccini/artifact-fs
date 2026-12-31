package apfsclone

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func BenchmarkAdd(b *testing.B) {
	const (
		numDirs     = 200
		filesPerDir = 25
		totalFiles  = numDirs * filesPerDir
	)
	root := b.TempDir()
	base := filepath.Join(root, "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		b.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		b.Helper()
		cmd := exec.CommandContext(b.Context(), "git", append([]string{"-C", dir, "-c", "user.name=bench", "-c", "user.email=bench@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(base, "init", "-q", "--initial-branch=main")
	payload := []byte("package bench\n\nconst value = \"benchmark-content-for-apfsclone\"\n")
	for d := range numDirs {
		dir := filepath.Join(base, fmt.Sprintf("pkg/mod_%03d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := range filesPerDir {
			p := filepath.Join(dir, fmt.Sprintf("file_%03d.go", f))
			if err := os.WriteFile(p, payload, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	runGit(base, "add", "-A")
	runGit(base, "commit", "-qm", "seed")
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || (d.IsDir() && d.Name() == ".git") {
			return fs.SkipDir
		}
		if d.Type().IsRegular() {
			return os.Chtimes(p, time.Time{}, baseMtime)
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	runGit(base, "status")

	var clone Clonefile
	if runtime.GOOS != "darwin" {
		clone = copyClone
	}

	b.ResetTimer()
	for i := range b.N {
		dest := filepath.Join(root, fmt.Sprintf("wt-%d", i))
		branch := fmt.Sprintf("bench-%d", i)
		res, err := Add(b.Context(), Options{
			Base:    base,
			Path:    dest,
			Commit:  "HEAD",
			AddArgs: []string{"-q", "-b", branch},
			Clone:   clone,
			Stdout:  io.Discard,
			Stderr:  io.Discard,
		})
		if err != nil {
			b.Fatalf("Add: %v", err)
		}
		if res.Cloned != totalFiles {
			b.Fatalf("Cloned = %d, want %d", res.Cloned, totalFiles)
		}
		b.StopTimer()
		runGit(base, "worktree", "remove", "--force", dest)
		runGit(base, "branch", "-D", branch)
		b.StartTimer()
	}
}
