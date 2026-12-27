package custom

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultReadCap       = 1 << 20
	defaultListLimit     = 200
	maxListLimit         = 1000
	defaultMaxWalkEntry  = 50_000
	listCtxCheckInterval = 128
)

// ListFilesOptions controls jailed directory listing, filtering, recursion, and cursor pagination.
type ListFilesOptions struct {
	// Prefix is a relative subdirectory to list (when Recursive is false) or a path prefix (when Recursive is true).
	Prefix string
	// Query filters entries case-insensitively by whitespace-separated terms.
	Query string
	// Recursive walks subdirectories (bounded by a scan safety cap) instead of reading only one directory level.
	Recursive bool
	// Cursor is the next_cursor returned by a previous call.
	Cursor string
	// Limit bounds the number of returned entries (default 200, max 1000).
	Limit uint32
	// maxWalkEntries overrides the recursive scan safety cap in tests when > 0.
	maxWalkEntries int
}

// ListFilesResult holds one page of entries from a bundle or slot workspace directory.
type ListFilesResult struct {
	Root       string
	Files      []*v1.CustomRuntimeFile
	NextCursor string
	Total      uint32
	Truncated  bool
}

// ErrPathEscape is returned when a requested relative file path escapes its jail root.
var ErrPathEscape = errors.New("path escapes workspace root")

// ErrFileTooLarge is returned when a written file exceeds the configured upload cap.
var ErrFileTooLarge = errors.New("file exceeds size limit")

// resolveJailed resolves rel strictly beneath root, rejecting absolute paths, traversal,
// NUL bytes, and symlinks pointing outside root.
func resolveJailed(root, rel string) (string, string, error) {
	if strings.ContainsRune(rel, '\x00') {
		return "", "", fmt.Errorf("%w: invalid NUL byte", ErrPathEscape)
	}
	clean := filepath.Clean(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"))
	if clean == "." || clean == "" {
		return "", "", fmt.Errorf("%w: file path is required", ErrPathEscape)
	}
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	realRoot := absRoot
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		realRoot = resolved
	}
	target := filepath.Join(realRoot, clean)
	// Walk existing ancestor path to verify no symlink escapes realRoot.
	probe := target
	for {
		if resolved, err := filepath.EvalSymlinks(probe); err == nil {
			if !withinDir(realRoot, resolved) {
				return "", "", fmt.Errorf("%w: symlink points outside root", ErrPathEscape)
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe || !withinDir(realRoot, parent) {
			break
		}
		probe = parent
	}
	if !withinDir(realRoot, target) {
		return "", "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	return target, filepath.ToSlash(clean), nil
}

func withinDir(root, candidate string) bool {
	if candidate == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

func normalizeListPrefix(prefix string) (string, error) {
	if strings.ContainsRune(prefix, '\x00') {
		return "", fmt.Errorf("%w: invalid NUL byte", ErrPathEscape)
	}
	trimmed := strings.TrimSpace(strings.ReplaceAll(prefix, "\\", "/"))
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "/") || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, prefix)
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	clean := filepath.ToSlash(filepath.Clean(trimmed))
	if clean == "." {
		return "", nil
	}
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, prefix)
	}
	return clean, nil
}

func parseListCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: invalid cursor %q", ErrInvalid, cursor)
	}
	return n, nil
}

func matchesQueryTerms(candidate string, words []string) bool {
	if len(words) == 0 {
		return true
	}
	lower := strings.ToLower(candidate)
	for _, w := range words {
		if !strings.Contains(lower, w) {
			return false
		}
	}
	return true
}

func fileEntryProto(relPath string, fi fs.FileInfo, isDir bool) *v1.CustomRuntimeFile {
	var size uint64
	if !isDir {
		size = uint64(max(fi.Size(), 0))
	}
	return &v1.CustomRuntimeFile{
		Path:       relPath,
		SizeBytes:  size,
		Dir:        isDir,
		Executable: !isDir && fi.Mode().Perm()&0o111 != 0,
		ModifiedAt: timestamppb.New(fi.ModTime()),
	}
}

func listDirFiles(ctx context.Context, root string, opts ListFilesOptions) (ListFilesResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ListFilesResult{}, err
	}
	cleanPrefix, err := normalizeListPrefix(opts.Prefix)
	if err != nil {
		return ListFilesResult{}, err
	}
	start, err := parseListCursor(opts.Cursor)
	if err != nil {
		return ListFilesResult{}, err
	}
	limit := int(opts.Limit)
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	words := strings.Fields(strings.ToLower(strings.TrimSpace(opts.Query)))

	info, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		if !opts.Recursive && cleanPrefix != "" {
			return ListFilesResult{Root: root}, fs.ErrNotExist
		}
		return ListFilesResult{Root: root}, nil
	}
	if err != nil {
		return ListFilesResult{}, err
	}
	if !info.IsDir() {
		return ListFilesResult{Root: root}, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return ListFilesResult{}, err
	}
	realRoot := absRoot
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		realRoot = resolved
	}

	if opts.Recursive {
		return listDirFilesRecursive(ctx, root, realRoot, cleanPrefix, words, start, limit, opts.maxWalkEntries)
	}
	return listDirFilesShallow(ctx, root, realRoot, cleanPrefix, words, start, limit)
}

type shallowCandidate struct {
	entry    fs.DirEntry
	name     string
	lower    string
	relPath  string
	isDir    bool
	symlink  bool
	resolved string
}

// listDirFilesShallow reads one directory level via os.ReadDir, filters and paginates by name,
// and only stats the entries belonging to the returned page.
func listDirFilesShallow(ctx context.Context, root, realRoot, cleanPrefix string, words []string, start, limit int) (ListFilesResult, error) {
	targetDir := realRoot
	if cleanPrefix != "" {
		target, clean, err := resolveJailed(realRoot, cleanPrefix)
		if err != nil {
			return ListFilesResult{}, err
		}
		cleanPrefix = clean
		targetDir = target
		st, err := os.Stat(targetDir)
		if err != nil {
			return ListFilesResult{}, err
		}
		if !st.IsDir() {
			return ListFilesResult{}, fmt.Errorf("%w: %s is not a directory", ErrInvalid, cleanPrefix)
		}
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return ListFilesResult{}, err
	}

	candidates := make([]shallowCandidate, 0, min(len(entries), limit+64))
	for i, d := range entries {
		if i%listCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return ListFilesResult{}, err
			}
		}
		name := d.Name()
		if !matchesQueryTerms(name, words) {
			continue
		}
		relPath := name
		if cleanPrefix != "" {
			relPath = cleanPrefix + "/" + name
		}
		if d.Type()&os.ModeSymlink != 0 {
			full := filepath.Join(targetDir, name)
			resolved, err := filepath.EvalSymlinks(full)
			if err != nil || !withinDir(realRoot, resolved) {
				continue
			}
			st, err := os.Stat(resolved)
			if err != nil {
				continue
			}
			candidates = append(candidates, shallowCandidate{
				entry:    d,
				name:     name,
				lower:    strings.ToLower(name),
				relPath:  relPath,
				isDir:    st.IsDir(),
				symlink:  true,
				resolved: resolved,
			})
			continue
		}
		candidates = append(candidates, shallowCandidate{
			entry:   d,
			name:    name,
			lower:   strings.ToLower(name),
			relPath: relPath,
			isDir:   d.IsDir(),
		})
	}

	// Directories first, then alphabetical (case-insensitive with exact tie-break for stable pagination).
	slices.SortFunc(candidates, func(a, b shallowCandidate) int {
		if a.isDir != b.isDir {
			if a.isDir {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.lower, b.lower); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})

	total := uint32(len(candidates))
	startIdx := min(start, len(candidates))
	endIdx := min(startIdx+limit, len(candidates))
	nextCursor := ""
	if endIdx < len(candidates) {
		nextCursor = strconv.Itoa(endIdx)
	}

	out := make([]*v1.CustomRuntimeFile, 0, endIdx-startIdx)
	for i, c := range candidates[startIdx:endIdx] {
		if i%listCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return ListFilesResult{}, err
			}
		}
		var (
			fi  fs.FileInfo
			err error
		)
		if c.symlink {
			fi, err = os.Stat(c.resolved)
		} else {
			fi, err = c.entry.Info()
		}
		if err != nil {
			continue
		}
		out = append(out, fileEntryProto(c.relPath, fi, c.isDir))
	}

	return ListFilesResult{
		Root:       root,
		Files:      out,
		NextCursor: nextCursor,
		Total:      total,
	}, nil
}

// listDirFilesRecursive walks subdirectories with prefix pruning, lazy statting, context cancellation,
// streaming pagination cutoff, and a hard cap on visited filesystem entries.
func listDirFilesRecursive(ctx context.Context, root, realRoot, cleanPrefix string, words []string, start, limit, maxWalkOverride int) (ListFilesResult, error) {
	maxWalk := defaultMaxWalkEntry
	if maxWalkOverride > 0 {
		maxWalk = maxWalkOverride
	}

	walkRoot := realRoot
	prefixIsDir := false
	if cleanPrefix != "" {
		target, clean, err := resolveJailed(realRoot, cleanPrefix)
		if err != nil {
			return ListFilesResult{}, err
		}
		cleanPrefix = clean
		if st, statErr := os.Stat(target); statErr == nil {
			if st.IsDir() {
				walkRoot = target
				if resolved, err := filepath.EvalSymlinks(target); err == nil && withinDir(realRoot, resolved) {
					walkRoot = resolved
				}
				prefixIsDir = true
			} else {
				if !matchesQueryTerms(cleanPrefix, words) {
					return ListFilesResult{Root: root}, nil
				}
				if start > 0 {
					return ListFilesResult{Root: root, Total: 1}, nil
				}
				return ListFilesResult{
					Root:  root,
					Files: []*v1.CustomRuntimeFile{fileEntryProto(cleanPrefix, st, false)},
					Total: 1,
				}, nil
			}
		} else {
			parent := filepath.Dir(target)
			if withinDir(realRoot, parent) {
				if pst, perr := os.Stat(parent); perr == nil && pst.IsDir() {
					walkRoot = parent
					if resolved, err := filepath.EvalSymlinks(parent); err == nil && withinDir(realRoot, resolved) {
						walkRoot = resolved
					}
				} else {
					return ListFilesResult{Root: root}, nil
				}
			}
		}
	}

	out := make([]*v1.CustomRuntimeFile, 0, min(limit, 64))
	visited := 0
	matched := 0
	hasMore := false
	truncated := false

	err := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if path == realRoot || (prefixIsDir && path == walkRoot) {
			return nil
		}
		visited++
		if visited%listCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if visited > maxWalk {
			truncated = true
			return fs.SkipAll
		}

		var slash string
		if prefixIsDir {
			rel, err := filepath.Rel(walkRoot, path)
			if err != nil {
				return nil
			}
			slash = cleanPrefix + "/" + filepath.ToSlash(rel)
		} else {
			rel, err := filepath.Rel(realRoot, path)
			if err != nil {
				return nil
			}
			slash = filepath.ToSlash(rel)
		}

		if cleanPrefix != "" && !prefixIsDir {
			if !strings.HasPrefix(slash, cleanPrefix) {
				if d.IsDir() && !strings.HasPrefix(cleanPrefix, slash+"/") {
					return filepath.SkipDir
				}
				return nil
			}
		}

		if !matchesQueryTerms(slash, words) {
			return nil
		}

		isDir := d.IsDir()
		var fi fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || !withinDir(realRoot, resolved) {
				return nil
			}
			st, err := os.Stat(resolved)
			if err != nil {
				return nil
			}
			isDir = st.IsDir()
			fi = st
		}

		idx := matched
		matched++
		if idx < start {
			return nil
		}
		if len(out) >= limit {
			hasMore = true
			return fs.SkipAll
		}
		if fi == nil {
			var infoErr error
			fi, infoErr = d.Info()
			if infoErr != nil {
				matched--
				return nil
			}
		}
		out = append(out, fileEntryProto(slash, fi, isDir))
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return ListFilesResult{}, err
	}

	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(start + len(out))
	}
	var total uint32
	if !hasMore && !truncated {
		total = uint32(matched)
	}

	return ListFilesResult{
		Root:       root,
		Files:      out,
		NextCursor: nextCursor,
		Total:      total,
		Truncated:  truncated,
	}, nil
}

func readJailedFile(root, rel string, maxBytes uint64) (cleanPath string, data []byte, total uint64, truncated bool, execBit bool, err error) {
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	if fi.IsDir() {
		return "", nil, 0, false, false, fmt.Errorf("%s is a directory", clean)
	}
	f, err := os.Open(target)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	defer f.Close()
	capBytes := maxBytes
	if capBytes == 0 {
		capBytes = defaultReadCap
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(capBytes)+1))
	if err != nil {
		return "", nil, 0, false, false, err
	}
	if uint64(len(raw)) > capBytes {
		raw = raw[:capBytes]
		truncated = true
	}
	return clean, raw, uint64(max(fi.Size(), 0)), truncated, fi.Mode().Perm()&0o111 != 0, nil
}

func writeJailedFile(root, rel string, data []byte, executable bool, maxBytes uint64) (*v1.CustomRuntimeFile, error) {
	if maxBytes > 0 && uint64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", ErrFileTooLarge, len(data), maxBytes)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".nebu-write-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	return &v1.CustomRuntimeFile{
		Path:       clean,
		SizeBytes:  uint64(max(fi.Size(), 0)),
		Executable: executable,
		ModifiedAt: timestamppb.New(fi.ModTime()),
	}, nil
}

func deleteJailedFile(root, rel string) (string, error) {
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(target); err != nil {
		return "", err
	}
	return clean, nil
}
