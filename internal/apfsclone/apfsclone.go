// Package apfsclone makes a Git worktree whose files are APFS clones of a base
// worktree's files.
//
// Add runs git worktree add --no-checkout, resolves the new worktree's HEAD
// once and fills the index with that commit, then writes the files:
//
//   - A tracked path is cloned from the base when it is a regular file (mode
//     100644 or 100755), the base's HEAD has the same mode and blob there, and
//     git status in the base does not list it.
//   - checkout-index writes every other entry (changed blob, file modified in
//     the base, symlink, gitlink) and every failed clone. It writes each
//     .gitattributes first and never clones one, because it reads the work
//     tree's .gitattributes while it writes the other paths.
//   - Each clone must be a regular file with its entry's executable bit. A
//     clone that is not is rewritten from Git. diff-files ignores the
//     executable bit under core.fileMode=false, which a plain checkout still
//     writes.
//   - Add records each clone's stat data in the index, so Git trusts the clone
//     and never checks it byte for byte against its blob. The trust rests on
//     the base's git status: on its index's stat data, core.checkStat,
//     core.trustctime and its fsmonitor. Add records none for a clone
//     rewritten from Git, a clone whose size is not its blob's, a path that
//     the base's index marks assume-unchanged or skip-worktree, a path that
//     the base's attributes convert, or a clone whose mtime is not older than
//     the second in which Add read the base's HEAD. It records none at all
//     when the base's HEAD moved before Add registered the worktree.
//   - update-index --refresh then hashes every other file, because read-tree
//     records no stat data, and every entry that Git treats as racily clean.
//     A file that does not match its blob is rewritten from Git, and
//     diff-files must then be empty. Refresh hashes through Git's clean
//     filter, which compares raw bytes only because Add refuses every
//     checkout that converts files.
//
// Before it creates anything, Add refuses a checkout that converts files: Git
// would then write other bytes than the blobs', so a clone could not be
// checked against its blob. No path of the commit may have a filter, ident,
// working-tree-encoding, eol or crlf attribute, or a text attribute other than
// -text, which turns end-of-line conversion off. check-attr --cached reads
// them from the commit's index, $GIT_DIR/info/attributes and the global and
// system attributes files. It does not read an attribute source that a
// checkout reads instead of the index, so GIT_ATTR_SOURCE and attr.tree must
// be unset. core.autocrlf must not be true or input. No config may hold a
// conditional include, which can configure the new worktree unlike the base.
//
// Clones keep the base files' mtimes, unlike a plain checkout. A file
// rewritten in full (an atomic save, git checkout, a branch switch) becomes a
// private copy and stays one.
package apfsclone

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cloudflare/artifact-fs/internal/auth"
	"github.com/cloudflare/artifact-fs/internal/gitstore"
)

// RegistrationLock is the file in the common git dir that Add flocks from git
// worktree add through read-tree, so concurrent Adds register one at a time.
// Stock Git can fail a registration that overlaps another one. A plain git
// worktree add takes no part in the lock. Keep the name: other tools that
// make apfsclone worktrees take the same lock.
const RegistrationLock = "apfsclone-registration.lock"

// A Clonefile clones the file src to dst, which must not exist, as
// clonefile(2) with CLONE_NOFOLLOW does: a symlink at src is cloned as a
// symlink.
type Clonefile func(src, dst string) error

// Options are Add's arguments.
type Options struct {
	// Base is the top directory of the worktree whose files Add clones.
	Base string
	// Path is the new worktree's path.
	Path string
	// Commit is the commit-ish the new worktree checks out.
	Commit string
	// AddArgs are the options of git worktree add, such as -b <branch> or
	// --track, which Add passes before Path.
	AddArgs []string
	// Clone clones one file. nil uses clonefile(2), which only macOS has.
	// Add may invoke Clone concurrently from multiple goroutines.
	Clone Clonefile
	// Stdout and Stderr receive the output of git worktree add.
	Stdout, Stderr io.Writer

	// beforeRegister, afterRegister, afterRewrite and now are test hooks that
	// production code leaves nil. beforeRegister runs after Add's checks,
	// before git worktree add. afterRegister runs once the new worktree's
	// index is filled. afterRewrite runs after Add rewrites from Git the files
	// that differ from the index, with their paths. now returns, in place of
	// time.Now, when Add's git status in the base starts.
	beforeRegister func()
	afterRegister  func()
	afterRewrite   func(paths []string)
	now            func() time.Time
}

// Result describes a worktree that Add made.
type Result struct {
	// Head is the commit in the worktree's index, which PostCheckout takes.
	Head string
	// Cloned counts the files that are clones of the base's files.
	Cloned int
	// Written counts the entries that Git wrote.
	Written int
}

// An IncompleteError is a failure after git worktree add registered the
// worktree, which then exists but is incomplete.
type IncompleteError struct {
	Path string
	Err  error
}

func (e *IncompleteError) Error() string {
	return fmt.Sprintf("apfsclone could not fill %s: %v. The worktree is incomplete", e.Path, e.Err)
}

func (e *IncompleteError) Unwrap() error { return e.Err }

// entry is a tree entry's mode and object ID.
type entry struct{ mode, oid string }

// tree is a commit's tree entries, by path, and their paths in ls-tree order.
type tree struct {
	entries map[string]entry
	paths   []string
}

// Add makes the worktree o.Path from o.Base, as git worktree add with o.AddArgs
// and o.Commit does, with the base's files cloned where Add can show they
// match. Before it creates anything, it refuses a commit-ish that names no
// commit, a checkout that converts files, and a base and a worktree parent
// that are not on one APFS volume. When the new worktree's HEAD is another
// commit than the one Add checked, it checks that commit's attributes too.
// Add does not run the post-checkout hook, which git worktree add runs once
// the worktree is filled. Run it with PostCheckout.
func Add(ctx context.Context, o Options) (Result, error) {
	clone := o.Clone
	if clone == nil {
		clone = clonefile
	}
	base, err := filepath.Abs(o.Base)
	if err != nil {
		return Result{}, err
	}
	dest, err := filepath.Abs(o.Path)
	if err != nil {
		return Result{}, err
	}
	refuse := func(err error) error {
		return fmt.Errorf("apfsclone cannot clone %s into %s: %w", base, dest, err)
	}
	// A file that changes in the base once Add reads the base's HEAD has an
	// mtime in this second or later.
	checked := time.Now()
	if o.now != nil {
		checked = o.now()
	}
	var (
		commonDir     string
		baseCommit    string
		baseCommitErr error
		commit        string
		commitErr     error
	)
	var resolveWG sync.WaitGroup
	resolveWG.Go(func() {
		out, err := git(ctx, base, nil, "rev-parse", "--path-format=absolute", "--git-common-dir", "--verify", "HEAD^{commit}")
		if err != nil {
			baseCommitErr = err
			return
		}
		trimmed := strings.TrimSpace(string(out))
		lastNL := strings.LastIndexByte(trimmed, '\n')
		if lastNL < 0 {
			baseCommitErr = fmt.Errorf("git rev-parse printed %q", out)
			return
		}
		commonDir, baseCommit = trimmed[:lastNL], trimmed[lastNL+1:]
	})
	resolveWG.Go(func() {
		out, err := git(ctx, base, nil, "rev-parse", "--verify", "--quiet", o.Commit+"^{commit}")
		if err != nil {
			commitErr = fmt.Errorf("%s names no commit", o.Commit)
			return
		}
		commit = strings.TrimSpace(string(out))
	})
	resolveWG.Wait()
	if baseCommitErr != nil {
		return Result{}, refuse(baseCommitErr)
	}
	if commitErr != nil {
		return Result{}, refuse(commitErr)
	}

	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	var (
		failOnce     sync.Once
		preflightErr error
		baseHead     tree
		dirty        map[string]bool
		untrusted    map[string]bool
		commitTree   tree
	)
	fail := func(err error) {
		failOnce.Do(func() {
			preflightErr = err
			subCancel()
		})
	}
	var checkWG sync.WaitGroup
	checkWG.Go(func() {
		var err error
		if baseHead, err = treeEntries(subCtx, base, baseCommit); err != nil {
			fail(err)
		}
	})
	checkWG.Go(func() {
		var err error
		if dirty, err = dirtyPaths(subCtx, base); err != nil {
			fail(err)
		}
	})
	checkWG.Go(func() {
		var err error
		if untrusted, err = untrustedPaths(subCtx, base); err != nil {
			fail(err)
		}
	})
	checkWG.Go(func() {
		if err := refuseConvertingAttributes(subCtx, base, commit); err != nil {
			fail(err)
		}
	})
	checkWG.Go(func() {
		if err := refuseConvertingConfig(subCtx, base); err != nil {
			fail(err)
		}
	})
	if commit != baseCommit {
		checkWG.Go(func() {
			var err error
			if commitTree, err = treeEntries(subCtx, base, commit); err != nil {
				fail(err)
			}
		})
	}
	checkWG.Wait()
	if preflightErr != nil {
		return Result{}, refuse(preflightErr)
	}
	if commit == baseCommit {
		commitTree = baseHead
	}
	if err := preflight(clone, base, dest, baseHead); err != nil {
		return Result{}, refuse(err)
	}

	if o.beforeRegister != nil {
		o.beforeRegister()
	}
	// A commit, checkout or reset in the base that lands between the HEAD read
	// and git status makes status compare with another tree than baseHead.
	moved, err := resolveCommit(ctx, base, "HEAD")
	if err != nil {
		return Result{}, refuse(err)
	}
	// head is the commit in the new worktree's index. Add checks, fills and
	// reports it, never HEAD again, so another process that moves the new
	// branch cannot pair one commit's checks with another commit's index.
	reg, err := register(ctx, o, base, dest, filepath.Join(commonDir, RegistrationLock))
	if err != nil {
		return Result{}, err
	}
	if o.afterRegister != nil {
		o.afterRegister()
	}
	// A fetch can move o.Commit after the check.
	if reg.head != commit {
		if err := refuseConvertingAttributes(ctx, dest, reg.head); err != nil {
			return Result{}, &IncompleteError{dest, err}
		}
	}
	var knownTarget *tree
	switch reg.head {
	case baseCommit:
		knownTarget = &baseHead
	case commit:
		knownTarget = &commitTree
	}
	result, err := populate(ctx, clone, base, dest, reg, knownTarget, baseState{baseHead, dirty, untrusted, checked, moved == baseCommit}, o.afterRewrite)
	if err != nil {
		return Result{}, &IncompleteError{dest, err}
	}
	result.Head = reg.head
	return result, nil
}

// PostCheckout runs the post-checkout hook of the worktree at path, which Add
// filled with head, with the arguments git worktree add passes it. It runs
// the hook through git hook run, which also runs the hooks that config
// defines. Unlike git worktree add, which unsets GIT_DIR and GIT_WORK_TREE for
// its hook, git hook run exports GIT_DIR, the new worktree's git dir. The
// hook runs in this process's group, as git worktree add runs it, so it can
// read the terminal. A background group would stop it at the first read.
func PostCheckout(ctx context.Context, path, head string, stdout, stderr io.Writer) error {
	hook := exec.CommandContext(ctx, "git", "-C", path, "hook", "run", "--ignore-missing", "post-checkout", "--",
		strings.Repeat("0", len(head)), head, "1")
	hook.Cancel = func() error { return hook.Process.Signal(syscall.SIGTERM) }
	hook.WaitDelay = gitstore.GitCommandWaitDelay
	hook.Stdout, hook.Stderr = stdout, stderr
	if err := gitstore.RunWithFiles(hook, "", nil, nil); err != nil {
		return fmt.Errorf("the post-checkout hook in %s failed: %w", path, err)
	}
	return nil
}

// Register registers the worktree o.Path from o.Base as git worktree add
// --no-checkout with o.AddArgs and o.Commit does, and reads the commit it
// checks out into its index, holding the registration lock, as Add does. It
// clones and writes no file. It returns that commit. A failure after git
// worktree add returns an IncompleteError.
func Register(ctx context.Context, o Options) (string, error) {
	base, err := filepath.Abs(o.Base)
	if err != nil {
		return "", err
	}
	dest, err := filepath.Abs(o.Path)
	if err != nil {
		return "", err
	}
	out, err := git(ctx, base, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	reg, err := register(ctx, o, base, dest, filepath.Join(strings.TrimSpace(string(out)), RegistrationLock))
	return reg.head, err
}

// registered holds what register reads from the new worktree right after git
// worktree add --no-checkout.
type registered struct {
	head         string
	indexPath    string
	objectFormat string
}

// register runs git worktree add --no-checkout, resolves the new worktree's
// HEAD and reads that commit into its index, holding the flock on lockPath.
// It returns the commit and index metadata. A failure after git worktree add
// returns an IncompleteError.
func register(ctx context.Context, o Options, base, dest, lockPath string) (registered, error) {
	unlock, err := lockFile(ctx, lockPath)
	if err != nil {
		return registered{}, fmt.Errorf("apfsclone cannot clone %s into %s: %w", base, dest, err)
	}
	defer unlock()
	args := append([]string{"-C", base, "worktree", "add", "--no-checkout"}, o.AddArgs...)
	err = gitWrite(ctx, func(ctx context.Context) error {
		add := exec.CommandContext(ctx, "git", append(args, dest, o.Commit)...)
		configureGit(add)
		add.Stdout, add.Stderr = o.Stdout, o.Stderr
		return gitstore.RunWithFiles(add, "", nil, nil)
	})
	if err != nil {
		return registered{}, fmt.Errorf("git worktree add %s: %w", dest, err)
	}
	out, err := git(ctx, dest, nil, "rev-parse", "--path-format=absolute", "--show-object-format", "--git-path", "index", "--verify", "HEAD^{commit}")
	if err != nil {
		return registered{}, &IncompleteError{dest, err}
	}
	format, rest, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !ok {
		return registered{}, &IncompleteError{dest, fmt.Errorf("git rev-parse printed %q", out)}
	}
	lastNL := strings.LastIndexByte(rest, '\n')
	if lastNL < 0 {
		return registered{}, &IncompleteError{dest, fmt.Errorf("git rev-parse printed %q", out)}
	}
	indexPath, head := rest[:lastNL], rest[lastNL+1:]
	err = gitWrite(ctx, func(ctx context.Context) error {
		_, err := git(ctx, dest, nil, "read-tree", head)
		return err
	})
	if err != nil {
		return registered{}, &IncompleteError{dest, err}
	}
	return registered{head: head, indexPath: indexPath, objectFormat: format}, nil
}

// writeGrace is how long a git that gitWrite runs keeps running once its
// context ends.
var writeGrace = gitstore.WriteGrace

// writeOutlived, when set, runs when the context of a git that gitWrite runs
// ends before the git returns. Production code leaves it nil.
var writeOutlived func()

// gitWrite runs run, which runs one git that writes the user's refs, config or
// index under gitstore.WriteContext. That git contacts no remote, or is a
// read-tree, which can lazily fetch missing trees as gitstore's
// runNetworkGitWrite can. The git starts only while ctx lives, and runs for at
// most writeGrace once ctx ends, so its stop finds the handler that removes
// its lock files installed.
func gitWrite(ctx context.Context, run func(context.Context) error) error {
	writeCtx, done, err := gitstore.WriteContext(ctx, writeGrace, writeOutlived)
	if err != nil {
		return err
	}
	defer done()
	return run(writeCtx)
}

// lockFile takes an exclusive flock on path, which it creates when missing.
// The returned func releases it with LOCK_UN, then closes the file: closing
// alone keeps the lock while a child that another goroutine forked holds a
// copy of the file, until it execs. A canceled ctx ends the wait.
func lockFile(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	acquired := make(chan error, 1)
	go func() {
		for {
			err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
			if !errors.Is(err, unix.EINTR) {
				acquired <- err
				return
			}
		}
	}()
	select {
	case err := <-acquired:
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("flock %s: %w", path, err)
		}
		return func() { unlockFile(f) }, nil
	case <-ctx.Done():
		// Release a flock that lands later.
		go func() {
			if <-acquired == nil {
				unlockFile(f)
			} else {
				f.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// unlockFile releases the flock f holds, then closes f.
func unlockFile(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	f.Close()
}

// preflight refuses a base and a parent of dest that are not on one volume,
// or whose filesystem cannot clone, before anything is created. It probes
// with a clone of the base's first regular file into dest's nearest existing
// ancestor.
func preflight(clone Clonefile, base, dest string, baseHead tree) error {
	parent := filepath.Dir(dest)
	for !exists(parent) {
		parent = filepath.Dir(parent)
	}
	var baseStat, parentStat unix.Stat_t
	if err := unix.Stat(base, &baseStat); err != nil {
		return &os.PathError{Op: "stat", Path: base, Err: err}
	}
	if err := unix.Stat(parent, &parentStat); err != nil {
		return &os.PathError{Op: "stat", Path: parent, Err: err}
	}
	if baseStat.Dev != parentStat.Dev {
		return fmt.Errorf("%s is on another volume than %s", parent, base)
	}
	source := ""
	for _, p := range baseHead.paths {
		if !regular(baseHead.entries[p].mode) {
			continue
		}
		candidate := filepath.Join(base, filepath.FromSlash(p))
		if fi, err := os.Lstat(candidate); err == nil && fi.Mode().IsRegular() {
			source = candidate
			break
		}
	}
	if source == "" {
		return nil
	}
	probe := filepath.Join(parent, ".apfsclone-probe-"+rand.Text())
	err := clone(source, probe)
	switch {
	case err == nil:
		return os.Remove(probe)
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP):
		return fmt.Errorf("the filesystem of %s does not support clones; it is not APFS", base)
	case errors.Is(err, unix.EXDEV):
		return fmt.Errorf("%s is on another volume than %s", parent, base)
	}
	return fmt.Errorf("cloning %s into %s failed: %w", source, parent, err)
}

// populate writes dest's files from reg.head, the commit in its index,
// cloning from base the paths that b shows to match. knownTarget, when not
// nil, is the already-read tree of reg.head. It records the stat data of each
// clone it trusts, and rewrites from Git each clone that does not match its
// entry. afterRewrite, when not nil, runs after that rewrite.
func populate(ctx context.Context, clone Clonefile, base, dest string, reg registered, knownTarget *tree, b baseState, afterRewrite func([]string)) (Result, error) {
	var target tree
	if knownTarget != nil {
		target = *knownTarget
	} else {
		var err error
		target, err = treeEntries(ctx, dest, reg.head)
		if err != nil {
			return Result{}, err
		}
	}
	var attributes, toClone, write []string
	for _, p := range target.paths {
		if path.Base(p) == ".gitattributes" {
			attributes = append(attributes, p)
			continue
		}
		e := target.entries[p]
		if be, ok := b.head.entries[p]; ok && regular(e.mode) && be == e && !b.dirty[p] {
			toClone = append(toClone, p)
		} else {
			write = append(write, p)
		}
	}

	var (
		sizesCancel context.CancelFunc
		sizesDone   chan struct{}
		rawSizes    map[string]int64
		sizesErr    error
	)
	if b.steady && len(toClone) > 0 {
		candidateOIDs := make(map[string]string, len(toClone))
		for _, p := range toClone {
			if !b.untrusted[p] {
				candidateOIDs[p] = target.entries[p].oid
			}
		}
		if len(candidateOIDs) > 0 {
			var sizesCtx context.Context
			sizesCtx, sizesCancel = context.WithCancel(ctx)
			sizesDone = make(chan struct{})
			defer func() {
				sizesCancel()
				<-sizesDone
			}()
			go func() {
				defer close(sizesDone)
				rawSizes, sizesErr = blobSizes(sizesCtx, dest, candidateOIDs)
			}()
		}
	}

	if err := checkoutIndex(ctx, dest, attributes); err != nil {
		return Result{}, err
	}

	made := map[string]bool{}
	for _, p := range toClone {
		if parent := path.Dir(p); parent != "." && !made[parent] {
			if err := os.MkdirAll(filepath.Join(dest, filepath.FromSlash(parent)), 0o777); err != nil {
				return Result{}, err
			}
			made[parent] = true
		}
	}
	cloneOK := make([]bool, len(toClone))
	parallelFor(len(toClone), func(i int) {
		p := toClone[i]
		rel := filepath.FromSlash(p)
		cloneOK[i] = clone(filepath.Join(base, rel), filepath.Join(dest, rel)) == nil
	})
	cloned := make([]string, 0, len(toClone))
	for i, p := range toClone {
		if cloneOK[i] {
			cloned = append(cloned, p)
		} else {
			write = append(write, p)
		}
	}
	if err := checkoutIndex(ctx, dest, write); err != nil {
		return Result{}, err
	}
	misshapen, err := misshapenClones(dest, target, cloned)
	if err != nil {
		return Result{}, err
	}
	if err := checkoutIndex(ctx, dest, misshapen); err != nil {
		return Result{}, err
	}
	rewritten := map[string]bool{}
	for _, p := range misshapen {
		rewritten[p] = true
	}
	if sizesDone != nil {
		<-sizesDone
		if sizesErr != nil {
			return Result{}, sizesErr
		}
	}
	sizes := map[string]int64{}
	if len(rawSizes) > 0 {
		for _, p := range cloned {
			if !rewritten[p] {
				if size, ok := rawSizes[p]; ok {
					sizes[p] = size
				}
			}
		}
	}
	if err := recordStatsAt(dest, reg.indexPath, reg.objectFormat, sizes, b.checked); err != nil {
		return Result{}, err
	}

	err = gitWrite(ctx, func(ctx context.Context) error {
		_, err := git(ctx, dest, nil, "update-index", "-q", "--refresh")
		return err
	})
	if err != nil {
		return Result{}, err
	}
	mismatched, err := diffFiles(ctx, dest)
	if err != nil {
		return Result{}, err
	}
	if len(mismatched) > 0 || afterRewrite != nil {
		if err := checkoutIndex(ctx, dest, mismatched); err != nil {
			return Result{}, err
		}
		if afterRewrite != nil {
			afterRewrite(mismatched)
		}
		if still, err := diffFiles(ctx, dest); err != nil {
			return Result{}, err
		} else if len(still) > 0 {
			return Result{}, errors.New("tracked files still differ from the index after rewriting them from Git")
		}
	}
	for _, p := range mismatched {
		rewritten[p] = true
	}
	kept := 0
	for _, p := range cloned {
		if !rewritten[p] {
			kept++
		}
	}
	return Result{Cloned: kept, Written: len(target.paths) - kept}, nil
}

// misshapenClones returns those of paths, clones in dest, that are not regular
// files with their entry's executable bit.
func misshapenClones(dest string, target tree, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	bad := make([]bool, len(paths))
	var (
		failed   atomic.Bool
		errMu    sync.Mutex
		firstErr error
		errIdx   = len(paths)
	)
	parallelFor(len(paths), func(i int) {
		if failed.Load() {
			return
		}
		p := paths[i]
		full := filepath.Join(dest, filepath.FromSlash(p))
		var st unix.Stat_t
		if err := unix.Lstat(full, &st); err != nil {
			failed.Store(true)
			errMu.Lock()
			if i < errIdx {
				errIdx = i
				firstErr = &os.PathError{Op: "lstat", Path: full, Err: err}
			}
			errMu.Unlock()
			return
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || (st.Mode&0o100 != 0) != (target.entries[p].mode == "100755") {
			bad[i] = true
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	var misshapen []string
	for i, isBad := range bad {
		if isBad {
			misshapen = append(misshapen, paths[i])
		}
	}
	return misshapen, nil
}

// parallelFor runs fn(i) for i in [0, n) across at most min(GOMAXPROCS, 8)
// goroutines.
func parallelFor(n int, fn func(i int)) {
	workers := min(runtime.GOMAXPROCS(0), 8, n)
	if workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
}

// convertingAttributes are the attributes that can make a checkout write
// other bytes than a blob's.
var convertingAttributes = map[string]bool{"filter": true, "ident": true, "working-tree-encoding": true, "text": true, "eol": true, "crlf": true}

// refuseConvertingAttributes refuses a commit with a path whose attributes
// convert it on checkout. It runs check-attr --cached on a temporary index of
// the commit, so it leaves repo's index alone. It accepts -text, which turns
// end-of-line conversion off. It needs lazy fetch: under GIT_NO_LAZY_FETCH,
// check-attr --cached skips a .gitattributes whose blob is missing.
func refuseConvertingAttributes(ctx context.Context, repo, commit string) error {
	scratch, err := os.MkdirTemp("", "apfsclone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(scratch, "index")}
	if _, err := gitWithEnv(ctx, repo, env, nil, "read-tree", commit); err != nil {
		return err
	}
	paths, err := gitWithEnv(ctx, repo, env, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	report, err := gitWithEnv(ctx, repo, env, paths, "check-attr", "--cached", "--all", "-z", "--stdin")
	if err != nil {
		return err
	}
	for p, attribute := range converting(report) {
		return fmt.Errorf("%s has the attribute %s, which converts it on checkout", p, attribute)
	}
	return nil
}

// converting yields each path in report, the output of git check-attr --all
// -z, that has an attribute that converts it on checkout, with the first
// such attribute as attribute=value. -text turns end-of-line conversion off,
// so it converts nothing.
func converting(report []byte) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		fields := strings.Split(string(report), "\x00")
		for i := 0; i+2 < len(fields); i += 3 {
			p, attribute, value := fields[i], fields[i+1], fields[i+2]
			if convertingAttributes[attribute] && (attribute != "text" || value != "unset") && !yield(p, attribute+"="+value) {
				return
			}
		}
	}
}

// refuseConvertingConfig refuses a config or an environment that makes a
// checkout in a new worktree of repo convert files that
// refuseConvertingAttributes does not show.
func refuseConvertingConfig(ctx context.Context, repo string) error {
	out, err := configRaw(ctx, repo, "--null", "--get-regexp", `^(core\.autocrlf|attr\.tree)$|^includeif\.`)
	if err != nil {
		return err
	}
	var (
		hasAutocrlf    bool
		autocrlfHasVal bool
		autocrlfVal    string
		attrTree       string
		firstInclude   string
	)
	for record := range bytes.SplitSeq(out, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		key, val, hasVal := strings.Cut(string(record), "\n")
		switch {
		case key == "core.autocrlf":
			hasAutocrlf = true
			autocrlfHasVal = hasVal
			autocrlfVal = val
		case key == "attr.tree":
			attrTree = strings.TrimSpace(val)
		case strings.HasPrefix(key, "includeif.") && firstInclude == "":
			firstInclude = key
		}
	}
	if hasAutocrlf {
		var autocrlf string
		if !autocrlfHasVal {
			autocrlf = "true"
		} else {
			switch strings.ToLower(autocrlfVal) {
			case "true", "yes", "on":
				autocrlf = "true"
			case "false", "no", "off", "", "0":
				autocrlf = "false"
			case "input":
				autocrlf = autocrlfVal
			default:
				autocrlf, err = config(ctx, repo, "--type=bool-or-str", "--get", "core.autocrlf")
				if err != nil {
					return err
				}
			}
		}
		if autocrlf == "true" || strings.EqualFold(autocrlf, "input") {
			return fmt.Errorf("the config sets core.autocrlf=%s, which converts line endings", autocrlf)
		}
	}
	if source := os.Getenv("GIT_ATTR_SOURCE"); source != "" {
		return fmt.Errorf("the environment sets GIT_ATTR_SOURCE=%s, which replaces the attributes a checkout reads", source)
	}
	if attrTree != "" {
		return fmt.Errorf("the config sets attr.tree=%s, which replaces the attributes a checkout reads", attrTree)
	}
	// A hasconfig:remote.*.url condition can name a URL with credentials.
	if firstInclude != "" {
		return fmt.Errorf("the config sets %s, a conditional include that can configure the new worktree unlike %s", auth.RedactString(firstInclude), repo)
	}
	return nil
}

// configRaw returns what git config with args prints in repo, or nil when no
// key matches.
func configRaw(ctx context.Context, repo string, args ...string) ([]byte, error) {
	out, err := git(ctx, repo, nil, append([]string{"config"}, args...)...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// config returns what git config with args prints in repo, trimmed, or ""
// when no key matches.
func config(ctx context.Context, repo string, args ...string) (string, error) {
	out, err := configRaw(ctx, repo, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func regular(mode string) bool { return mode == "100644" || mode == "100755" }

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// treeEntries reads the tree of commit in repo.
func treeEntries(ctx context.Context, repo, commit string) (tree, error) {
	out, err := git(ctx, repo, nil, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return tree{}, err
	}
	t := tree{entries: map[string]entry{}}
	for record := range bytes.SplitSeq(out, []byte{0}) {
		meta, p, ok := strings.Cut(string(record), "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return tree{}, fmt.Errorf("git ls-tree printed %q", record)
		}
		t.entries[p] = entry{mode: fields[0], oid: fields[2]}
		t.paths = append(t.paths, p)
	}
	return t, nil
}

// baseState is what Add read from the base before it registered the new
// worktree: the tree of the base's HEAD, the paths git status lists, the
// paths whose clones Add must not trust, when Add read HEAD, and whether
// HEAD stayed put through git status.
type baseState struct {
	head             tree
	dirty, untrusted map[string]bool
	checked          time.Time
	steady           bool
}

// untrustedPaths returns the paths of repo whose bytes can differ from their
// blobs although git status does not list them: the paths that repo's index
// marks assume-unchanged or skip-worktree, whose changes status skips, and
// the paths that repo's attributes convert, which status compares through
// the conversion.
func untrustedPaths(ctx context.Context, repo string) (map[string]bool, error) {
	out, err := git(ctx, repo, nil, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	untrusted := map[string]bool{}
	var paths []byte
	for record := range strings.SplitSeq(string(out), "\x00") {
		if len(record) < 2 {
			continue
		}
		if record[0] == 'S' || 'a' <= record[0] && record[0] <= 'z' {
			untrusted[record[2:]] = true
		}
		paths = append(append(paths, record[2:]...), 0)
	}
	// Without --cached, check-attr reads the work tree's .gitattributes, as
	// git status does.
	report, err := git(ctx, repo, paths, "check-attr", "--all", "-z", "--stdin")
	if err != nil {
		return nil, err
	}
	for p := range converting(report) {
		untrusted[p] = true
	}
	return untrusted, nil
}

// resolveCommit returns the commit that rev names in repo.
func resolveCommit(ctx context.Context, repo, rev string) (string, error) {
	out, err := git(ctx, repo, nil, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// blobSizes returns the size of each path's blob in oids, by path. It reads
// the sizes without lazy fetch, and leaves out a path whose blob is missing.
func blobSizes(ctx context.Context, repo string, oids map[string]string) (map[string]int64, error) {
	sizes := map[string]int64{}
	if len(oids) == 0 {
		return sizes, nil
	}
	seen := make(map[string]struct{}, len(oids))
	stdin := make([]byte, 0, len(oids)*41)
	for _, oid := range oids {
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		stdin = append(append(stdin, oid...), '\n')
	}
	out, err := gitWithEnv(ctx, repo, []string{"GIT_NO_LAZY_FETCH=1"}, stdin, "cat-file", "--batch-check", "--buffer")
	if err != nil {
		return nil, err
	}
	byOID := map[string]int64{}
	for line := range strings.SplitSeq(string(out), "\n") {
		// "<oid> <type> <size>", or "<oid> missing".
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git cat-file printed %q", line)
		}
		byOID[fields[0]] = size
	}
	for p, oid := range oids {
		if size, ok := byOID[oid]; ok {
			sizes[p] = size
		}
	}
	return sizes, nil
}

// dirtyPaths returns the tracked paths that git status in repo lists.
func dirtyPaths(ctx context.Context, repo string) (map[string]bool, error) {
	out, err := git(ctx, repo, nil, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(string(out), "\x00")
	dirty := map[string]bool{}
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if len(field) < 4 {
			continue
		}
		dirty[field[3:]] = true
		// A rename or copy is followed by its source path.
		if strings.ContainsAny(field[:2], "RC") && i+1 < len(fields) {
			i++
			dirty[fields[i]] = true
		}
	}
	return dirty, nil
}

func diffFiles(ctx context.Context, worktree string) ([]string, error) {
	out, err := git(ctx, worktree, nil, "diff-files", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// checkoutIndex writes paths from the index of worktree.
func checkoutIndex(ctx context.Context, worktree string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	_, err := git(ctx, worktree, []byte(strings.Join(paths, "\x00")+"\x00"), "checkout-index", "-u", "-f", "-z", "--stdin")
	return err
}

// configureGit makes cmd, a git that Add runs, stop as
// gitstore's commands stop, and start it in its own session with prompts off.
// A partial-clone base makes git fetch missing objects. Without a terminal, a
// prompt fails instead of stopping git.
func configureGit(cmd *exec.Cmd) {
	gitstore.ConfigureCancelableCommand(cmd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "SSH_ASKPASS=", "SSH_ASKPASS_REQUIRE=never")
}

// Git runs git -C dir with args as Add runs its git commands, and returns its
// stdout. Its error quotes git's stderr, bounded and redacted.
func Git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return git(ctx, dir, nil, args...)
}

// git runs git -C dir with args and stdin, and returns its stdout.
func git(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return gitWithEnv(ctx, dir, nil, stdin, args...)
}

// gitWithEnv runs git as git does, with env added to its environment.
func gitWithEnv(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	configureGit(cmd)
	cmd.Env = append(cmd.Env, env...)
	var out bytes.Buffer
	stderr := gitstore.NewBoundedStderr()
	cmd.Stdout, cmd.Stderr = &out, stderr
	if err := gitstore.RunWithFiles(cmd, "", stdin, nil); err != nil {
		name := args[0]
		if strings.HasPrefix(name, "-") && len(args) > 1 {
			name = args[1]
		}
		return nil, fmt.Errorf("git %s failed: %w: %s", name, err, auth.RedactString(strings.TrimSpace(stderr.String())))
	}
	return out.Bytes(), nil
}
