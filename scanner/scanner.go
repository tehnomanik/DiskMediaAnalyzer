package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// DirEntryCallback is invoked for each entry returned by readDirUnsorted.
type DirEntryCallback func(name string, size int64, isDir bool, skip bool)

// DirEntryModTimeCallback is invoked for each entry returned by ReadDirUnsortedWithModTime.
type DirEntryModTimeCallback func(name string, size int64, modTimeNano int64, isDir bool, isSymlink bool)

// DiskEntry represents an immediate folder or file row in the Disk Space Analyzer.
type DiskEntry struct {
	Name      string
	Path      string
	IsDir     bool
	Size      int64
	FileCount int
}

// TopFile represents one of the largest files found during a scan.
type TopFile struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Extension string `json:"extension"`
}

// ScanOutput holds the root-level summary produced by ScanImmediateChildren.
type ScanOutput struct {
	Entries       []DiskEntry
	TopFiles      []TopFile
	CategoryBytes map[string]int64
	SkippedDirs   int64
}

// Progress reports live scan counters to the caller.
type Progress struct {
	FilesScanned int64 `json:"filesScanned"`
	BytesScanned int64 `json:"bytesScanned"`
	SkippedDirs  int64 `json:"skippedDirs"`
}

// ProgressFunc receives throttled live progress updates during a scan.
type ProgressFunc func(Progress)

type scanState struct {
	filesScanned atomic.Int64
	bytesScanned atomic.Int64
	skippedDirs  atomic.Int64
	lastEmitNano atomic.Int64
	onProgress   ProgressFunc
}

func (s *scanState) maybeEmit() {
	if s.onProgress == nil {
		return
	}
	now := time.Now().UnixNano()
	prev := s.lastEmitNano.Load()
	if now-prev < int64(150*time.Millisecond) {
		return
	}
	if s.lastEmitNano.CompareAndSwap(prev, now) {
		s.onProgress(Progress{
			FilesScanned: s.filesScanned.Load(),
			BytesScanned: s.bytesScanned.Load(),
			SkippedDirs:  s.skippedDirs.Load(),
		})
	}
}

// ScanTreeParallel traverses rootPath using a deadlock-free recursive worker pool
// and returns an in-memory ScanTree for ~0 ms subfolder drill-down.
func ScanTreeParallel(ctx context.Context, rootPath string, onProgress ProgressFunc) (*ScanTree, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	canonRoot := NormalizePath(rootPath)
	if canonRoot == "" {
		return &ScanTree{
			Index:       make(map[string]*DirNode),
			subtreeTops: make(map[*DirNode][]TopFile),
		}, nil
	}

	root := &DirNode{Name: canonRoot}
	workers := RecommendedWorkers(canonRoot)
	sem := make(chan struct{}, workers)

	var rootTop TopFilesTracker
	rootTop.Init(TopFilesLimit)

	state := &scanState{onProgress: onProgress}
	state.lastEmitNano.Store(time.Now().UnixNano())

	rootErr := walkDirParallel(ctx, canonRoot, root, sem, &rootTop, state)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rootErr != nil {
		return nil, fmt.Errorf("cannot read %s: %w", canonRoot, rootErr)
	}

	tree := &ScanTree{
		Root:        root,
		RootPath:    canonRoot,
		Index:       buildIndex(root),
		SkippedDirs: state.skippedDirs.Load(),
		subtreeTops: map[*DirNode][]TopFile{
			root: rootTop.Items(),
		},
	}
	return tree, nil
}

func walkDirParallel(
	ctx context.Context,
	dir string,
	node *DirNode,
	sem chan struct{},
	localTop *TopFilesTracker,
	state *scanState,
) error {
	if ctx.Err() != nil {
		return nil
	}

	type subDirEntry struct {
		path string
		node *DirNode
	}

	var (
		ownSize  int64
		ownCount int
		ownCats  CategoryStats
		subDirs  []subDirEntry
	)

	readErr := readDirUnsorted(dir, func(name string, size int64, isDir bool, skip bool) {
		if skip {
			return
		}
		if isDir {
			subDirs = append(subDirs, subDirEntry{
				path: joinPath(dir, name),
				node: &DirNode{
					Parent: node,
					Name:   name,
				},
			})
			return
		}

		ownSize += size
		ownCount++
		ownCats[ClassifyFileName(name)] += size

		if localTop.MayQualify(size) {
			fullPath := joinPath(dir, name)
			localTop.TryInsert(name, fullPath, filepath.Ext(name), size)
		}
	})

	if readErr != nil {
		state.skippedDirs.Add(1)
	}
	if ownCount > 0 {
		state.filesScanned.Add(int64(ownCount))
		state.bytesScanned.Add(ownSize)
		state.maybeEmit()
	}

	var (
		wg         sync.WaitGroup
		childTopMu sync.Mutex
		childTops  []TopFilesTracker
	)

	for i := range subDirs {
		if ctx.Err() != nil {
			break
		}
		sub := subDirs[i]
		// Deadlock-free try-acquire: never block a worker on sem <-.
		// Invariants: wg.Add(1) strictly before go; wg.Wait() only after the loop;
		// each spawned goroutine owns its own TopFilesTracker.
		select {
		case sem <- struct{}{}:
			wg.Add(1)
			go func(subPath string, subNode *DirNode) {
				defer func() {
					<-sem
					wg.Done()
				}()
				var goroutineTop TopFilesTracker
				goroutineTop.Init(TopFilesLimit)
				walkDirParallel(ctx, subPath, subNode, sem, &goroutineTop, state)
				childTopMu.Lock()
				childTops = append(childTops, goroutineTop)
				childTopMu.Unlock()
			}(sub.path, sub.node)
		default:
			walkDirParallel(ctx, sub.path, sub.node, sem, localTop, state)
		}
	}

	wg.Wait()

	for i := range childTops {
		localTop.Merge(&childTops[i])
	}

	totalSize := ownSize
	totalCount := ownCount
	totalCats := ownCats

	if len(subDirs) > 0 {
		children := make([]*DirNode, len(subDirs))
		for i, sub := range subDirs {
			children[i] = sub.node
			totalSize += sub.node.Size
			totalCount += sub.node.FileCount
			totalCats.Add(sub.node.Categories)
		}
		// Pre-sort SubDirs by Size DESC so QueryNode and branch-and-bound TopFiles
		// pruning benefit immediately with zero extra sorting.
		sort.Slice(children, func(i, j int) bool {
			if children[i].Size != children[j].Size {
				return children[i].Size > children[j].Size
			}
			return children[i].Name < children[j].Name
		})
		node.SubDirs = children
	}

	node.OwnSize = ownSize
	node.Size = totalSize
	node.FileCount = totalCount
	node.Categories = totalCats
	return readErr
}

// ScanImmediateChildren performs a full parallel scan of rootPath and returns its
// root-level ScanOutput (kept for backwards compatibility with existing callers/tests).
func ScanImmediateChildren(rootPath string) ScanOutput {
	tree, err := ScanTreeParallel(context.Background(), rootPath, nil)
	if err != nil || tree == nil {
		return ScanOutput{}
	}
	res, ok := tree.QueryNode(tree.RootPath)
	if !ok {
		return ScanOutput{}
	}

	catMap := make(map[string]int64, CategoryCount)
	for id := CategoryID(0); id < CategoryCount; id++ {
		if res.Categories[id] > 0 {
			catMap[CategoryName(id)] = res.Categories[id]
		}
	}

	return ScanOutput{
		Entries:       res.Entries,
		TopFiles:      res.TopFiles,
		CategoryBytes: catMap,
		SkippedDirs:   res.SkippedDirs,
	}
}
