package watcher

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Poller struct {
	// mu serializes polls and Rebase.
	mu              sync.Mutex
	prev            map[string]string
	firstSeenChange map[string]struct{}
	headCache       map[string]cachedHead
	commonDirCache  map[string]string
	readFile        func(string) ([]byte, error)
}

type cachedHead struct {
	raw []byte
	ref headReference
	ok  bool
}

func New() *Poller {
	return &Poller{
		prev:            map[string]string{},
		firstSeenChange: map[string]struct{}{},
		headCache:       map[string]cachedHead{},
		commonDirCache:  map[string]string{},
		readFile:        os.ReadFile,
	}
}

// Watch polls gitDir's HEAD and the ref it names on each tick, and calls fn
// when either changed since the last poll or Rebase.
func (p *Poller) Watch(ctx context.Context, gitDir string, ticks <-chan time.Time, fn func()) {
	headPath := filepath.Join(gitDir, "HEAD")
	// Prime first, then reconcile. A change during reconciliation is observed by
	// the next poll instead of falling into the startup baseline window.
	p.Rebase(gitDir)
	fn()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			p.mu.Lock()
			changed := p.headChanged(headPath)
			p.mu.Unlock()
			if changed {
				fn()
			}
		}
	}
}

// Rebase makes gitDir's HEAD and the ref it names, as they are now, the state
// the next poll compares with.
func (p *Poller) Rebase(gitDir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.headChanged(filepath.Join(gitDir, "HEAD"))
}

func (p *Poller) read(path string) ([]byte, error) {
	if p.readFile != nil {
		return p.readFile(path)
	}
	return os.ReadFile(path)
}

func (p *Poller) headChanged(headPath string) bool {
	data, err := p.read(headPath)
	if err != nil {
		return false
	}
	cached, seen := p.headCache[headPath]
	if seen && bytes.Equal(data, cached.raw) {
		return cached.ok && p.currentRefChanged(cached.ref)
	}
	ref, ok := p.parseHeadRef(headPath, data)
	p.headCache[headPath] = cachedHead{raw: data, ref: ref, ok: ok}
	if seen {
		if ok {
			_ = p.currentRefChanged(ref)
		}
		return true
	}
	return ok && p.currentRefChanged(ref)
}

type headReference struct {
	path       string
	name       string
	nameBytes  []byte
	packedPath string
}

func (p *Poller) currentRefChanged(ref headReference) bool {
	data, err := p.read(ref.path)
	var valueBytes []byte
	found := err == nil
	if found {
		valueBytes = bytes.TrimSpace(data)
	} else if !os.IsNotExist(err) {
		return false
	} else {
		packed, err := p.read(ref.packedPath)
		if err != nil && !os.IsNotExist(err) {
			return false
		}
		for line := range bytes.SplitSeq(packed, []byte{'\n'}) {
			if !bytes.Contains(line, ref.nameBytes) {
				continue
			}
			fields := strings.Fields(string(line))
			if len(fields) == 2 && fields[1] == ref.name {
				valueBytes, found = []byte(fields[0]), true
				break
			}
		}
	}
	if !found {
		_, hadValue := p.prev[ref.path]
		delete(p.prev, ref.path)
		p.firstSeenChange[ref.path] = struct{}{}
		return hadValue
	}
	previous, seen := p.prev[ref.path]
	if seen && string(valueBytes) == previous {
		delete(p.firstSeenChange, ref.path)
		return false
	}
	p.prev[ref.path] = string(valueBytes)
	_, changeOnFirstSeen := p.firstSeenChange[ref.path]
	delete(p.firstSeenChange, ref.path)
	return seen || changeOnFirstSeen
}

func (p *Poller) parseHeadRef(headPath string, data []byte) (headReference, bool) {
	line := strings.TrimSpace(string(data))
	ref, ok := strings.CutPrefix(line, "ref: ")
	if !ok {
		return headReference{}, false
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return headReference{}, false
	}
	gitDir := filepath.Dir(headPath)
	// Git keeps these namespaces private; ordinary branch refs and packed-refs
	// live in the common directory of a linked worktree.
	if !strings.HasPrefix(ref, "refs/bisect/") && !strings.HasPrefix(ref, "refs/worktree/") && !strings.HasPrefix(ref, "refs/rewritten/") {
		gitDir = p.resolveCommonDir(gitDir)
	}
	return headReference{
		path:       filepath.Join(gitDir, filepath.FromSlash(ref)),
		name:       ref,
		nameBytes:  []byte(ref),
		packedPath: filepath.Join(gitDir, "packed-refs"),
	}, true
}

func (p *Poller) resolveCommonDir(gitDir string) string {
	if cached, ok := p.commonDirCache[gitDir]; ok {
		return cached
	}
	common, err := p.read(filepath.Join(gitDir, "commondir"))
	if err != nil {
		if os.IsNotExist(err) {
			p.commonDirCache[gitDir] = gitDir
		}
		return gitDir
	}
	commonDir := strings.TrimSpace(string(common))
	resolved := commonDir
	if !filepath.IsAbs(commonDir) {
		resolved = filepath.Join(gitDir, commonDir)
	}
	p.commonDirCache[gitDir] = resolved
	return resolved
}
