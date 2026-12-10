# Cross-Platform Drive Detection Implementation Plan (Linux & macOS)

## Goal

Extend drive-type-aware worker sizing (`RecommendedWorkers`) from Windows to **Linux** and **macOS** so network shares (SMB/NFS/SSHFS/AFP), rotational HDDs, and SSD/NVMe drives automatically use optimal concurrency — with **no root privileges**, **no CGO**, and **safe fallbacks** on every platform.

---

## Shared Concurrency Policy & Pure Parsers (`scanner/drive.go`, `scanner/drive_common.go`)

Centralize worker constants, classification enum, and SSD clamping in platform-neutral `scanner/drive.go`, and place all OS-independent helpers (pure parsers + `sysfsRoot`-parameterized `resolveSysfsRotational`) in untagged `scanner/drive_common.go` so `scanner/drive_test.go` compiles and runs on **Windows, Linux, and macOS**:

```go
type driveClass uint8

const (
    driveDefault driveClass = iota
    driveNetwork
    driveHDD
    driveSSD
)

const (
    workersNetwork = 4 // SMB / NFS / AFP / SSHFS / remote mounts
    workersHDD     = 6 // Rotational hard drives
    workersDefault = 8 // Removable, optical, virtual, or unknown storage
)

func ssdWorkerCount() int {
    w := runtime.GOMAXPROCS(0) * 2
    if w < 8 {
        return 8
    }
    if w > 32 {
        return 32
    }
    return w
}
```

Each platform file implements `classifyDrive(rootPath string) (driveClass, int)`, and `RecommendedWorkers(rootPath string) int` simply returns the worker count (retaining `driveClass` for tests and diagnostics).

### Target File Layout

```text
scanner/
├── drive.go              # Shared driveClass, worker constants, ssdWorkerCount(), RecommendedWorkers()
├── drive_common.go       # Untagged OS-independent helpers: parseMountInfo, unescapeMountField, isRemoteFUSE, resolveSysfsRotational, parseDiskutilPlist
├── drive_windows.go      # //go:build windows (thin wrapper implementing classifyDrive)
├── drive_linux.go        # //go:build linux (thin statfs + /proc/self/mountinfo + sysfs wrapper)
├── drive_darwin.go       # //go:build darwin (thin statfs MNT_LOCAL + cached diskutil info -plist wrapper)
├── drive_other.go        # //go:build !windows && !linux && !darwin (returns driveDefault / workersDefault)
├── drive_test.go         # Untagged cross-platform unit tests for all pure parsers
├── drive_linux_test.go   # //go:build linux runtime smoke test
└── drive_darwin_test.go  # //go:build darwin runtime smoke test
```

> **Platform tag notes:**
> - `//go:build linux` targets desktop Linux (Android is not a Wails v2 target).
> - `drive_other.go` (`!windows && !linux && !darwin`) returns `workersDefault` (`8`) for BSD/other Unixes (previously `ssdWorkerCount()`, changed to a conservative default for unknown storage).
> - *Out-of-scope follow-up:* adding `platform_darwin.go` for macOS UI drive enumeration (currently handled by `platform_other.go`).

---

## Linux Design (`scanner/drive_linux.go`, `//go:build linux`)

Uses `golang.org/x/sys/unix` (already in `go.mod`) plus `/proc/self/mountinfo` and `/sys/dev/block` — zero external commands, zero root privileges, zero CGO.

### Step 1: Detect Network / Remote Filesystems → `driveNetwork` (`4`)
1. Call `unix.Statfs(rootPath, &st)` and truncate to `fsType := uint32(st.Type)`.
   - *(Why `uint32` instead of `uint64`? On 32-bit Linux `386`/`arm`, `Statfs_t.Type` is `int32`; `0xFF534D42` is negative and `uint64(st.Type)` would sign-extend to `0xFFFFFFFFFF534D42`. Truncating to `uint32` preserves the exact 32-bit bit pattern across `int32`, `uint32`, and `int64`.)*
2. Define Linux filesystem magic constants locally as `uint32` (from `uapi/linux/magic.h`, plus out-of-tree `LUSTRE_SUPER_MAGIC`; defined locally for cross-arch type consistency even where `x/sys/unix` also exports some):
   ```go
   const (
       fsMagicCIFS   uint32 = 0xFF534D42 // CIFS_MAGIC_NUMBER
       fsMagicSMB2   uint32 = 0xFE534D42 // SMB2_MAGIC_NUMBER
       fsMagicNFS    uint32 = 0x00006969 // NFS_SUPER_MAGIC
       fsMagic9P     uint32 = 0x01021997 // V9FS_MAGIC (QEMU/WSL/9P)
       fsMagicCeph   uint32 = 0x00C36400 // CEPH_SUPER_MAGIC
       fsMagicAFS    uint32 = 0x5346414F // AFS_SUPER_MAGIC
       fsMagicLustre uint32 = 0x0BD00BD0 // LUSTRE_SUPER_MAGIC (out-of-tree)
       fsMagicFUSE   uint32 = 0x65735546 // FUSE_SUPER_MAGIC
   )
   ```
   - If `fsType` matches `CIFS`, `SMB2`, `NFS`, `9P`, `Ceph`, `AFS`, or `Lustre` → return `(driveNetwork, workersNetwork)`.
   - If `fsType == fsMagicFUSE`: inspect `/proc/self/mountinfo` (longest-prefix mount-point match):
     - Known remote FUSE (`fuse.sshfs`, `fuse.rclone`, `fuse.gvfsd-fuse`, `fuse.s3fs`, `fuse.smbnetfs`, `fuse.glusterfs`, `fuse.mountpoint-s3`, `fuse.juicefs`) → `(driveNetwork, workersNetwork)`.
     - Local block FUSE (`fuseblk`, `fuse.ntfs-3g`) → proceed to Step 2.
     - Bare `fuse` or unknown `fuse.*` → return `(driveDefault, workersDefault)` (`8`).

### Step 2: Detect Rotational HDD vs SSD/NVMe → `driveHDD` (`6`) vs `driveSSD` (`8–32`)
1. Call `unix.Stat(rootPath, &st)` and extract `major := unix.Major(uint64(st.Dev))`, `minor := unix.Minor(uint64(st.Dev))`.
2. **Btrfs / ZFS / synthetic device handling (`major == 0`)**:
   - Btrfs subvolumes and ZFS datasets report synthetic `major == 0`, so `/sys/dev/block/0:<minor>` does not exist.
   - Look up the longest-prefix mount entry for `rootPath` in `/proc/self/mountinfo`:
     - Parse each line by splitting on `" - "` (required because optional tag fields before `-` have variable length):
       - Before `-`: mount point is field index `4` (5th space-separated field).
       - After `-`: `fstype` is field index `0`, `mountSource` is field index `1`.
     - Unescape all 4 kernel octal escapes (`\040` space, `\011` tab, `\012` newline, `\134` backslash) in both mount point and mount source.
     - Resolve `UUID=<id>` via `/dev/disk/by-uuid/<id>` and `LABEL=<lbl>` via `/dev/disk/by-label/<lbl>`.
     - Call `unix.Stat` on the resolved block device path to get `major = unix.Major(uint64(devStat.Rdev))`, `minor = unix.Minor(uint64(devStat.Rdev))`.
     - If `mountSource` is a non-device (`overlay`, `rootfs`, `none`) or `unix.Stat` fails → return `(driveDefault, workersDefault)` (`8`).
3. **Resolve `queue/rotational` in sysfs (`resolveSysfsRotational(sysfsRoot, major, minor)`)**:
   - Evaluate `<sysfsRoot>/dev/block/<major>:<minor>` via `filepath.EvalSymlinks`:
     1. **Check `<devDir>/slaves/` first**: If `slaves/` exists and is non-empty (LVM, LUKS `dm-*`, RAID `md*`), evaluate each slave's rotational flag (checking `<slave>/queue/rotational` and, for partition slaves where `queue/` lives on the parent disk, `<slave>/../queue/rotational`). If **any** slave reports `"1"` → rotational (`true`); if all readable slaves report `"0"` → non-rotational (`false`); if no slave is readable, fall through to Step 2. *(Checking `slaves/` first prevents stale `dm-*` `queue/rotational` values from shadowing the real backing disks.)*
     2. **Direct `<devDir>/queue/rotational`**: Works for whole disks (`sda`, `nvme0n1`).
     3. **Parent `<devDir>/../queue/rotational`**: Partitions (e.g., `nvme0n1p2`, `sda1`) have `/sys/dev/block/<maj>:<min>` symlinks, but lack a `queue/` subdirectory of their own — `queue/rotational` lives on their parent disk directory.
     4. If none readable → return `(driveDefault, workersDefault)` (`8`).
   - Result mapping: `"1"` → `(driveHDD, workersHDD)`; `"0"` → `(driveSSD, ssdWorkerCount())`.

---

## macOS Design (`scanner/drive_darwin.go`, `//go:build darwin`)

Uses `golang.org/x/sys/unix` (`Statfs`) + cached, timeout-bounded `diskutil info -plist` — zero root privileges, zero CGO.

### Step 1: Detect Network / Remote Mounts → `driveNetwork` (`4`)
1. Call `unix.Statfs(rootPath, &st)`.
2. Check `(st.Flags & unix.MNT_LOCAL) == 0`:
   - On macOS, the kernel clears `MNT_LOCAL` for all remote filesystems (SMB, NFS, AFP, WebDAV). If cleared → return `(driveNetwork, workersNetwork)`.

### Step 2: Detect HDD vs SSD/NVMe → `driveHDD` (`6`) vs `driveSSD` (`8–32`)
1. Extract the mount device from `st.Mntfromname` via `unix.ByteSliceToString(st.Mntfromname[:])` *(which slices at the first `\x00` byte; never use raw `string(st.Mntfromname[:])`)*.
   - If it does not start with `/dev/disk` → return `(driveDefault, workersDefault)`.
2. **Per-device cache (`sync.Map`) + negative caching**: Check cache keyed by device path so repeated scans don't re-exec `diskutil`. Cache fallback `(driveDefault, workersDefault)` results on failure/timeout as well (and set a global `atomic.Bool` if `diskutil` is not found in `PATH`) so broken/slow drives never re-pay the 2 s timeout on subsequent scans.
3. **Locale-independent `diskutil info -plist <device>`** with a **2 s total timeout** (`context.WithTimeout(context.Background(), 2*time.Second)`):
   - Parse the XML plist (`parseDiskutilPlist` in `drive_common.go`) using an `encoding/xml` **token-based scanner** (`xml.NewDecoder` — needed because Apple plists use sibling `<key>`/`<value>` pairs and nested `<array><dict>` structures that flat struct tags cannot decode):
     - `<key>SolidState</key><true/>` → `(driveSSD, ssdWorkerCount())`.
     - `<key>SolidState</key><false/>` → `(driveHDD, workersHDD)`.
   - **APFS synthesized container follow-up**: If `<key>SolidState</key>` is absent on an APFS volume, extract the first `<key>APFSPhysicalStore</key><string>...</string>` inside `<key>APFSPhysicalStores</key>` (falling back to `<key>ParentWholeDisk</key><string>...</string>` if present) and run **at most one** follow-up `diskutil info -plist <parent>` within the remaining 2 s budget.
   - Store the resolved result (including fallback on error, timeout, or missing key) in the per-device cache.

---

## Edge Cases & Safety Guarantees

- **Nonexistent / unstat-able paths**: If `Statfs`/`Stat` fails, immediately return `(driveDefault, workersDefault)` (`8`) and let `ScanTreeParallel` report the root read error cleanly.
- **Hung hard-NFS mounts on Linux**: `unix.Statfs` can block on a dead hard-mounted NFS server (accepted risk — the scan itself would also block on that mount).
- **Symlinked `rootPath`**: Resolve via `filepath.EvalSymlinks` before `/proc/self/mountinfo` prefix matching (falling back to `filepath.Clean`).
- **Mount-point prefix matching**: Match strictly on path-segment boundaries (`/mnt/data` matches `/mnt/data` and `/mnt/data/movies`, **not** `/mnt/data2`), with `/` as lowest-priority fallback.

---

## Verification Plan

1. **Cross-platform unit tests (`scanner/drive_test.go`, runs on Windows, Linux, and macOS)**:
   - **Mountinfo parser**: Variable optional fields before `" - "`, longest-prefix & segment-boundary matching (`/mnt/data` vs `/mnt/data2`), all 4 octal escapes (`\040`, `\011`, `\012`, `\134`) in mount point and source, remote FUSE (`fuse.sshfs`, `fuse.glusterfs`) vs local FUSE (`fuseblk`, `fuse.ntfs-3g`) vs bare `fuse`, and Btrfs/UUID/LABEL/overlay sources.
   - **Sysfs rotational resolver**: Synthetic temp sysfs tree covering `slaves/` checked *before* direct `queue/rotational` (stale `dm-0` `"1"` overridden by SSD slaves `"0"`, mixed SSD+HDD slaves → `"1"`, unreadable `slaves/` falling through to direct `queue/rotational`), partition slaves (`../queue/rotational`), whole disks, partitions, and missing files.
   - **macOS `diskutil info -plist` parser**: Sample XML plists for internal NVMe (`<true/>`), external USB HDD (`<false/>`), APFS volume omitting `SolidState` with nested `<key>APFSPhysicalStores</key><array><dict><key>APFSPhysicalStore</key><string>disk0s3</string></dict></array>` follow-up, and malformed/empty output.
2. **OS-specific runtime smoke tests**:
   - `scanner/drive_linux_test.go` (`//go:build linux`): Call `RecommendedWorkers("/")` and `RecommendedWorkers(t.TempDir())`, asserting result is in `{4, 6}` or `[8, 32]` without panicking.
   - `scanner/drive_darwin_test.go` (`//go:build darwin`): Same runtime smoke check on `/` and `t.TempDir()`.
3. **Cross-compilation & `go vet` matrix (from Windows)**:
   - `GOOS=linux GOARCH=amd64 go vet ./scanner/... && GOOS=linux GOARCH=amd64 go build ./...`
   - `GOOS=linux GOARCH=386 go vet ./scanner/... && GOOS=linux GOARCH=386 go build ./...`
   - `GOOS=linux GOARCH=arm64 go vet ./scanner/... && GOOS=linux GOARCH=arm64 go build ./...`
   - `GOOS=darwin GOARCH=amd64 go vet ./scanner/... && GOOS=darwin GOARCH=amd64 go build ./...`
   - `GOOS=darwin GOARCH=arm64 go vet ./scanner/... && GOOS=darwin GOARCH=arm64 go build ./...`
4. **Windows regression check**:
   - `go vet ./...` and `go test -race -v ./...`.
