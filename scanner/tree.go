package scanner

import (
	"context"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// DirNode represents a directory in the scanned in-memory tree.
// Full paths are derived on demand via Parent + Name to minimize RAM footprint.
type DirNode struct {
	Parent     *DirNode
	Name       string        // For root (Parent == nil), holds canonical RootPath
	Size       int64         // Total recursive size (immediate files + subdirs)
	OwnSize    int64         // Immediate files only
	FileCount  int           // Total recursive file count
	Categories CategoryStats // Total recursive category breakdown
	SubDirs    []*DirNode    // Immediate child directories (sorted by Size DESC)
}

// Path reconstructs the canonical filesystem path for this directory node.
func (n *DirNode) Path() string {
	if n == nil {
		return ""
	}
	if n.Parent == nil {
		return n.Name
	}

	// Collect ancestor names from leaf to root.
	var parts []string
	cur := n
	for cur.Parent != nil {
		parts = append(parts, cur.Name)
		cur = cur.Parent
	}
	root := cur.Name

	var sb strings.Builder
	sb.WriteString(root)
	sep := byte(filepath.Separator)
	needsSep := len(root) > 0 && root[len(root)-1] != sep && root[len(root)-1] != '/'
	for i := len(parts) - 1; i >= 0; i-- {
		if needsSep {
			sb.WriteByte(sep)
		}
		sb.WriteString(parts[i])
		needsSep = true
	}
	return sb.String()
}

// ScanTree holds the in-memory directory tree from a completed scan for ~0 ms drill-down.
type ScanTree struct {
	Root        *DirNode
	RootPath    string
	Index       map[string]*DirNode
	SkippedDirs int64

	topMu       sync.RWMutex
	subtreeTops map[*DirNode][]TopFile
}

// QueryResult is the result of serving a directory view from ScanTree.
type QueryResult struct {
	Path           string
	Entries        []DiskEntry
	Categories     CategoryStats
	TopFiles       []TopFile
	TopFilesCached bool
	TotalSize      int64
	SkippedDirs    int64
}

// NormalizePath converts a path into a canonical Win32/POSIX display path:
// strips \\?\UNC\ and \\?\, applies filepath.Clean, preserves drive/POSIX root
// trailing separators, and trims trailing separators elsewhere.
func NormalizePath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}

	if strings.HasPrefix(s, `\\?\UNC\`) {
		s = `\\` + s[8:]
	} else if strings.HasPrefix(s, `\\?\`) {
		s = s[4:]
	}

	cleaned := filepath.Clean(s)

	if runtime.GOOS == "windows" {
		if len(cleaned) == 2 && cleaned[1] == ':' {
			cleaned += `\`
		}
		// Keep drive root like C:\, trim trailing backslash elsewhere.
		if len(cleaned) > 3 && strings.HasSuffix(cleaned, `\`) {
			cleaned = strings.TrimRight(cleaned, `\`)
		}
	} else {
		if len(cleaned) > 1 && strings.HasSuffix(cleaned, "/") {
			cleaned = strings.TrimRight(cleaned, "/")
		}
	}

	return cleaned
}

// NormalizeKey returns the canonical lookup key for ScanTree.Index.
// Note: strings.ToLower on Windows conflates case-distinct directories on
// Win11 per-directory-case-sensitive / Dev Drive volumes.
func NormalizeKey(p string) string {
	canon := NormalizePath(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(canon)
	}
	return canon
}

// QueryNode serves immediate directory entries and category stats from the in-memory
// tree in ~0 ms (reading only immediate files of targetPath non-recursively).
func (t *ScanTree) QueryNode(targetPath string) (QueryResult, bool) {
	if t == nil || t.Index == nil {
		return QueryResult{}, false
	}

	node, ok := t.Index[NormalizeKey(targetPath)]
	if !ok {
		return QueryResult{}, false
	}

	nodePath := node.Path()
	entries := make([]DiskEntry, 0, len(node.SubDirs)+16)

	for _, sub := range node.SubDirs {
		entries = append(entries, DiskEntry{
			Name:      sub.Name,
			Path:      joinPath(nodePath, sub.Name),
			IsDir:     true,
			Size:      sub.Size,
			FileCount: sub.FileCount,
		})
	}

	// Non-recursive read for immediate files only (<1 ms).
	_ = readDirUnsorted(nodePath, func(name string, size int64, isDir bool, skip bool) {
		if skip || isDir {
			return
		}
		entries = append(entries, DiskEntry{
			Name:      name,
			Path:      joinPath(nodePath, name),
			IsDir:     false,
			Size:      size,
			FileCount: 1,
		})
	})

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Size != entries[j].Size {
			return entries[i].Size > entries[j].Size
		}
		return entries[i].Name < entries[j].Name
	})

	t.topMu.RLock()
	cachedTop, topCached := t.subtreeTops[node]
	var topCopy []TopFile
	if topCached && len(cachedTop) > 0 {
		topCopy = make([]TopFile, len(cachedTop))
		copy(topCopy, cachedTop)
	}
	t.topMu.RUnlock()

	return QueryResult{
		Path:           nodePath,
		Entries:        entries,
		Categories:     node.Categories,
		TopFiles:       topCopy,
		TopFilesCached: topCached,
		TotalSize:      node.Size,
		SkippedDirs:    t.SkippedDirs,
	}, true
}

// GetSubtreeTopFiles returns the exact Top 100 largest files within targetPath.
// Results are cached per DirNode under topMu and computed on demand using
// branch-and-bound pruning against stored DirNode.Size totals.
func (t *ScanTree) GetSubtreeTopFiles(ctx context.Context, targetPath string) ([]TopFile, bool) {
	if t == nil || t.Index == nil {
		return nil, false
	}

	node, ok := t.Index[NormalizeKey(targetPath)]
	if !ok {
		return nil, false
	}

	t.topMu.RLock()
	if cached, found := t.subtreeTops[node]; found {
		out := make([]TopFile, len(cached))
		copy(out, cached)
		t.topMu.RUnlock()
		return out, true
	}
	t.topMu.RUnlock()

	var tracker TopFilesTracker
	tracker.Init(TopFilesLimit)

	walkTopFilesPruned(ctx, node.Path(), node, &tracker)
	if ctx.Err() != nil {
		return nil, false
	}

	items := tracker.Items()

	t.topMu.Lock()
	if existing, found := t.subtreeTops[node]; found {
		out := make([]TopFile, len(existing))
		copy(out, existing)
		t.topMu.Unlock()
		return out, true
	}
	t.subtreeTops[node] = items
	t.topMu.Unlock()

	out := make([]TopFile, len(items))
	copy(out, items)
	return out, true
}

// walkTopFilesPruned finds the exact Top 100 files under node while skipping any
// child subtree whose total recursive size is below the current Top 100 cutoff.
// Because node.SubDirs is pre-sorted by Size DESC, MinSize() climbs immediately.
func walkTopFilesPruned(ctx context.Context, dirPath string, node *DirNode, tracker *TopFilesTracker) {
	if ctx.Err() != nil {
		return
	}

	// Only read immediate files of dirPath if OwnSize could contain a qualifying file.
	if !tracker.IsFull() || node.OwnSize >= tracker.MinSize() {
		_ = readDirUnsorted(dirPath, func(name string, size int64, isDir bool, skip bool) {
			if skip || isDir {
				return
			}
			if tracker.MayQualify(size) {
				fullPath := joinPath(dirPath, name)
				tracker.TryInsert(name, fullPath, filepath.Ext(name), size)
			}
		})
	}

	for _, sub := range node.SubDirs {
		if ctx.Err() != nil {
			return
		}
		// Branch-and-bound prune: a subtree's total size >= every file inside it.
		if tracker.IsFull() && sub.Size < tracker.MinSize() {
			// SubDirs is sorted by Size DESC, so all remaining siblings are even smaller!
			break
		}
		walkTopFilesPruned(ctx, joinPath(dirPath, sub.Name), sub, tracker)
	}
}

func buildIndex(root *DirNode) map[string]*DirNode {
	idx := make(map[string]*DirNode, 1024)
	var walk func(n *DirNode, fullPath string)
	walk = func(n *DirNode, fullPath string) {
		idx[NormalizeKey(fullPath)] = n
		for _, sub := range n.SubDirs {
			walk(sub, joinPath(fullPath, sub.Name))
		}
	}
	walk(root, root.Name)
	return idx
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	last := dir[len(dir)-1]
	if last == filepath.Separator || last == '/' {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}
