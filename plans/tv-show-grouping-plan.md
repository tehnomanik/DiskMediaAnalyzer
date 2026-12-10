# TV Show Grouping View Implementation Plan (Show → Season → Episodes)

## Goal

Add an optional **Grouped by Show (Show → Season → Episodes)** view toggle to the **Movies & TV Shows (x264 ➔ x265)** tab so large TV libraries organized as `Show Name / Season XX / Episode.ext` collapse into a scannable, expandable hierarchy with aggregated sizes, codec status (`x264` / `x265` / `Mixed`), and estimated savings — with **zero extra disk I/O** and full compatibility with all existing filters, sorting, and CSV export.

---

## Backend Changes (`media/media.go`, `app.go`, `platform_windows.go`)

### 1. Improved Season & Single-Show/Season Root Extraction (`media/media.go`)
1. **Expanded season folder patterns**:
   - Unify `seasonRe` to `(?i)^(?:Season|S)[\s._-]*(\d{1,2})$` (handles `Season 1`, `Season_01`, `Season.1`, `Season-2`, `S1`, `S01`, `S.1`, `S_1`, `S 1`).
   - Add `specialsRe = regexp.MustCompile("(?i)^specials$")` → `"S00"`.
   - Keep `fileRe` aligned as `(?i)[sS](\d{1,2})[eE]\d{1,3}` (for regex consistency with the JS episode sorter; Go only captures the season group).
   - *(Note: Go's `fmt.Sprintf("S%02s", m[1])` already zero-pads `"1"` → `"S01"`; keep it as-is and document with a regression test.)*
   - Trim whitespace on `Title` (`strings.TrimSpace`).
2. **Upward scan with explicit boundary & single-Show/Season root handling**:
   - Compute `rel, err := filepath.Rel(rootFolder, path)` (preserving existing `if err != nil { rel = path }` fallback) and `parts := strings.Split(rel, sep)`:
   - Walk `i` from `len(parts)-2` down to `0` (all directory segments inside `rel`):
     - If `parts[i]` matches `seasonRe` or `specialsRe`:
       - Set `Season` from `parts[i]`.
       - If `i > 0`: `Title = parts[i-1]` (handles arbitrary nesting like `Media/TV/Show/Season 01/ep.mkv`).
       - If `i == 0`: `Title = filepath.Base(rootFolder)` (handles scanning a single Show folder as root, e.g., root = `...\Breaking Bad`, `rel` = `Season 01\ep.mkv`).
       - Stop scanning.
   - If no season folder was found in `rel`:
     - If `len(parts) == 1`: check `filepath.Base(rootFolder)` against `seasonRe`/`specialsRe`:
       - If it matches (user scanned a single Season folder directly, e.g., root = `...\Breaking Bad\Season 01`): set `Season` from `filepath.Base(rootFolder)` and `Title = filepath.Base(filepath.Dir(rootFolder))`.
       - Else: `Title = strings.TrimSuffix(media.FileName, filepath.Ext(media.FileName))` (existing behavior).
     - Else (`len(parts) >= 2`): **explicitly preserve existing `Title = parts[0]` fallback** so `TestCacheDifferentRootFolderRecomputesTitle` stays green and cache-per-root semantics remain unchanged.
   - If `Season == ""` after folder checks, fall back to `fileRe` on `FileName` (existing behavior).
   - *(Accepted edge-case residuals: deep no-season shows `TV/Breaking Bad/ep.mkv` keep `Title = parts[0] = "TV"` to preserve existing cache-test semantics; scanning a flat show folder directly `root = Show/` with `Show.S01E01.mkv` still groups under one `showDir` but uses an episode filename as display title; scanning a season folder containing `Disc 1/ep.mkv` keeps `Title = "Disc 1"`.)*
3. **`ShowDir` & `SeasonDir` paths**:
   - Reuse existing `MediaFileInfo.DirectoryPath` as `SeasonDir` (no redundant field on `MediaFileInfo`); add only `ShowDir string` on `MediaFileInfo`.
   - Derivation:
     - When `Season != ""`: if `filepath.Base(DirectoryPath)` matches `seasonRe`/`specialsRe`, `ShowDir = filepath.Dir(DirectoryPath)`; else `ShowDir = DirectoryPath` (flat `Show Name / Show.S01E01.mkv`). *(Known limitation: a show folder literally named `S01` with flat episodes maps `ShowDir` to its parent.)*
     - When `Season == ""` (Movie): `ShowDir = DirectoryPath`.
   - Expose `ShowDir` (`json:"showDir"`) and `SeasonDir` (`json:"seasonDir"`, mapped from `DirectoryPath`) on `MediaItemDto` in `app.go`.

### 2. Consistent Folder Reveal on Windows (`platform_windows.go`)
- Update `openPlatformExplorer(path string)` to check `fi, err := os.Stat(path)`:
  - If `fi.IsDir()` → `exec.Command("explorer.exe", path).Start()` (opens the Show/Season folder directly, matching `platform_linux.go` and `platform_other.go`).
  - Else (file) → `exec.Command("explorer.exe", "/select,", path).Start()` (highlights the file in its parent folder).

---

## Target File Layout

```text
media/
├── media.go              # Updated extractTitlesAndSeason, specialsRe, ShowDir on MediaFileInfo
└── media_test.go         # Unit tests for all folder layouts, single-show/season roots, ShowDir/SeasonDir

app.go                    # Expose showDir & seasonDir on MediaItemDto
platform_windows.go       # Branch on fi.IsDir() in openPlatformExplorer (open dir vs /select file)

frontend/dist/
├── index.html            # View selector (Flat List / Grouped by Show) + Expand/Collapse All button
├── style.css             # .row-group-show, .row-group-season, .row-group-episode, .badge-mixed, chevron
└── app.js                # Grouping engine, expand/collapse state, all-column sort, natural ep sort, data-path
```

---

## Frontend Design (`frontend/dist/`)

### 1. Toolbar Controls (`index.html`)
Inside `#mediaTab .table-toolbar .filter-group`, alongside **Codec** and **Resolution**:
- **View selector** (`#mediaViewMode`, `onchange="onMediaViewModeChange()"`):
  - `flat` — `Flat List` (default)
  - `grouped` — `Grouped (Show → Season)`
- **Expand / Collapse All button** (`#btnToggleExpandAll`, visible only when `grouped` is active): expands or collapses all visible shows and seasons. *(Note: collapsed-by-default keeps initial DOM small; Expand All on very large 5k+ episode libraries renders all rows via `innerHTML`, same as Flat mode.)*
- Extend `#mediaFilterInput` search filter to also match `m.season.toLowerCase().includes(query)` so searching `"s02"` works cleanly.

### 2. Grouping & Exhaustive Aggregation (`app.js`)
Grouping operates on `currentMediaFiltered` (after **Codec**, **Resolution**, and **Search** filters have run):

1. **Authoritative Group Keys**:
   - **TV episodes** (`m.season !== ""`):
     - `showKey`: `(m.showDir || m.title).trim().toLowerCase()` (collision-proof across different directories).
     - `seasonKey`: `m.season` (`S00`, `S01`, `S02`, …).
     - Order-independent determinism: pick each group's display `title`, `showDir`, and `seasonDir` from the episode with the **lexicographically smallest `fullPath`** (independent of client-side column sort).
   - **Standalone movies** (`m.season === ""`): rendered as normal top-level movie rows alongside Show groups (mixed `Movies + TV` folders work seamlessly).
2. **Exhaustive Codec Badge Decision Tree**:
   - `x264Count > 0 && (x265Count + otherCount) > 0` → `badge-mixed` listing all non-zero buckets (e.g., `Mixed: 14 x264 / 48 x265` or `Mixed: 10 x264 / 4 x265 / 2 other`).
   - `x264Count == total` → `badge-x264` (`x264`).
   - `x265Count == total` → `badge-x265` (`x265`).
   - `x265Count > 0 && otherCount > 0` (zero `x264`) → `badge-x265` (`x265 + N other`, preserving the "no x264 remaining" migrated signal).
   - Otherwise → `badge-other` (dominant codec).
3. **Other Aggregated Columns**:
   - **Resolution**: uniform label, or dominant resolution + ` (+N)` with full breakdown in `title` tooltip.
   - **Audio**: uniform audio display, or dominant + ` (+N)` tooltip.
   - **Size**: exact sum of episode `fileSize` (`formatBytes(totalSize)`).
   - **File Name column (group summary)**: `Est. savings: ~XX.X GB` when `x264Bytes > 0`, `All HEVC ✓` when `x264Count == 0 && x265Count > 0`, or `—` when all episodes are other codecs (e.g. AV1/VP9/Unknown).
4. **Complete Sort Mapping (All 6 Sortable Columns)**:
   - Top-level rows (Shows + standalone Movies):
     - `title` → `title` (`localeCompare`)
     - `season` → `seasonCount` (for Shows; `0` for Movies)
     - `videoCodec` → `x264Count` (tie-break by codec badge text)
     - `resolution` → dominant resolution label (`localeCompare`)
     - `audioDisplay` → dominant audio display (`localeCompare`)
     - `fileSize` → aggregated `totalSize`
   - **Seasons inside a Show**: always sorted naturally ascending (`S00`, `S01`, `S02`, …).
   - **Episodes inside a Season**: sorted by parsed episode number matching `/[sS]\d{1,2}[eE](\d{1,3})/` or `/\b\d{1,2}x(\d{1,3})\b/` ascending; unparseable filenames sort **after** parsed ones (`Infinity`) ordered by `fileName.localeCompare(b, undefined, { numeric: true })`.
5. **Expand / Collapse State & Safe `data-path` Actions**:
   - `expandedShows = new Set()` keyed by `showKey` alone.
   - `expandedSeasons = new Set()` keyed by `${showKey}\x00${seasonKey}` (NUL delimiter prevents collisions with titles containing `::`).
   - Preserve both sets across filter/sort changes; clear both when a new media scan completes.
   - Clicking a Show or Season row toggles expansion.
   - **Row actions**: Show and Season rows render `📂 Reveal` only; Episode and standalone Movie rows render `📂 Reveal` + `▶ Play`. All action buttons use `data-path="${escapeHtml(path)}"` + `event.stopPropagation()` (fixing the existing single-quote path bug in the Media tab; Disk tab inline `onclick` quote escaping is an out-of-scope follow-up).
   - **CSV Export**: `ExportX264Csv` remains flat-row over `a.cachedMedia` regardless of view mode, automatically picking up the improved `Title`/`Season` values.

### 3. Visual Hierarchy (`style.css`)
- `.row-group-show`: elevated slate background (`#1e293b`), bold show title, clickable cursor, chevron (`▶` / `▼`), subtle `.group-meta` count pill (`5 seasons • 62 eps`).
- `.row-group-season`: indented (`padding-left: 28px`), chevron + `📁 S01`, episode count pill.
- `.row-group-episode`: indented (`padding-left: 52px`) with subtle left border accent.
- `.badge-mixed`: amber pill (`background: #451a03; color: #fcd34d; border: 1px solid #b45309;`).

---

## Verification Plan

1. **Go Unit Tests (`media/media_test.go`)**:
   - `TestExtractTitlesAndSeasonAndDirs`:
     - Standard `Show / Season 1 / ep.mkv` → `Season == "S01"` (regression check), `ShowDir`, `SeasonDir`.
     - Variants: `Season_02`, `Season.3`, `S4`, `S.5`, `S_6`, `Specials` (`S00`).
     - Arbitrary nesting: `Media / TV / Breaking Bad / Season 04 / ep.mkv` → `Title == "Breaking Bad"`, `Season == "S04"`.
     - Single Show folder as root: root = `...\Breaking Bad`, file = `Season 01\ep.mkv` → `Title == "Breaking Bad"`, `Season == "S01"`.
     - Single Season folder as root: root = `...\Breaking Bad\Season 01`, file = `ep.mkv` → `Title == "Breaking Bad"`, `Season == "S01"`.
     - Flat show: `Show / Show.S01E105.mkv` → `Season == "S01"`, `ShowDir == SeasonDir`.
     - Movie: `Inception (2010) / Inception.mkv` → `Season == ""`, `ShowDir == DirectoryPath`.
   - Existing `TestCacheDifferentRootFolderRecomputesTitle` stays green unchanged.
2. **Build & Regression Checks**:
   - `go vet ./...`
   - `go test -race -v ./...`
   - `wails build -s -o DiskMediaAnalyzer.exe`
3. **Manual UI Verification**:
   - Toggle **Flat List ↔ Grouped (Show → Season)**, test **Expand / Collapse All**, filter by `x264 only` + `S02` search, sort by all 6 columns, and click `📂 Reveal` on Show, Season, and Episode rows (verifying directories open directly in Explorer on Windows).
