package watcher

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestWatchTriggersOnHeadChange(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	mainRef := filepath.Join(gitDir, "refs", "heads", "main")
	featureRef := filepath.Join(gitDir, "refs", "heads", "feature")
	if err := os.MkdirAll(filepath.Dir(mainRef), 0o755); err != nil {
		t.Fatalf("mkdir refs: %v", err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(mainRef, []byte("main"), 0o644); err != nil {
		t.Fatalf("write main ref: %v", err)
	}
	if err := os.WriteFile(featureRef, []byte("feature"), 0o644); err != nil {
		t.Fatalf("write feature ref: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		p := New()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		ctx := t.Context()
		changed := make(chan struct{}, 1)
		go p.Watch(ctx, gitDir, ticker.C, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		select {
		case <-changed:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected initial reconciliation")
		}

		if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
			t.Fatalf("update HEAD: %v", err)
		}

		select {
		case <-changed:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected HEAD change notification")
		}
	})
}

func TestWatchTriggersOnCurrentBranchAdvance(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	refPath := filepath.Join(gitDir, "refs", "heads", "main")
	if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
		t.Fatalf("mkdir refs: %v", err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(refPath, []byte("commit-1"), 0o644); err != nil {
		t.Fatalf("write ref: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		p := New()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		ctx := t.Context()
		changed := make(chan struct{}, 1)
		go p.Watch(ctx, gitDir, ticker.C, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		select {
		case <-changed:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected initial reconciliation")
		}

		if err := os.WriteFile(refPath, []byte("commit-2"), 0o644); err != nil {
			t.Fatalf("update ref: %v", err)
		}

		select {
		case <-changed:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected branch advance notification")
		}
	})
}

func TestHeadChangedPrimesNewBranchRef(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	mainRef := filepath.Join(gitDir, "refs", "heads", "main")
	featureRef := filepath.Join(gitDir, "refs", "heads", "feature")
	if err := os.MkdirAll(filepath.Dir(mainRef), 0o755); err != nil {
		t.Fatalf("mkdir refs: %v", err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(mainRef, []byte("commit-1"), 0o644); err != nil {
		t.Fatalf("write main ref: %v", err)
	}
	if err := os.WriteFile(featureRef, []byte("commit-a"), 0o644); err != nil {
		t.Fatalf("write feature ref: %v", err)
	}

	p := New()
	if p.headChanged(headPath) {
		t.Fatal("initial poll should only prime state")
	}

	if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
		t.Fatalf("switch HEAD: %v", err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected HEAD switch to be detected")
	}

	if err := os.WriteFile(featureRef, []byte("commit-b"), 0o644); err != nil {
		t.Fatalf("advance feature ref: %v", err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected first advance on new branch to be detected")
	}
}

func TestHeadChangedTreatsFirstLooseRefAppearanceAsChange(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	mainRef := filepath.Join(gitDir, "refs", "heads", "main")
	featureRef := filepath.Join(gitDir, "refs", "heads", "feature")
	if err := os.MkdirAll(filepath.Dir(mainRef), 0o755); err != nil {
		t.Fatalf("mkdir refs: %v", err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(mainRef, []byte("commit-1"), 0o644); err != nil {
		t.Fatalf("write main ref: %v", err)
	}

	p := New()
	if p.headChanged(headPath) {
		t.Fatal("initial poll should only prime state")
	}

	if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
		t.Fatalf("switch HEAD: %v", err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected HEAD switch to be detected")
	}

	if err := os.WriteFile(featureRef, []byte("commit-a"), 0o644); err != nil {
		t.Fatalf("create feature ref: %v", err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected first loose ref appearance to be treated as a change")
	}
}

func TestHeadChangedTreatsPackedStartupRefAppearanceAsChange(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	refPath := filepath.Join(gitDir, "refs", "heads", "main")
	if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
		t.Fatalf("mkdir refs: %v", err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	p := New()
	if p.headChanged(headPath) {
		t.Fatal("initial poll should only prime state")
	}

	if err := os.WriteFile(refPath, []byte("commit-1"), 0o644); err != nil {
		t.Fatalf("create main ref: %v", err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected first loose ref after startup to be treated as a change")
	}
}

func TestHeadChangedDetectsRefContentChangeWithSameMtime(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	refPath := filepath.Join(gitDir, "refs", "heads", "main")
	if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refPath, []byte("commit-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(refPath)
	if err != nil {
		t.Fatal(err)
	}
	p := New()
	if p.headChanged(headPath) {
		t.Fatal("initial poll should prime state")
	}
	if err := os.WriteFile(refPath, []byte("commit-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(refPath, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if !p.headChanged(headPath) {
		t.Fatal("expected content change with unchanged mtime")
	}
}

func TestWatchIgnoresIndexOnlyChanges(t *testing.T) {
	gitDir := t.TempDir()
	headPath := filepath.Join(gitDir, "HEAD")
	indexPath := filepath.Join(gitDir, "index")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(indexPath, []byte("index"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		p := New()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		ctx := t.Context()
		changed := make(chan struct{}, 1)
		go p.Watch(ctx, gitDir, ticker.C, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		select {
		case <-changed:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected initial reconciliation")
		}

		if err := os.WriteFile(indexPath, []byte("index updated"), 0o644); err != nil {
			t.Fatalf("update index: %v", err)
		}

		select {
		case <-changed:
			t.Fatal("unexpected callback for index-only change")
		case <-time.After(100 * time.Millisecond):
		}
	})
}

func TestHeadChangedReadsHeadOnceAndCachesCommonDir(t *testing.T) {
	t.Run("linked-worktree", func(t *testing.T) {
		common := t.TempDir()
		gitDir := filepath.Join(common, "worktrees", "topic")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(common, "refs", "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		commonDirPath := filepath.Join(gitDir, "commondir")
		headPath := filepath.Join(gitDir, "HEAD")
		mainRef := filepath.Join(common, "refs", "heads", "main")
		featureRef := filepath.Join(common, "refs", "heads", "feature")
		for path, val := range map[string]string{
			commonDirPath: "../..\n",
			headPath:      "ref: refs/heads/main\n",
			mainRef:       "commit-1\n",
			featureRef:    "commit-a\n",
		} {
			if err := os.WriteFile(path, []byte(val), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		reads := map[string]int{}
		p := New()
		p.readFile = func(path string) ([]byte, error) {
			reads[path]++
			return os.ReadFile(path)
		}

		if p.headChanged(headPath) {
			t.Fatal("initial poll should prime state")
		}
		if reads[headPath] != 1 || reads[commonDirPath] != 1 || reads[mainRef] != 1 {
			t.Fatalf("prime reads = head:%d commondir:%d main:%d, want 1/1/1", reads[headPath], reads[commonDirPath], reads[mainRef])
		}

		clear(reads)
		for range 5 {
			if p.headChanged(headPath) {
				t.Fatal("unchanged poll reported change")
			}
		}
		if reads[headPath] != 5 || reads[commonDirPath] != 0 || reads[mainRef] != 5 {
			t.Fatalf("steady reads = head:%d commondir:%d main:%d, want 5/0/5", reads[headPath], reads[commonDirPath], reads[mainRef])
		}

		clear(reads)
		if err := os.WriteFile(mainRef, []byte("commit-2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !p.headChanged(headPath) {
			t.Fatal("missed loose ref update")
		}
		if reads[headPath] != 1 || reads[commonDirPath] != 0 || reads[mainRef] != 1 {
			t.Fatalf("ref-update reads = head:%d commondir:%d main:%d, want 1/0/1", reads[headPath], reads[commonDirPath], reads[mainRef])
		}

		clear(reads)
		if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !p.headChanged(headPath) {
			t.Fatal("missed HEAD switch")
		}
		if reads[headPath] != 1 || reads[commonDirPath] != 0 || reads[featureRef] != 1 {
			t.Fatalf("head-switch reads = head:%d commondir:%d feature:%d, want 1/0/1", reads[headPath], reads[commonDirPath], reads[featureRef])
		}

		if err := os.WriteFile(featureRef, []byte("commit-b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !p.headChanged(headPath) {
			t.Fatal("missed feature ref advance after HEAD switch")
		}
	})

	t.Run("regular-repo-caches-missing-commondir", func(t *testing.T) {
		gitDir := t.TempDir()
		headPath := filepath.Join(gitDir, "HEAD")
		commonDirPath := filepath.Join(gitDir, "commondir")
		mainRef := filepath.Join(gitDir, "refs", "heads", "main")
		featureRef := filepath.Join(gitDir, "refs", "heads", "feature")
		if err := os.MkdirAll(filepath.Dir(mainRef), 0o755); err != nil {
			t.Fatal(err)
		}
		for path, val := range map[string]string{
			headPath:   "ref: refs/heads/main\n",
			mainRef:    "commit-1\n",
			featureRef: "commit-a\n",
		} {
			if err := os.WriteFile(path, []byte(val), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		reads := map[string]int{}
		p := New()
		p.readFile = func(path string) ([]byte, error) {
			reads[path]++
			return os.ReadFile(path)
		}

		if p.headChanged(headPath) {
			t.Fatal("initial poll should prime state")
		}
		if reads[headPath] != 1 || reads[commonDirPath] != 1 {
			t.Fatalf("prime reads = head:%d commondir:%d, want 1/1", reads[headPath], reads[commonDirPath])
		}

		clear(reads)
		if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !p.headChanged(headPath) {
			t.Fatal("missed HEAD switch")
		}
		if reads[headPath] != 1 || reads[commonDirPath] != 0 {
			t.Fatalf("switch reads = head:%d commondir:%d, want 1/0", reads[headPath], reads[commonDirPath])
		}
	})
}
