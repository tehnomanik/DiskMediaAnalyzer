# Media Scanner Optimization & Deep Codec Inspection Plan (`ScanMedia`)

## Goal

Make **Media Collection (`ScanMedia`)** significantly faster on **mechanical HDDs and SMB/NFS network shares** (much less I/O and no head thrashing), substantially more accurate on files requiring **deeper container inspection** (MKV `SeekHead` → distant `Tracks`, non-faststart/large-`moov` MP4s, and native `.ts`/`.m2ts` MPEG-TS), and responsive with **live progress, cancellation, and incremental rescan caching** — applying all lessons learned from `disk-scanner-optimization-plan.md` and `cross-platform-drive-detection-plan.md`.

> **Benchmarking note:** Speedups and codec-accuracy gains will be measured per phase against a real HDD/SMB library rather than assuming compounding multipliers.

---

## Current Bottlenecks & Accuracy Gaps (Baseline)

In `App.ScanMedia` (`app.go`) and `media.ReadMediaInfo` (`media/media.go`):
1. **Unconditional 512 KB head read per file (`ReadMediaInfo`)**: Every video file reads 512 KB upfront even when most MKV/AVI/small-MP4 headers fit in the first 64 KB. On a 2,000-file NAS/HDD library, that forces ~1 GB of upfront reads.
2. **Hardcoded `numWorkers = 8` (`App.ScanMedia`)**: Ignores storage medium. Eight concurrent random-read workers cause head thrashing on mechanical HDDs and oversubscribe slow SMB shares, while under-utilizing NVMe SSDs.
3. **Single-threaded, sorting discovery (`App.ScanMedia`)**: Phase 1 runs `filepath.WalkDir` (sorts every directory, no symlink/junction loop protection, no `FindFirstFileExW` on Windows, no cancellation) and blocks Phase 2 until every directory is walked.
4. **Container parsing & accuracy bugs**:
   - **MP4 `bytes.Index(headBuf, "moov")` false-positive (`parseMp4Accurate`)**: Substring matching `"moov"` inside `headBuf` can match compressed `mdat` payload on non-faststart MP4s, causing garbage parsing.
   - **Large-`moov` MP4 truncation (`parseMp4Accurate`)**: 4K/2h MP4 `moov` boxes frequently exceed 64 KB (and can reach 8–15 MB) due to `stsz`/`stco`/`ctts` sample tables. Truncating `moov` at 2–4 MB cuts off trailing audio `trak` boxes.
   - **MKV with attachments or trailing `Tracks` (`ReadMediaInfo`)**: Only reads 1.5 MB linearly (`512 KB + 1 MB`). MKVs with >1.5 MB of embedded fonts/cover art or trailing `Tracks` fail container parsing and fall back to filename regexes.
   - **MPEG-TS / M2TS (`.ts`, `.m2ts`)**: Listed in `IsVideoFile` with **zero container parser** — always fall back to filename regexes.
   - **Per-file megabyte allocations**: `extra := make([]byte, 1024*1024)` and `moovBuf := make([]byte, readSize)` allocate megabytes per file outside `sync.Pool`.
   - *(Known gap, out of scope for this plan: `.wmv` / ASF containers remain on filename fallback; native ASF header GUID parsing is a future follow-up.)*
5. **No incremental cache, progress, cancellation, or concurrency guard**:
   - Rescanning an unchanged NAS library re-opens every file from scratch.
   - No `context.Context` cancellation, no live progress events, no generation-ID / JS token guard against overlapping scans, and no explicit error reporting on invalid root paths.

---

## Target Architecture & File Layout

```text
scanner/
├── drive.go              # Export DriveClass (DriveDefault, DriveNetwork, DriveHDD, DriveSSD) + ClassifyDrive(path) DriveClass
├── readdir_*.go          # Additive ReadDirUnsortedWithModTime(dir, cb) (non-breaking; preserves existing ReadDirUnsorted)

media/
├── media.go              # MediaFileInfo, ProbeResult, probeReader(io.ReadSeeker), tiered ReadMediaInfo, pooled 64 KB & 256 KB buffers
├── mkv.go                # EBML SeekHead (<=1 secondary hop) -> targeted Tracks seek + structured TrackEntry parser
├── mp4.go                # Windowed 64 KB structural box-walker (moov/trak/tkhd/mdia/minf/stbl/stsd; skips stsz/stco/ctts)
├── mpegts.go             # Native 188-byte (.ts) & 192-byte (.m2ts) PSI PAT/PMT + 0x06 registration/DVB descriptor parser
├── avi.go                # Extracted AVI RIFF avih/vids/strf/auds parser
├── cache.go              # Bounded (100k) stat-keyed ProbeResult cache: (canonicalPath, size, modTimeNano) -> ProbeResult
├── scanner.go            # Pipelined discovery (following file symlinks, skipping dir symlinks) + drive-aware workers + progress/cancel
└── media_test.go         # Counting-reader I/O assertions, synthetic binary fixtures, fuzz targets, cache & -race tests
```

Also updated:
- `app.go` — Wire `ScanMedia(folder)`, `RescanMedia(folder)`, and `CancelMediaScan()` with `mediaGen` + `mediaCancel`, retain `mediaCache`, emit gen-gated `media:progress` events, and return `Cancelled` / `Error` / `CacheHits` on `MediaScanResult`.
- `frontend/dist/index.html`, `frontend/dist/app.js` — Bind **▶ Analyze Collection** → incremental `ScanMedia`, add **↻ Rescan** → `RescanMedia`, add **✕ Cancel** → `CancelMediaScan`, display live interim/final progress, and guard responses & progress events with monotonic `mediaScanToken` / `gen`.

---

## Technical Design

### 1. Storage-Aware Concurrency & Pipelined Discovery (`scanner/drive.go`, `media/scanner.go`)

1. **Export `scanner.DriveClass` & `scanner.ClassifyDrive(rootPath string) DriveClass`** (exporting only `DriveClass` — no misleading disk-worker `int`; `RecommendedWorkers` remains for `DiskScan`).
2. **Media-specific worker sizing (`mediaWorkers(class scanner.DriveClass) int`)**:
   | `DriveClass` | Media Workers | Discovery Mode | Rationale |
   | :--- | :---: | :--- | :--- |
   | **`DriveHDD`** | **2** | Single-threaded unsorted, depth-first | Prevents mechanical head thrashing; preserves directory locality |
   | **`DriveNetwork`** (SMB/NFS/AFP) | **4** | Single-threaded unsorted | Pipelines network RTT without saturating NAS I/O queues |
   | **`DriveSSD`** (NVMe/SATA) | **`clamp(GOMAXPROCS, 8, 16)`** | Parallel unsorted (bounded) | Saturates SSD random-read IOPS without excessive open file handles |
   | **`DriveDefault`** | **4** | Single-threaded unsorted | Safe default for USB drives, unknown mounts, or virtual disks |
3. **Additive `scanner.ReadDirUnsortedWithModTime(dir string, cb DirEntryModTimeCallback) error`**:
   - Keeps existing `ReadDirUnsorted` untouched (non-breaking).
   - Callback: `func(name string, size int64, modTimeNano int64, isDir bool, isSymlink bool)`.
   - **Syscall note**: On Windows, `LastWriteTime` comes free from `WIN32_FIND_DATAW` (zero extra syscalls). On Linux/macOS, `d.Info()` issues one `lstat` per entry (still far cheaper than open + read + parse).
   - **File symlink handling**: Skip **directory** symlinks/junctions (`isDir && isSymlink`) to prevent loops, but **follow file symlinks** (`!isDir && isSymlink` → `os.Stat` target to verify `!IsDir()` and read target `size`/`modTime`) so symlink-organized Plex/Jellyfin libraries do not regress.
4. **Pipelined streaming**: Push discovered video candidates directly into a bounded channel (`cap = workers * 4`) so header inspection begins immediately while discovery is still running.

---

### 2. Tiered I/O, Structural Completeness & Deep Container Inspection

#### A. Pooled Buffers & Structural Completion Gate (`media/media.go`)
- Maintain two `sync.Pool`s: **64 KB** (`headBufPool`) and **256 KB** (`deepBufPool`) — eliminating all per-file 512 KB / 1 MB / 2–4 MB heap allocations.
- Expose internal `probeReader(r io.ReadSeeker, ext string, fileSize int64) ProbeResult` so unit tests can wrap readers with a byte-counting `io.ReadSeeker` and assert exact I/O bounds.
- **Structural completion gate** (fixes silent/audio-less videos):
  - Never escalate to deep reads just because `AudioCodec == ""` (audio-less recordings have no audio track!).
  - Escalate **only** when the container's track table itself was not structurally reached/completed:
    - MKV: `tracksParsed == true` (reached end of `Tracks` element `0x1654AE6B`, or buffer exhausted after ≥1 `TrackEntry` if `Tracks` itself has unknown size).
    - MP4: `moovParsed == true` (walked all `trak` boxes in `moov`).
    - MPEG-TS: `pmtParsed == true` (parsed target PMT section).
    - AVI: `hdrlParsed == true` (parsed `avih` + `strl` stream headers).
- **Consistent multi-track selection policy (across MKV, MP4, and MPEG-TS)**:
  - **Video**: highest pixel area (`Width × Height`), preferring tracks with a known codec; ties → **first track** in container order.
  - **Audio**: highest `AudioChannels`; ties → **first track** in container order. When channel count is unavailable (e.g., MPEG-TS PMT without audio channel descriptors), use codec priority `TrueHD > DTS > E-AC3 > AC3 > FLAC > AAC > MPEG Audio`, ties → first track.

#### B. Deep MKV Inspection (`media/mkv.go`)
1. **Tier 1 (64 KB head)**: Parse `Segment` (`0x18538067`) data start offset (handling unknown-size `Segment` VINT all-1s `0x01FFFFFFFFFFFFFF`, common in streamed/recorded MKVs) and look for `Tracks` (`0x1654AE6B`). If found and structurally complete → done.
2. **Tier 2 (`SeekHead` → targeted seek)**: Parse `SeekHead` (`0x114D9B74`) entries (`Seek` `0x4DBB` → `SeekID` `0x53AB` + `SeekPosition` `0x53AC`):
   - If `SeekID == 0x1654AE6B` (`Tracks`) is found and `0 < segmentDataStart+pos < fileSize`, perform **one `Seek` + pooled 64 KB read** at `segmentDataStart + pos` and parse `Tracks`.
   - Support at most **1 secondary `SeekHead` hop** (`SeekID == 0x114D9B74`) for MKVs whose primary `SeekHead` points to a trailing `SeekHead`.
3. **Tier 3 (Tail fallback)**: If `Tracks` is still not found and `fileSize > 64 KB`, read one pooled **256 KB tail window** at `max(0, fileSize-256*1024)` and scan for `Tracks` (skipping past `Cues` if present). *(3 tiers total — worst-case I/O capped at ~384 KB even on malformed files.)*

#### C. Windowed Structural MP4 / MOV Inspection (`media/mp4.go`)
1. **Always walk top-level boxes structurally from offset 0** (fixes the baseline `bytes.Index(headBuf, "moov")` false-positive inside `mdat`), reusing the 64 KB `headBuf` bytes while `pos < len(headBuf)`.
2. **Handle all ISO BMFF box size encodings**:
   - `size == 1`: read 64-bit `largesize`.
   - `size == 0`: box extends to `parentEnd` (or `fileSize` at top level).
   - Reject corrupt boxes (`boxSize < headerLen` or `pos + boxSize > parentEnd`, max depth 8, max boxes 2048).
3. **64 KB sliding-window reader (`windowReader`)**:
   - Wrap `io.ReadSeeker` with a pooled 64 KB window buffer so adjacent box reads inside `moov` are pure memory slices (**0 syscalls / 0 SMB RTTs**), and `Seek`+read only fires when jumping past a large skipped box (like a 5 MB `stsz`) outside the current window.
4. **Descend selectively inside `moov`**:
   - Descend only into `moov` → `trak` → `tkhd` (dimensions) & `mdia` → `minf` → `stbl` → `stsd` (video FourCC/dimensions + audio `esds`/`dac3`/`dec3`/`dOps`/`dfLa`).
   - Skip `stts`, `stss`, `ctts`, `stsc`, `stsz`, `stz2`, `stco`, `co64`, `udta`, `meta`, `edts` by advancing `pos += boxSize`.
   - Even a 15 MB 4K `moov` resolves every video and audio track in **~1–2 window reads** instead of 50+ SMB RTTs or 4 MB truncation.

#### D. Native MPEG-TS / M2TS Inspection (`media/mpegts.go`)
1. **Packet stride detection**:
   - 188-byte `.ts`: sync byte `0x47` at `0, 188, 376`.
   - 192-byte `.m2ts` (4-byte TP_extra_header): sync byte `0x47` at `4, 196, 388`.
2. **PSI section mechanics**:
   - For each packet, parse `PID` (13 bits), `PUSI` (`payload_unit_start_indicator`, bit 6 of byte 1), and `adaptation_field_control` (bits 4–5 of byte 3):
     - If `afc & 0x10 == 0`: no payload, skip packet.
     - If `afc & 0x20 != 0`: skip `1 + adaptation_field_length` bytes.
     - If `PUSI` is set: skip `1 + pointer_field` bytes to reach PSI section start.
   - Validate `table_id` (`0x00` for PAT on PID `0x0000`; `0x02` for PMT on target `pmtPID`), bound strictly by `section_length` (12 bits, minus 4-byte CRC32).
   - **Multi-program policy**: Select the **first non-NIT program** (`program_number != 0`) from PAT, parse its PMT, and stop once that PMT is parsed (taking the first video stream and highest-priority audio stream).
   - Scan the 64 KB head buffer first; escalate once to a pooled **256 KB** read if PAT/PMT hasn't appeared yet.
3. **Stream type & descriptor mapping**:
   - **Dedicated `stream_type` values**:
     - Video: `0x1B` → `"x264"` *(H.264/AVC; kept consistent with MKV/MP4 UI & `IsX264()`)*, `0x24` → `"x265"` *(HEVC)*, `0x02` → `"MPEG2"`, `0xEA` → `"VC-1"` *(SMPTE RP 227 Blu-ray)*.
     - Audio: `0x0F`/`0x11` → `"AAC"`, `0x03`/`0x04` → `"MPEG Audio"`, `0x81` → `"AC3"`, `0x82`/`0x85` → `"DTS"`, `0x83` → `"TrueHD"`, `0x84`/`0x87` → `"E-AC3"`. *(Do **not** map `0x86` — `0x86` is SCTE-35 splice info in broadcast TS.)*
   - **Private PES `stream_type == 0x06` + ES descriptors** (required for DVB/broadcast & FFmpeg TS):
     - Parse `ES_info_length` descriptor loop:
       - `0x05` (`registration_descriptor`, case-insensitive 4-byte match): `'AC-3'` → `"AC3"`, `'EAC3'` → `"E-AC3"`, `'DTS1'`/`'DTS2'`/`'DTS3'`/`'DTSH'`/`'DTSE'` (SMPTE RA / ETSI TS 102 114) → `"DTS"`, `'MLP '` → `"TrueHD"`, `'VC-1'` → `"VC-1"`.
       - DVB audio descriptors: `0x6A` → `"AC3"`, `0x7A` → `"E-AC3"`, `0x7B` → `"DTS"`.

#### E. Safer Fallback Ordering
- Only run `detectFromBytes(headBuf, &media)` if structured container parsing did **not** structurally complete.
- Always run `extractTitlesAndSeason` + `supplementFromFilename` per scan (filling only still-unknown fields).

---

### 3. Bounded `ProbeResult` Cache (`media/cache.go`)

- **Cache only container-derived `ProbeResult`** (`VideoCodec`, `Width`, `Height`, `AudioCodec`, `AudioChannels`) — **never** `Title` or `Season`, because `Title`/`Season` depend on `rootFolder` (`filepath.Rel(rootFolder, path)`).
- Key: `cacheKey{Path string, Size int64, ModTimeNano int64}` (canonicalized via `scanner.NormalizeKey`).
- **Bound**: Cap at `100,000` entries using **halving eviction** (evict half the entries when full under `sync.RWMutex` write lock) to amortize cost and prevent unbounded memory growth across multiple libraries.
- **Explicit lifecycle**:
  - `ScanMedia(folder)`: reads from cache on matching `(path, size, modTime)` (0 file opens), populates cache on misses.
  - `RescanMedia(folder)`: **bypasses cache reads** for files in `folder` and **overwrites/repopulates** the cache with fresh `ProbeResult`s so the next incremental `ScanMedia` is fast.
  - *(Note: if a file is modified between discovery-stat and `os.Open`, it may be cached under the pre-write stat; it self-heals on the next scan when `size`/`modTime` differs.)*

---

### 4. Progress Events, Cancellation & UI Bindings (`app.go`, `frontend/dist/`)

- **Backend (`app.go`)**:
  - Add `mediaCancel context.CancelFunc`, `mediaGen uint64`, and `mediaCache *media.Cache` guarded by `a.mu`.
  - Starting `ScanMedia` / `RescanMedia` cancels any in-flight media scan, increments `mediaGen`, and only updates `a.cachedMedia` when `gen == a.mediaGen && ctx.Err() == nil`.
  - On root folder read error (nonexistent/inaccessible directory), return `MediaScanResult{Error: err.Error()}` without wiping `a.cachedMedia`.
  - Gate `media:progress` emissions on `a.mediaGen == gen` and include `gen` + `discoveryDone` in payload (`{ gen, discovered, analyzed, cacheHits, discoveryDone }`).
  - Sort final results deterministically by `(FileSize DESC, FullPath ASC)`.
- **Frontend (`frontend/dist/index.html`, `frontend/dist/app.js`)**:
  - **▶ Analyze Collection** → `ScanMedia(folder)` (incremental, uses cache).
  - **↻ Rescan** → `RescanMedia(folder)` (bypasses cache reads, repopulates fresh metadata).
  - **✕ Cancel** → `CancelMediaScan()` (visible during active scan).
  - Monotonic `mediaScanToken` drops stale responses; ignore `media:progress` events when not actively scanning; display `"Analyzing media... 142 analyzed (680 found so far)"` while `!discoveryDone`, switching to `"142 / 680"` once `discoveryDone == true`.

---

## Phased Rollout

| Phase | Scope & Inline Tests | Files |
| :--- | :--- | :--- |
| **Phase 1a** | Export `scanner.DriveClass` / `ClassifyDrive` + additive `ReadDirUnsortedWithModTime`; mechanically split `media/media.go` into `mkv.go`, `mp4.go`, `avi.go`; verify `go test ./...` passes | `scanner/drive.go`, `scanner/readdir_*.go`, `media/media.go`, `media/mkv.go`, `media/mp4.go`, `media/avi.go` |
| **Phase 1b** | 64 KB + 256 KB `sync.Pool`s, `probeReader`, structural completion gates, multi-track policy, and windowed 64 KB MP4 box-walker + **MP4, silent-video, corrupt & counting-reader tests** | `media/media.go`, `media/mp4.go`, `media/media_test.go` |
| **Phase 1c** | Deep MKV `SeekHead` (≤1 secondary hop, unknown-size `Segment`/`Tracks`) + 256 KB tail fallback + **MKV `SeekHead`, tail & counting-reader tests** | `media/mkv.go`, `media/media_test.go` |
| **Phase 1d** | Native MPEG-TS / M2TS PSI PAT/PMT + `0x06` descriptors + **TS/M2TS, DVB `0x06`, & `0x86` SCTE-35 negative tests** | `media/mpegts.go`, `media/media_test.go` |
| **Phase 2** | Pipelined `media/scanner.go` (drive-aware workers, follows file symlinks, skips dir symlinks) + bounded `ProbeResult` `media/cache.go` + **two-root cache, halving eviction & symlink tests** | `media/scanner.go`, `media/cache.go`, `media/media_test.go` |
| **Phase 3** | Wire `app.go` (`ScanMedia`, `RescanMedia`, `CancelMediaScan`, `mediaGen`, `media:progress`) + frontend (`mediaScanToken`, Rescan/Cancel buttons, interim progress) + **`App` `-race`/cancel/error tests, fuzz targets & benchmarks** | `app.go`, `frontend/dist/index.html`, `frontend/dist/app.js`, `app_test.go`, `media/media_test.go` |

---

## Verification & Benchmark Plan

1. **Container & I/O Assertions (`media/media_test.go`)**:
   - **Byte-count assertions** via counting `io.ReadSeeker`: assert fast-path MKV/MP4 reads `<= 64 KB`, and 5 MB `stsz` MP4 / 2.5 MB attachment MKV reads `<= 192 KB`.
   - **Audio-less video fast-path**: Silent MKV/MP4 stops structurally after Tier 1 (`<= 64 KB` read, zero deep-tier escalations).
   - **MKV `SeekHead` & trailing `Tracks`**: 3 MB MKV with `Tracks` at 2.5 MB via `SeekHead` (and secondary `SeekHead` hop), plus trailing `Tracks` without `SeekHead` (past `Cues`), plus unknown-size `Segment`.
   - **MP4 large `moov` & non-faststart**: 5 MB dummy `stsz` between video (`hev1` 4K) and audio (`ec-3` 5.1); non-faststart `moov` at EOF with `"moov"` decoy bytes inside `mdat`; `boxSize == 0` and `boxSize == 1` (64-bit).
   - **MPEG-TS (188-byte) & M2TS (192-byte)**: PAT + PMT with adaptation field + `pointer_field`, dedicated `0x1B`/`0x24`/`0x81`/`0x82`/`0x83`/`0x84`, DVB `0x06` + `registration_descriptor` (`AC-3`, `DTS1`, `MLP `) & DVB `0x6A`/`0x7A`/`0x7B`, and verify `0x86` (SCTE-35) is **not** misclassified as DTS.
   - **Corrupt / truncated containers**: Truncated headers, zero-length/overflowing box sizes, and invalid EBML varints never panic or loop infinitely.
2. **Cache, Symlink & Concurrency Tests (`media/media_test.go`, `app_test.go`)**:
   - **Different-`rootFolder` cache test**: Scan the same file under `E:\Movies\A` then `E:\Movies`, asserting cache hit on container probe **and** recomputed `Title`/`Season`.
   - **Cache invalidation & bound**: Miss on changed `size`/`modTime`; `RescanMedia` bypasses reads and repopulates; bounded cap enforced.
   - **File symlink preservation**: Symlinked video file is discovered and scanned; directory symlink loop is skipped.
   - **`go test -race -v ./...`**: Concurrent `ScanMedia` / `RescanMedia` / `CancelMediaScan` / `ExportX264Csv`, bad root path preserving `a.cachedMedia`, mid-scan cancellation preserving `a.cachedMedia`, and deterministic `(FileSize DESC, FullPath ASC)` ordering.
3. **Fuzzing, Benchmarks & Cross-OS**:
   - Fuzz targets: `FuzzParseMKV`, `FuzzParseMP4`, `FuzzParseMPEGTS` (`go test -fuzz=... -fuzztime=5s ./media`).
   - Benchmarks: `go test '-run=^$' '-bench=.' -benchmem ./media` verifying pooled 64 KB/256 KB reuse.
   - Cross-OS `go vet` & `go test -c` on `windows/amd64`, `linux/amd64`, `linux/386`, `darwin/arm64`.
