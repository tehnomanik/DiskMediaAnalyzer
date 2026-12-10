package media

import (
	"DiskMediaAnalyzer/scanner"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ScanProgress reports live discovery and analysis counters during ScanCollection.
type ScanProgress struct {
	Discovered    int64 `json:"discovered"`
	Analyzed      int64 `json:"analyzed"`
	CacheHits     int64 `json:"cacheHits"`
	DiscoveryDone bool  `json:"discoveryDone"`
}

// ProgressFunc receives throttled ScanProgress updates.
type ProgressFunc func(ScanProgress)

// ScanOptions configures ScanCollection behavior.
type ScanOptions struct {
	BypassCache bool
	Cache       *Cache
	OnProgress  ProgressFunc
}

type mediaCandidate struct {
	path        string
	size        int64
	modTimeNano int64
}

// mediaWorkers maps a storage DriveClass to media header-inspection concurrency.
// Mechanical HDDs use 2 workers to prevent head thrashing; SMB/NAS uses 4 to pipeline RTT;
// SSD/NVMe scales with CPU cores up to 16.
func mediaWorkers(cls scanner.DriveClass) int {
	switch cls {
	case scanner.DriveHDD:
		return 2
	case scanner.DriveNetwork:
		return 4
	case scanner.DriveSSD:
		w := runtime.GOMAXPROCS(0)
		if w < 8 {
			return 8
		}
		if w > 16 {
			return 16
		}
		return w
	default:
		return 4
	}
}

// ScanCollection discovers video files under rootFolder using unsorted directory enumeration
// (following file symlinks, skipping directory symlinks/junctions) and pipelines them into
// a drive-aware worker pool for tiered container inspection.
func ScanCollection(ctx context.Context, rootFolder string, opts ScanOptions) ([]MediaFileInfo, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	canonRoot := scanner.NormalizePath(rootFolder)
	if canonRoot == "" {
		return nil, 0, fmt.Errorf("empty media folder path")
	}

	// Validate root directory is readable before starting workers (preserves caller state on bad paths).
	var rootSubDirs []string
	var rootCandidates []mediaCandidate
	rootErr := scanner.ReadDirUnsortedWithModTime(canonRoot, func(name string, size int64, modTimeNano int64, isDir bool, isSymlink bool) {
		fullPath := filepath.Join(canonRoot, name)
		if isDir {
			if !isSymlink {
				rootSubDirs = append(rootSubDirs, fullPath)
			}
			return
		}
		if isSymlink {
			if fi, err := os.Stat(fullPath); err == nil && !fi.IsDir() && IsVideoFile(fullPath) {
				rootCandidates = append(rootCandidates, mediaCandidate{
					path:        fullPath,
					size:        fi.Size(),
					modTimeNano: fi.ModTime().UnixNano(),
				})
			}
			return
		}
		if IsVideoFile(name) {
			rootCandidates = append(rootCandidates, mediaCandidate{
				path:        fullPath,
				size:        size,
				modTimeNano: modTimeNano,
			})
		}
	})
	if rootErr != nil {
		return nil, 0, fmt.Errorf("cannot read %s: %w", canonRoot, rootErr)
	}

	workers := mediaWorkers(scanner.ClassifyDrive(canonRoot))
	candidates := make(chan mediaCandidate, workers*4)

	var (
		discovered    atomic.Int64
		analyzed      atomic.Int64
		cacheHits     atomic.Int64
		discoveryDone atomic.Bool
		lastEmitNano  atomic.Int64
	)
	lastEmitNano.Store(time.Now().UnixNano())

	maybeEmit := func() {
		if opts.OnProgress == nil {
			return
		}
		now := time.Now().UnixNano()
		prev := lastEmitNano.Load()
		if now-prev < int64(150*time.Millisecond) {
			return
		}
		if lastEmitNano.CompareAndSwap(prev, now) {
			opts.OnProgress(ScanProgress{
				Discovered:    discovered.Load(),
				Analyzed:      analyzed.Load(),
				CacheHits:     cacheHits.Load(),
				DiscoveryDone: discoveryDone.Load(),
			})
		}
	}

	var (
		wg      sync.WaitGroup
		resMu   sync.Mutex
		results []MediaFileInfo
	)

	// Start header-inspection workers immediately (pipelined with discovery).
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range candidates {
				if ctx.Err() != nil {
					continue
				}

				var probe ProbeResult
				hit := false
				if !opts.BypassCache && opts.Cache != nil {
					probe, hit = opts.Cache.Get(c.path, c.size, c.modTimeNano)
				}

				if hit {
					cacheHits.Add(1)
				} else {
					cacheable := c.size == 0
					if c.size > 0 {
						if f, err := os.Open(c.path); err == nil {
							ext := strings.ToLower(filepath.Ext(c.path))
							probe = probeReader(f, ext, c.size)
							_ = f.Close()
							cacheable = true
						}
					}
					// Only cache when open succeeded (or 0-byte file) so transient SMB/lock errors don't poison the cache.
					if cacheable && opts.Cache != nil {
						opts.Cache.Put(c.path, c.size, c.modTimeNano, probe)
					}
				}

				info := buildMediaFileInfo(c.path, canonRoot, c.size, probe)
				resMu.Lock()
				results = append(results, info)
				resMu.Unlock()

				analyzed.Add(1)
				maybeEmit()
			}
		}()
	}

	enqueue := func(c mediaCandidate) bool {
		discovered.Add(1)
		maybeEmit()
		select {
		case candidates <- c:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// Emit root-level candidates first, then walk subdirectories depth-first (directory locality for HDDs).
	for _, c := range rootCandidates {
		if !enqueue(c) {
			break
		}
	}

	var walkDir func(dir string)
	walkDir = func(dir string) {
		if ctx.Err() != nil {
			return
		}
		var subDirs []string
		_ = scanner.ReadDirUnsortedWithModTime(dir, func(name string, size int64, modTimeNano int64, isDir bool, isSymlink bool) {
			if ctx.Err() != nil {
				return
			}
			fullPath := filepath.Join(dir, name)
			if isDir {
				if !isSymlink {
					subDirs = append(subDirs, fullPath)
				}
				return
			}
			if isSymlink {
				// Follow file symlinks so symlink-organized libraries work cleanly.
				if fi, err := os.Stat(fullPath); err == nil && !fi.IsDir() && IsVideoFile(fullPath) {
					enqueue(mediaCandidate{
						path:        fullPath,
						size:        fi.Size(),
						modTimeNano: fi.ModTime().UnixNano(),
					})
				}
				return
			}
			if IsVideoFile(name) {
				enqueue(mediaCandidate{
					path:        fullPath,
					size:        size,
					modTimeNano: modTimeNano,
				})
			}
		})

		for _, sd := range subDirs {
			if ctx.Err() != nil {
				return
			}
			walkDir(sd)
		}
	}

	for _, sd := range rootSubDirs {
		if ctx.Err() != nil {
			break
		}
		walkDir(sd)
	}

	discoveryDone.Store(true)
	close(candidates)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	// Deterministic sort: FileSize DESC, FullPath ASC.
	sort.Slice(results, func(i, j int) bool {
		if results[i].FileSize != results[j].FileSize {
			return results[i].FileSize > results[j].FileSize
		}
		return results[i].FullPath < results[j].FullPath
	})

	return results, cacheHits.Load(), nil
}
