# Disk Scanner Optimization Implementation Plan (Features #1–#4)

## Goal

Significantly speed up full-drive scans (e.g., `C:\` with ~1M+ files, currently ~57s) and make subfolder drill-down **instant (~0 ms)** without requiring Administrator privileges or external dependencies, while preserving cross-platform (Windows/Linux/macOS) support and adding live scan progress + cancellation.

> **Benchmarking note:** Speedups will be measured per phase on the same machine rather than assuming compounding multipliers.

---

## Current Bottlenecks (Baseline)

In `scanner/scanner.go`:
1. **Coarse-grained parallelism (`ScanImmediateChildren`)**: Only immediate children of `rootPath` are queued to 8 workers. Large subtrees (`C:\Users` with 753k files, `C:\Windows` with 229k files) each run single-threaded inside `filepath.WalkDir` while other workers sit idle.
2. **Unnecessary sorting & allocation overhead (`filepath.WalkDir`)**: `WalkDir` uses `os.ReadDir`, which sorts every directory alphabetically and allocates a `DirEntry` slice and full `path` string for every file.
3. **Discarded subtree stats**: Every subfolder visited during a scan is aggregated and thrown away. Drilling into `C:\Users` triggers a full rescan of all 753k files.
4. **Hot-loop allocations & map hashing (`calcDirStats`)**: Every file calls `filepath.Ext`, `strings.ToLower`, hashes a category string into `map[string]int64`, and constructs a `TopFile` struct even when its size is far below the Top 100 cutoff.
5. **No progress/cancellation & dual caches**: Scans provide no progress or cancel mechanism (`App.isScanning` is currently unused), and the frontend maintains a separate JS `diskScanCache` that would diverge from a backend tree cache.

---

## Target Architecture & File Layout

```text
scanner/
├── category.go          # CategoryID enum, [CategoryCount]int64 array, zero-alloc map lookup
├── topfiles.go          # Min-threshold Top-N tracker with deterministic (Size DESC, Path ASC) tie-breaking
├── readdir_windows.go   # FindFirstFileExW/FindNextFileW with full win32FindDataW, UNC/\\?\ handling, reparse-tag filtering
├── readdir_other.go     # Cross-platform unsorted os.File.ReadDir(-1) fallback
├── drive_windows.go     # GetDriveTypeW + IOCTL_STORAGE_QUERY_PROPERTY (SSD vs HDD vs SMB worker sizing)
├── drive_other.go       # Default worker sizing for Linux/macOS
├── tree.go              # Lightweight DirNode tree (Parent + Name), canonical normalizeKey, QueryNode
├── scanner.go           # Deadlock-free recursive parallel walker building ScanTree directly + context cancellation & progress
└── scanner_test.go      # Unit tests, -race concurrency tests, and microbenchmarks
```

Also updated:
- `app.go` — Retain the active `*scanner.ScanTree` in `App` (protected by `a.mu`), remove unused `isScanning`, expose `ScanDisk(path)`, `RescanDisk(path)`, `CancelDiskScan()`, and `GetSubtreeTopFiles(path)`, and emit throttled `disk:progress` events via `runtime.EventsEmit`.
- `frontend/dist/app.js` — Retire JS `diskScanCache` (Go `ScanTree` becomes the single source of truth), wire `RescanDisk` to the Scan button, wire Cancel + progress display, and lazily fetch subfolder Top 100 when opening the modal.

---

## Technical Design

### 1. Zero-Allocation Hot Path (`scanner/category.go`, `scanner/topfiles.go`)

1. **Fixed-size category counters**:
   ```go
   type CategoryID uint8

   const (
       CatVideo CategoryID = iota
       CatArchive
       CatAudio
       CatDocCode
       CatSystemApp
       CatImage
       CatOther
       CategoryCount
   )

   type CategoryStats [CategoryCount]int64
   ```
   - Provide `CategoryName(id CategoryID) string` and `CategoryColor(id CategoryID) string` so `app.go` maps `[CategoryCount]int64` to `[]CategoryItemDto` in O(1).
2. **Guaranteed zero-alloc extension classifier**:
   - Extract the extension by scanning backwards from the end of `name` to `.` (stopping at path separator or if extension length > 12 bytes).
   - Lowercase ASCII bytes into a stack buffer `var buf [12]byte`.
   - Look up in a read-only package-level `var categoryMap = map[string]CategoryID{...}` via `id, ok := categoryMap[string(buf[:n])]`.
   - *(Why map lookup instead of `switch string(buf[:n])`? Go's compiler applies the zero-copy `mapaccess1_faststr` rewrite for `m[string(byteSlice)]`, guaranteeing 0 allocs/op, whereas `switch string(byteSlice)` is not guaranteed zero-alloc.)*
3. **Fast-path, strictly deterministic Top 100 tracker (`TopFilesTracker`)**:
   - Maintains `items []TopFile` (capacity 100) sorted by the total order `(Size DESC, Path ASC)`, caching `(minSize, minPath)` of the cutoff element `items[limit-1]`.
   - Two-step fast path (preserves zero allocations while guaranteeing scheduling-independent determinism):
     1. `MayQualify(size int64) bool` → `len(t.items) < t.limit || size >= t.minSize` (rejects ~99.99% of files with **0 path allocations**).
     2. Only when `MayQualify(size)` is `true`, construct `fullPath` and call `TryInsert(name, fullPath, ext, size)` enforcing the strict total order: `len(t.items) < t.limit || size > t.minSize || (size == t.minSize && fullPath < t.minPath)`.
   - Because `(Size DESC, Path ASC)` is a total order, merging per-worker trackers produces the exact canonical best-100 regardless of goroutine arrival order.

---

### 2. Unsorted Enumeration & Windows `FindFirstFileExW` (`scanner/readdir_*.go`)

Callback-based API (no intermediate `[]os.DirEntry` slice allocation on Windows):

```go
type DirEntryCallback func(name string, size int64, isDir bool, skip bool)

// readDirUnsorted enumerates immediate entries of dir without sorting.
// Entries read prior to a mid-enumeration error are still delivered via cb;
// any error is returned solely so the caller increments SkippedDirs and continues.
func readDirUnsorted(dir string, cb DirEntryCallback) error
```

#### Windows Fast Path (`scanner/readdir_windows.go`, `//go:build windows`)
1. **Local kernel32 bindings & constants** (not exported by `golang.org/x/sys/windows` v0.48.0):
   ```go
   var (
       modkernel32          = windows.NewLazySystemDLL("kernel32.dll")
       procFindFirstFileExW = modkernel32.NewProc("FindFirstFileExW")
       procFindNextFileW    = modkernel32.NewProc("FindNextFileW")
   )

   const (
       findExInfoBasic         = 1
       findExSearchNameMatch   = 0
       findFirstExLargeFetch   = 0x2
       ioReparseTagMountPoint  = 0xA0000003
       ioReparseTagSymlink     = 0xA000000C
   )
   ```
2. **Complete `win32FindDataW` struct** (avoiding buffer overflow):
   - `windows.Win32finddata` is deliberately truncated (`FileName [MAX_PATH-1]uint16`, `AlternateFileName [13]uint16`). Passing it to raw `FindFirstFileExW` / `FindNextFileW` risks kernel buffer overflow on 259-char filenames.
   - Define our own complete 592-byte `win32FindDataW` matching C `WIN32_FIND_DATAW`:
     ```go
     type win32FindDataW struct {
         FileAttributes    uint32
         CreationTime      windows.Filetime
         LastAccessTime    windows.Filetime
         LastWriteTime     windows.Filetime
         FileSizeHigh      uint32
         FileSizeLow       uint32
         Reserved0         uint32 // Reparse tag when FILE_ATTRIBUTE_REPARSE_POINT is set
         Reserved1         uint32
         FileName          [260]uint16
         AlternateFileName [14]uint16
     }
     ```
   - Call both `procFindFirstFileExW` and `procFindNextFileW` with `unsafe.Pointer(&data)` and close with `windows.FindClose(handle)`.
3. **Complete `\\?\` & UNC pattern builder (`buildWin32SearchPattern(dir string) string`)**:
   - Trim any redundant trailing `\` (except keeping `C:\` as `C:` before appending `\*` so we never emit `\\?\C:\\*`).
   - If `dir` already starts with `\\?\` or `\\.\`: append `\*` directly (no double-prefixing).
   - Trigger extended-length prefix when `len(dir)+2 >= 248` (accounting for `\*`):
     - UNC path (`\\server\share...`): convert to `\\?\UNC\server\share...\*`.
     - Drive path (`C:\...`): convert to `\\?\C:\...\*`.
   - Note: `\\?\` is used **only** ephemerally for the syscall; canonical Win32 paths are always stored in `DirNode` and the path index.
4. **Reparse-point & junction semantics (explicit behavior)**:
   - On Windows, `FILE_ATTRIBUTE_REPARSE_POINT` is set not only on symlinks/junctions, but also on **OneDrive / Cloud Files placeholders** (`IO_REPARSE_TAG_CLOUD*`) and **Windows Server Deduplication** (`IO_REPARSE_TAG_DEDUP`), which are real files that **should** be counted.
   - Therefore, inspect `isReparse := (data.FileAttributes & windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0` and `tag := data.Reserved0`:
     - If `isDir && isReparse`: always skip traversal (prevents infinite loops on directory symlinks, junctions `0xA0000003`, and mount points).
     - If `!isDir && isReparse`: skip only if `tag == ioReparseTagSymlink || tag == ioReparseTagMountPoint`; count all other reparse files (e.g., OneDrive placeholders, DEDUP files) normally.
   - **Documented behavior changes vs Go 1.23+ baseline**:
     - Go 1.23+ classifies NTFS junctions (`IO_REPARSE_TAG_MOUNT_POINT`) as `ModeIrregular` with `IsDir() == false`, so the old `WalkDir` scanner listed junctions as ~0-byte files. With the new scanner, directory junctions are skipped cleanly instead of appearing as phantom 0-byte files.
     - DFS root reparse directories (`IO_REPARSE_TAG_DFS`) were previously traversed (Go reports them as `ModeDir`); skipping `isDir && isReparse` will no longer traverse DFS roots (safer against remote/looping DFS targets).
5. **Error semantics**:
   - On `FindFirstFileExW` failure (e.g., `ERROR_ACCESS_DENIED`, `ERROR_SHARING_VIOLATION` on `System Volume Information` or `$Recycle.Bin`): return the error; the walker increments an atomic `SkippedDirs` counter and continues without aborting the scan.
   - During `FindNextFileW`: stop cleanly on `windows.ERROR_NO_MORE_FILES`; on any other mid-enumeration error, close the handle and return that error (all entries enumerated before the error have already been delivered via `cb`, and the caller simply increments `SkippedDirs` and continues).

#### Non-Windows Fallback (`scanner/readdir_other.go`, `//go:build !windows`)
- Open with `os.Open(dir)`, call `f.ReadDir(-1)` (unsorted, unlike `os.ReadDir`).
- Skip symlinks (`d.Type()&os.ModeSymlink != 0`). On permission errors, return the error so the caller increments `SkippedDirs` and continues.

---

### 3. Drive-Aware Concurrency, Recursive Parallel Walker & In-Memory Tree (`scanner/drive_*.go`, `scanner/tree.go`, `scanner/scanner.go`)

*(Phases 3 and 4 from the earlier draft are merged so the parallel walker builds the `DirNode` tree directly in one pass.)*

#### A. Drive-Type-Aware Worker Sizing (`scanner/drive_windows.go`)
Avoid thrashing HDDs and SMB shares while saturating NVMe SSDs:
- If `rootPath` is a UNC path (`\\server\share` or `\\?\UNC\...`) → return **4 workers** directly (without calling `GetDriveType`).
- Otherwise, call `windows.GetDriveType` on the volume root (`<DriveLetter>:\`):
  - `DRIVE_REMOTE` (mapped network drive) → **4 workers**.
  - `DRIVE_FIXED` → query `IOCTL_STORAGE_QUERY_PROPERTY` (`StorageDeviceSeekPenaltyProperty`) on `\\.\<DriveLetter>:` via `windows.DeviceIoControl`:
    - Define the missing constants and structs locally in `drive_windows.go` (not exported by `x/sys/windows`):
      ```go
      const (
          ioctlStorageQueryProperty        = 0x2D1400 // CTL_CODE(0x2D, 0x0500, METHOD_BUFFERED, FILE_ANY_ACCESS)
          storageDeviceSeekPenaltyProperty = 7
          propertyStandardQuery            = 0
      )

      type storagePropertyQuery struct {
          PropertyId           uint32
          QueryType            uint32
          AdditionalParameters [1]byte
      }

      type storageDeviceSeekPenaltyDescriptor struct {
          Version           uint32
          Size              uint32
          IncursSeekPenalty bool
      }
      ```
    - `IncursSeekPenalty == true` (rotational HDD) → **6 workers**.
    - `IncursSeekPenalty == false` (SSD/NVMe) → `clamp(runtime.GOMAXPROCS(0)*2, 8, 32)`.
    - If opening `\\.\<DriveLetter>:` or `DeviceIoControl` fails (e.g., restricted permissions or virtual disk) → fall back to **8 workers**.
  - `default` (`DRIVE_REMOVABLE`, `DRIVE_CDROM`, `DRIVE_UNKNOWN`, etc.) → **8 workers**.

#### B. Lightweight `DirNode` Tree & Canonical Path Index (`scanner/tree.go`)
Store `Parent *DirNode` + `Name string` (deriving `Path()` on demand, with base case `Parent == nil` → returns `RootPath`) instead of duplicating full `Path` strings on every node. Realistic memory footprint for ~100k directories including the `Index` map is **~25–35 MB** (or ~20–25 MB when sharing the normalized key string):

```go
type DirNode struct {
    Parent     *DirNode
    Name       string        // For root (Parent == nil), holds canonical RootPath
    Size       int64         // Total recursive size (files + subdirs)
    OwnSize    int64         // Immediate files only
    FileCount  int           // Total recursive file count
    Categories CategoryStats // Total recursive category breakdown
    SubDirs    []*DirNode    // Immediate child directories
}

type ScanTree struct {
    Root        *DirNode
    RootPath    string // Canonical Win32/POSIX path
    Index       map[string]*DirNode
    SkippedDirs int64

    topMu       sync.RWMutex
    subtreeTops map[*DirNode][]TopFile // Root populated on initial scan; subfolders lazily cached (all reads & writes guarded by topMu)
}
```

- **Canonical path normalization (`normalizeKey(p string) string`)**:
  1. Strip `\\?\UNC\` → `\\` and strip `\\?\`.
  2. `filepath.Clean(p)`.
  3. On Windows: preserve drive root trailing slash (`C:` → `C:\`), trim trailing `\` on all other paths, and apply `strings.ToLower`. *(Note: `ToLower` conflates case-distinct directories on Win11 per-directory-case-sensitive / Dev Drive volumes — negligible for normal Windows drives, documented in code/tests.)*
  4. On Unix: preserve `/`, trim trailing `/` on all other paths.
- **Instant Drill-Down (`QueryNode(targetPath string)`)**:
  1. Look up `node, ok := tree.Index[normalizeKey(targetPath)]` in O(1).
  2. Build `[]DiskEntry` from `node.SubDirs` (from RAM) **plus** a single non-recursive `readDirUnsorted(targetPath)` for immediate files only (<1 ms).
  3. Return `node.Categories` directly (0 ms) and set `FromTree: true` on `DiskScanResult` so the UI clearly distinguishes instant tree responses from fresh scans.
  4. **Explicit `TopFiles` policy + branch-and-bound pruning**:
     - At the **scanned root**, `tree.subtreeTops[tree.Root]` (exact Top 100) is already populated from the initial scan (0 ms).
     - At any **drilled-down subfolder**, `ScanDisk` returns `entries` + `categories` immediately (0 ms) and checks `tree.subtreeTops[node]` under `tree.topMu.RLock()` to set `topFilesCached`.
     - When the user opens the **Top 100 Largest Files** modal, the frontend displays a lightweight loading state while calling `GetSubtreeTopFiles(currentPath)`. Protected by `tree.topMu` (preventing concurrent-click races), if not cached it runs a **pruned** top-files walk over `node` (reusing the bounded worker pool if many large subdirectories remain unpruned):
       - Traverse `SubDirs` in **descending `Size` order** so `tracker.MinSize()` climbs immediately.
       - **Branch-and-bound prune**: skip any child directory `sub` where `tracker.IsFull() && sub.Size < tracker.MinSize()` (a subtree whose total recursive size is smaller than the 100th largest file cannot contain a qualifying file). This skips the vast majority of small folders in 0 ms!
       - Cache the exact result in `tree.subtreeTops[node]` under `tree.topMu`.
- **Explicit `Up` navigation past tree root**:
  - When `QueryNode` misses (e.g., user clicked **Up** from `D:\Movies` to `D:\`), `ScanDisk` performs a fresh scan of the parent (replacing `a.tree`), with live progress updates and an active **Cancel** button.

#### C. Deadlock-Free, Race-Free Recursive Parallel Walker (`scanner/scanner.go`)
- Bounded semaphore `sem := make(chan struct{}, maxWorkers)`.
- **Strict invariants** (guarantees zero deadlocks and zero data races):
  1. Never block on `sem <- struct{}{}` inside a worker; always use `select { case sem <- struct{}{}: ... default: inline }`.
  2. Call `wg.Add(1)` strictly *before* `go func(...)`.
  3. Call `wg.Wait()` only *after* the directory's dispatch loop finishes.
  4. **Each spawned goroutine owns its own `TopFilesTracker`** (declared inside the goroutine body — never capturing the parent's `&localTop`), and merges into a `mu`-guarded `sharedTop` (or per-child slice merged after `wg.Wait()`).
  5. Check `ctx.Err() != nil` at directory boundaries so cancellation stops cleanly and promptly.

```go
var childTops []TopFilesTracker
var childTopMu sync.Mutex

for _, sub := range childDirs {
    if ctx.Err() != nil {
        break
    }
    select {
    case sem <- struct{}{}:
        wg.Add(1)
        go func(subPath string, subNode *DirNode) {
            defer func() { <-sem; wg.Done() }()
            var goroutineTop TopFilesTracker
            goroutineTop.Init(TopFilesLimit)
            walkDirParallel(ctx, subPath, subNode, sem, &goroutineTop, progress)
            childTopMu.Lock()
            childTops = append(childTops, goroutineTop)
            childTopMu.Unlock()
        }(sub.path, sub.node)
    default:
        // Pool saturated: recurse inline using caller's own tracker (same goroutine, no race)
        walkDirParallel(ctx, sub.path, sub.node, sem, localTop, progress)
    }
}
wg.Wait()
for i := range childTops {
    localTop.Merge(&childTops[i])
}
```

#### D. Progress Events, Cancellation, Concurrency & Single Source of Truth (`app.go`, `frontend/dist/app.js`)
- Remove dead `App.isScanning` field; replace with `scanCancel context.CancelFunc` and `scanGen uint64` guarded by `a.mu`.
- **Concurrent scans**: Because Wails dispatches bound methods on separate goroutines, starting a new scan cancels any existing `a.scanCancel`, increments `a.scanGen`, and only commits `a.tree` if `gen == a.scanGen` and `ctx.Err() == nil`.
- **Cancel safety**: If a scan is cancelled (`ctx.Err() != nil`), discard the partial tree and **keep the previous `a.tree` intact** so drill-down never shows corrupted partial totals. *(Cancel checks happen at directory boundaries, so cancel latency is bounded by a single directory's enumeration time.)*
- Throttled progress reporter (atomic `filesScanned`, `bytesScanned`, `skippedDirs`, emitting `disk:progress` via `runtime.EventsEmit` at most every 150 ms) so the status bar shows live progress and a **Cancel** button during multi-second scans.
- Add `FromTree bool` (`json:"fromTree"`) to `DiskScanResult` so the UI displays `Cached (0 ms)` vs fresh scan duration.
- **Retire JS `diskScanCache`**: Remove `diskScanCache` from `frontend/dist/app.js` so the Go `ScanTree` is the single source of truth (eliminating stale JS cache divergence after `RescanDisk`).

---

## Phased Rollout

| Phase | Scope | Files |
| :--- | :--- | :--- |
| **Phase 1** | Zero-alloc `CategoryStats` + `categoryMap` + deterministic `TopFilesTracker` | `scanner/category.go`, `scanner/topfiles.go`, `scanner/scanner.go`, `app.go` |
| **Phase 2** | Unsorted `readDirUnsorted`, complete `win32FindDataW`, `FindFirstFileExW`/`FindNextFileW`, UNC/`\\?\` builder, reparse-tag filtering, drive-type worker sizing | `scanner/readdir_windows.go`, `scanner/readdir_other.go`, `scanner/drive_windows.go`, `scanner/drive_other.go` |
| **Phase 3** | Merged recursive parallel walker + `DirNode` tree + canonical `QueryNode` + lazy `GetSubtreeTopFiles` + progress/cancel + retire JS `diskScanCache` | `scanner/tree.go`, `scanner/scanner.go`, `app.go`, `frontend/dist/app.js` |

*(Follow-up, out of scope for this plan: reuse `readDirUnsorted` in `ScanMedia`'s Phase 1 file-discovery walk.)*

---

## Verification & Benchmark Plan

1. **Unit & Concurrency Tests (`scanner/scanner_test.go`)**:
   - **Accuracy**: Verify exact byte totals, file counts, category sums, and Top 100 ordering on a synthetic temp tree (nested folders, uppercase extensions like `.MKV`, empty folders, >100 files).
   - **Top-100 Tie Determinism**: Create >100 equal-size files across nested directories and verify identical Top 100 output across repeated parallel runs (`(Size DESC, Path ASC)`).
   - **Case-Insensitive `QueryNode`**: Verify `QueryNode` matches mixed-case paths, trailing separators (`C:\Users` vs `c:\USERS\`), and matches a fresh scan byte-for-byte.
   - **UNC & `\\?\` Pattern Builder**: Unit test `buildWin32SearchPattern` for drive roots (`C:\`), normal dirs, >240-char dirs, UNC paths (`\\server\share\dir` → `\\?\UNC\server\share\dir\*`), and already-prefixed `\\?\` / `\\.\` paths (no double-prefixing, no `\\?\C:\\*`).
   - **Long Path (>240-char) Tree Transition**: Create a deep temp path crossing the 240-char threshold on Windows and verify no dropped files and consistent canonical keys in `ScanTree.Index`.
   - **Junction / Symlink Loop Safety**: Create a directory junction/symlink pointing to an ancestor; assert no infinite recursion, no double-counting, and document/assert that directory junctions are skipped cleanly.
   - **Race Safety**: Run `go test -race ./...` including concurrent tests for:
     - `RescanDisk` tree replacement while `QueryNode` is in flight,
     - rapid overlapping `RescanDisk` calls (verifying cancel-then-restart and generation-ID commit),
     - concurrent `GetSubtreeTopFiles` calls on the same `DirNode`.
   - **Pruned `GetSubtreeTopFiles` Accuracy**: Verify pruned branch-and-bound `GetSubtreeTopFiles` returns the exact same Top 100 as an unpruned scan of that subfolder.
   - **Cancellation**: Cancel `context.Context` mid-scan on a **deep directory tree** (not a single flat directory), confirm prompt return with no leaked goroutines, and assert the previous `a.tree` remains intact.
2. **Microbenchmarks**:
   - `go test -bench=. -benchmem ./scanner` — assert **0 allocs/op** in `ClassifyExtension` and minimal allocs in `TopFilesTracker`.
3. **Per-Phase Real-World Validation**:
   - Run `go vet ./...` and `go test -race ./...` after each phase.
   - Build Windows binary (`wails build -s -o DiskMediaAnalyzer.exe`) and record `C:\` scan time after each phase (Baseline ~57s → Phase 1 → Phase 2 → Phase 3), verifying total size/item counts, skipped-folder count, live progress/cancel, and ~0 ms drill-down into `C:\Users`, `C:\Windows`, and nested subfolders.
