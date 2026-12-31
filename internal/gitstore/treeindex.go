package gitstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"

	"github.com/cloudflare/artifact-fs/internal/auth"
	"github.com/cloudflare/artifact-fs/internal/model"
)

type treeNodeSpan struct {
	pathStart int
	pathEnd   int
	oidStart  int
	oidEnd    int
	isBlob    bool
}

func (s *Store) BuildTreeIndex(ctx context.Context, repo model.RepoConfig, headOID string) ([]model.BaseNode, error) {
	// -z: NUL-delimited output with raw paths (no C-quoting of non-ASCII names).
	nodes, blobOIDs, blobFirst, blobNext, dirCount, err := s.readTreeIndex(ctx, repo.ID, repo.GitDir, headOID)
	if err != nil {
		return nil, err
	}

	// Batch-resolve sizes using cat-file --batch-check. This reads from local
	// pack metadata and doesn't trigger network fetches on blobless clones.
	if err := s.batchResolveSizesFlat(ctx, repo, nodes, blobOIDs, blobFirst, blobNext); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		// Non-fatal: sizes remain "unknown" and reads will still work via
		// hydration. Log so operators can diagnose unexpected attr hydration.
		s.logger.Warn("batch size resolution failed, some file sizes will resolve on demand", "repo", repo.Name, "error", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return addImplicitDirs(repo.ID, nodes, dirCount), nil
}

func (s *Store) runTreeListing(ctx context.Context, gitDir string, headOID string, parse func(io.Reader) error) error {
	env, err := s.lazyFetchEnv()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "ls-tree", "-r", "-t", "-z", headOID)
	ConfigureCancelableCommand(cmd)
	// A treeless clone fetches missing trees here.
	configureCommandSession(cmd)
	cmd.Env = append(append(os.Environ(), "GIT_DIR="+gitDir), env...)
	// A lazy fetch's server shapes this stderr, and redaction's cost grows
	// faster than its length.
	errBuf := &boundedGitError{limit: maxGitErrorBytes}
	cmd.Stderr = errBuf
	var readErr error
	waitErr := s.runWithFiles(cmd, nil, func(r io.Reader) error {
		readErr = parse(r)
		return nil
	})
	if errors.Is(waitErr, errStoreClosed) {
		return waitErr
	}
	if waitErr != nil {
		msg := auth.RedactString(strings.TrimSpace(errBuf.String()))
		if msg == "" {
			msg = auth.RedactString(waitErr.Error())
		}
		if contextErr := ctx.Err(); contextErr != nil {
			if isCancellationSignal(msg) {
				return contextErr
			}
			return errors.Join(errors.New(msg), contextErr)
		}
		return errors.New(msg)
	}
	return readErr
}

func (s *Store) readTreeIndex(ctx context.Context, repoID model.RepoID, gitDir string, headOID string) ([]model.BaseNode, []string, map[string]int, []int, int, error) {
	var (
		nodes     []model.BaseNode
		blobOIDs  []string
		blobFirst map[string]int
		blobNext  []int
		dirCount  int
	)
	err := s.runTreeListing(ctx, gitDir, headOID, func(r io.Reader) error {
		var parseErr error
		nodes, blobOIDs, blobFirst, blobNext, dirCount, parseErr = parseTreeListing(ctx, repoID, r)
		return parseErr
	})
	if err != nil {
		return nil, nil, nil, nil, 0, err
	}
	return nodes, blobOIDs, blobFirst, blobNext, dirCount, nil
}

func (s *Store) streamTreeRecords(ctx context.Context, gitDir string, headOID string, fn func(string)) error {
	return s.runTreeListing(ctx, gitDir, headOID, func(r io.Reader) error {
		return readNullDelimited(ctx, r, fn)
	})
}

// readNullDelimited passes fn each NUL-terminated record of r. It stops once
// ctx ends, so a stop does not parse a large listing to its end.
func readNullDelimited(ctx context.Context, r io.Reader, fn func(string)) error {
	reader := bufio.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := reader.ReadString('\x00')
		if err == nil && record != "" {
			record = strings.TrimSuffix(record, "\x00")
			if record != "" {
				fn(record)
			}
		}
		if errors.Is(err, io.EOF) {
			if record != "" {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func readAllSized(r io.Reader) ([]byte, error) {
	type sizedReader interface {
		Size() int64
	}
	if sr, ok := r.(sizedReader); ok {
		if n := sr.Size(); n >= 0 && n <= math.MaxInt {
			buf := make([]byte, n)
			read, err := io.ReadFull(r, buf)
			if err == nil {
				return buf, nil
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return buf[:read], nil
			}
			return nil, err
		}
	}
	return io.ReadAll(r)
}

// parseTreeListing parses NUL-delimited ls-tree -r -t -z records from r and
// packs every node's Path and ObjectOID into one backing string so the raw
// ls-tree buffer is not retained. It stops once ctx ends and rejects a
// non-empty trailing record without a NUL terminator.
func parseTreeListing(ctx context.Context, repoID model.RepoID, r io.Reader) ([]model.BaseNode, []string, map[string]int, []int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, 0, err
	}
	raw, err := readAllSized(r)
	if err != nil {
		return nil, nil, nil, nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, 0, err
	}
	if len(raw) == 0 {
		return []model.BaseNode{rootNode(repoID)}, nil, nil, nil, 1, nil
	}
	if raw[len(raw)-1] != 0 {
		return nil, nil, nil, nil, 0, io.ErrUnexpectedEOF
	}

	recordCount := bytes.Count(raw, []byte{0})
	nodes := make([]model.BaseNode, 1, recordCount+1)
	nodes[0] = rootNode(repoID)
	spans := make([]treeNodeSpan, 0, recordCount)
	var arena strings.Builder
	if capHint := len(raw) - recordCount*12; capHint > 0 {
		arena.Grow(capHint)
	} else {
		arena.Grow(len(raw))
	}

	blobCount := 0
	dirCount := 1
	pos := 0
	for i := 0; pos < len(raw); i++ {
		if i&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, nil, 0, err
			}
		}
		end := bytes.IndexByte(raw[pos:], 0)
		if end < 0 {
			return nil, nil, nil, nil, 0, io.ErrUnexpectedEOF
		}
		rec := raw[pos : pos+end]
		pos += end + 1
		if len(rec) == 0 {
			continue
		}
		n, oidBytes, pathBytes, isBlob, ok := parseTreeRecordBytes(repoID, rec)
		if !ok {
			return nil, nil, nil, nil, 0, fmt.Errorf("invalid ls-tree record %q", rec)
		}
		pathStart := arena.Len()
		arena.Write(pathBytes)
		pathEnd := arena.Len()
		oidStart := arena.Len()
		arena.Write(oidBytes)
		oidEnd := arena.Len()
		nodes = append(nodes, n)
		spans = append(spans, treeNodeSpan{
			pathStart: pathStart,
			pathEnd:   pathEnd,
			oidStart:  oidStart,
			oidEnd:    oidEnd,
			isBlob:    isBlob,
		})
		if isBlob && len(oidBytes) > 0 {
			blobCount++
		}
		if n.Type == "dir" {
			dirCount++
		}
	}

	packed := arena.String()
	var (
		blobOIDs  []string
		blobFirst map[string]int
		blobNext  []int
	)
	if blobCount > 0 {
		blobOIDs = make([]string, 0, blobCount)
		blobFirst = make(map[string]int, blobCount)
		blobNext = make([]int, len(nodes))
	}
	for i, sp := range spans {
		idx := i + 1
		nodes[idx].Path = packed[sp.pathStart:sp.pathEnd]
		oid := packed[sp.oidStart:sp.oidEnd]
		nodes[idx].ObjectOID = oid
		if sp.isBlob && oid != "" {
			if prev, exists := blobFirst[oid]; exists {
				blobNext[idx] = prev + 1
				blobFirst[oid] = idx
			} else {
				blobFirst[oid] = idx
				blobOIDs = append(blobOIDs, oid)
			}
		}
	}
	return nodes, blobOIDs, blobFirst, blobNext, dirCount, nil
}

func parseTreeRecordBytes(repoID model.RepoID, rec []byte) (model.BaseNode, []byte, []byte, bool, bool) {
	header, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
	if !ok {
		return model.BaseNode{}, nil, nil, false, false
	}
	modeBytes, rest, ok := nextFieldBytes(header)
	if !ok {
		return model.BaseNode{}, nil, nil, false, false
	}
	typBytes, rest, ok := nextFieldBytes(rest)
	if !ok {
		return model.BaseNode{}, nil, nil, false, false
	}
	oidBytes, _, ok := nextFieldBytes(rest)
	if !ok {
		return model.BaseNode{}, nil, nil, false, false
	}
	mode, ok := parseOctalUint32(modeBytes)
	if !ok {
		return model.BaseNode{}, nil, nil, false, false
	}
	if string(typBytes) == "commit" {
		if mode != 0o160000 {
			return model.BaseNode{}, nil, nil, false, false
		}
		// A gitlink needs a directory placeholder or Git reports the tracked
		// submodule as deleted. ArtifactFS does not initialize its contents.
		return model.BaseNode{
			RepoID:    repoID,
			Type:      "dir",
			Mode:      mode,
			SizeState: "known",
			SizeBytes: 0,
		}, oidBytes, pathBytes, false, true
	}
	isBlob := string(typBytes) == "blob"
	return model.BaseNode{
		RepoID:    repoID,
		Type:      normalizeGitTypeBytes(typBytes, mode),
		Mode:      mode,
		SizeState: "unknown",
		SizeBytes: 0,
	}, oidBytes, pathBytes, isBlob, true
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func nextFieldBytes(b []byte) (field, rest []byte, ok bool) {
	i := 0
	for i < len(b) && isASCIIWhitespace(b[i]) {
		i++
	}
	if i == len(b) {
		return nil, nil, false
	}
	start := i
	for i < len(b) && !isASCIIWhitespace(b[i]) {
		i++
	}
	return b[start:i], b[i:], true
}

func parseOctalUint32(b []byte) (uint32, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '7' {
			return 0, false
		}
		v = v*8 + uint64(c-'0')
		if v > math.MaxUint32 {
			return 0, false
		}
	}
	return uint32(v), true
}

func parseDecimalInt64(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (math.MaxInt64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return int64(v), true
}

func (s *Store) batchResolveSizes(ctx context.Context, repo model.RepoConfig, nodes []model.BaseNode, oids []string, index map[string][]int) error {
	blobFirst := make(map[string]int, len(index))
	blobNext := make([]int, len(nodes))
	for oid, idxs := range index {
		for _, idx := range idxs {
			if prev, exists := blobFirst[oid]; exists {
				blobNext[idx] = prev + 1
			}
			blobFirst[oid] = idx
		}
	}
	return s.batchResolveSizesFlat(ctx, repo, nodes, oids, blobFirst, blobNext)
}

func (s *Store) batchResolveSizesFlat(ctx context.Context, repo model.RepoConfig, nodes []model.BaseNode, oids []string, blobFirst map[string]int, blobNext []int) error {
	if len(oids) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch-check", "--buffer")
	ConfigureCancelableCommand(cmd)
	// GIT_NO_LAZY_FETCH prevents batch-check from fetching blob metadata from
	// the promisor remote on blobless clones. Without it, every blob OID
	// triggers a network round-trip, turning a millisecond operation into
	// minutes. Blobs reported as "missing" keep SizeState="unknown" and get
	// their size resolved during hydration.
	cmd.Env = append(os.Environ(), "GIT_DIR="+repo.GitDir, "GIT_NO_LAZY_FETCH=1")
	errBuf := &bytes.Buffer{}
	cmd.Stderr = errBuf
	totalLen := 0
	for _, oid := range oids {
		totalLen += len(oid) + 1
	}
	input := make([]byte, 0, totalLen)
	for _, oid := range oids {
		input = append(input, oid...)
		input = append(input, '\n')
	}
	var scanErr error
	waitErr := s.runWithFiles(cmd, input, func(r io.Reader) error {
		// Output format: "<oid> <type> <size>" or "<oid> missing". It stops
		// once ctx ends, so a stop does not parse every line.
		scan := bufio.NewScanner(r)
		for scan.Scan() {
			if scanErr = ctx.Err(); scanErr != nil {
				return nil
			}
			applyBatchCheckLineBytes(nodes, blobFirst, blobNext, scan.Bytes())
		}
		scanErr = scan.Err()
		return nil
	})
	if contextErr := ctx.Err(); contextErr != nil {
		return errors.Join(contextErr, scanErr)
	}
	if scanErr != nil {
		return scanErr
	}
	if errors.Is(waitErr, errStoreClosed) {
		return waitErr
	}
	if waitErr != nil {
		msg := auth.RedactString(strings.TrimSpace(errBuf.String()))
		if msg == "" {
			msg = auth.RedactString(waitErr.Error())
		}
		return errors.New(msg)
	}
	return nil
}

func applyBatchCheckLineBytes(nodes []model.BaseNode, blobFirst map[string]int, blobNext []int, line []byte) {
	oidBytes, rest, ok := nextFieldBytes(line)
	if !ok {
		return
	}
	_, rest, ok = nextFieldBytes(rest)
	if !ok {
		return
	}
	sizeBytes, _, ok := nextFieldBytes(rest)
	if !ok {
		return
	}
	sz, ok := parseDecimalInt64(sizeBytes)
	if !ok {
		return
	}
	idx, ok := blobFirst[string(oidBytes)]
	if !ok {
		return
	}
	for {
		nodes[idx].SizeBytes = sz
		nodes[idx].SizeState = "known"
		next := blobNext[idx]
		if next == 0 {
			break
		}
		idx = next - 1
	}
}

func rootNode(repoID model.RepoID) model.BaseNode {
	return model.BaseNode{
		RepoID:    repoID,
		Path:      ".",
		Type:      "dir",
		Mode:      0o755,
		ObjectOID: "",
		SizeState: "known",
	}
}

func normalizeGitTypeBytes(t []byte, mode uint32) string {
	// Symlinks are reported as type "blob" with mode 120000
	if mode&0o170000 == 0o120000 {
		return "symlink"
	}
	switch string(t) {
	case "blob":
		return "file"
	case "tree":
		return "dir"
	default:
		return "file"
	}
}

func addImplicitDirs(repoID model.RepoID, nodes []model.BaseNode, dirCount int) []model.BaseNode {
	seen := make(map[string]struct{}, dirCount+1)
	seen["."] = struct{}{}
	for i := range nodes {
		if nodes[i].Type == "dir" {
			seen[nodes[i].Path] = struct{}{}
		}
	}
	n := len(nodes)
	for i := range n {
		d := parentGitDir(nodes[i].Path)
		for d != "." && d != "/" {
			if _, ok := seen[d]; ok {
				break
			}
			seen[d] = struct{}{}
			nodes = append(nodes, model.BaseNode{
				RepoID:    repoID,
				Path:      d,
				Type:      "dir",
				Mode:      0o755,
				SizeState: "known",
			})
			d = parentGitDir(d)
		}
	}
	return nodes
}

func parentGitDir(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "."
	}
	if i == 0 {
		return "/"
	}
	return p[:i]
}
