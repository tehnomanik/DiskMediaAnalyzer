//go:build linux

package scanner

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Linux filesystem magic numbers (from uapi/linux/magic.h, plus out-of-tree LUSTRE_SUPER_MAGIC).
// Defined locally as uint32 so uint32(st.Type) matches identically across 32-bit and 64-bit Linux.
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

func classifyDrive(rootPath string) (driveClass, int) {
	resolved := rootPath
	if eval, err := filepath.EvalSymlinks(rootPath); err == nil {
		resolved = eval
	} else {
		resolved = filepath.Clean(rootPath)
	}

	var stfs unix.Statfs_t
	if err := unix.Statfs(resolved, &stfs); err != nil {
		return driveDefault, workersDefault
	}

	fsType := uint32(stfs.Type)
	switch fsType {
	case fsMagicCIFS, fsMagicSMB2, fsMagicNFS, fsMagic9P, fsMagicCeph, fsMagicAFS, fsMagicLustre:
		return driveNetwork, workersNetwork
	}

	var mountEntries []mountInfoEntry
	loadMounts := func() []mountInfoEntry {
		if mountEntries == nil {
			if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
				mountEntries = parseMountInfo(string(data))
			} else {
				mountEntries = []mountInfoEntry{}
			}
		}
		return mountEntries
	}

	if fsType == fsMagicFUSE {
		entry, ok := matchMountInfo(resolved, loadMounts())
		if !ok {
			return driveDefault, workersDefault
		}
		if isRemoteFUSE(entry.FSType) {
			return driveNetwork, workersNetwork
		}
		if !isLocalBlockFUSE(entry.FSType) {
			// Bare "fuse" or unknown "fuse.*" falls back safely to default.
			return driveDefault, workersDefault
		}
	}

	var st unix.Stat_t
	if err := unix.Stat(resolved, &st); err != nil {
		return driveDefault, workersDefault
	}

	major := unix.Major(uint64(st.Dev))
	minor := unix.Minor(uint64(st.Dev))

	// Btrfs subvolumes and ZFS datasets report synthetic major == 0.
	if major == 0 {
		entry, ok := matchMountInfo(resolved, loadMounts())
		if !ok {
			return driveDefault, workersDefault
		}
		src := entry.Source
		if strings.HasPrefix(src, "UUID=") {
			src = filepath.Join("/dev/disk/by-uuid", strings.TrimPrefix(src, "UUID="))
		} else if strings.HasPrefix(src, "LABEL=") {
			src = filepath.Join("/dev/disk/by-label", strings.TrimPrefix(src, "LABEL="))
		}
		if !strings.HasPrefix(src, "/") {
			// Non-device source (overlay, rootfs, none, etc.)
			return driveDefault, workersDefault
		}
		var devSt unix.Stat_t
		if err := unix.Stat(src, &devSt); err != nil {
			return driveDefault, workersDefault
		}
		major = unix.Major(uint64(devSt.Rdev))
		minor = unix.Minor(uint64(devSt.Rdev))
		if major == 0 {
			return driveDefault, workersDefault
		}
	}

	rotational, ok := resolveSysfsRotational("/sys", major, minor)
	if !ok {
		return driveDefault, workersDefault
	}
	if rotational {
		return driveHDD, workersHDD
	}
	return driveSSD, ssdWorkerCount()
}
