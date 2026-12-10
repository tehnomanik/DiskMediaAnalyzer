//go:build darwin

package scanner

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

var (
	darwinDriveCache    sync.Map // map[string]DriveClass
	diskutilUnavailable atomic.Bool
)

func classifyDrive(rootPath string) (DriveClass, int) {
	var stfs unix.Statfs_t
	if err := unix.Statfs(rootPath, &stfs); err != nil {
		return DriveDefault, workersDefault
	}

	// On macOS, the kernel clears MNT_LOCAL for all remote mounts (SMB, NFS, AFP, WebDAV).
	if (stfs.Flags & unix.MNT_LOCAL) == 0 {
		return DriveNetwork, workersNetwork
	}

	// unix.ByteSliceToString stops at the first NUL byte.
	dev := unix.ByteSliceToString(stfs.Mntfromname[:])
	if !strings.HasPrefix(dev, "/dev/disk") {
		return DriveDefault, workersDefault
	}

	if cached, ok := darwinDriveCache.Load(dev); ok {
		cls := cached.(DriveClass)
		return cls, workersForClass(cls)
	}

	if diskutilUnavailable.Load() {
		return DriveDefault, workersDefault
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cls := detectDarwinDeviceClass(ctx, dev)
	darwinDriveCache.Store(dev, cls)
	return cls, workersForClass(cls)
}

func detectDarwinDeviceClass(ctx context.Context, dev string) DriveClass {
	out, err := runDiskutilPlist(ctx, dev)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			diskutilUnavailable.Store(true)
		}
		return DriveDefault
	}

	info := parseDiskutilPlist(out)
	if !info.HasSolidState {
		parent := info.APFSPhysicalStore
		if parent == "" {
			parent = info.ParentWholeDisk
		}
		if parent != "" && parent != dev && "/dev/"+parent != dev {
			if out2, err2 := runDiskutilPlist(ctx, parent); err2 == nil {
				info = parseDiskutilPlist(out2)
			}
		}
	}

	if !info.HasSolidState {
		return DriveDefault
	}
	if info.SolidState {
		return DriveSSD
	}
	return DriveHDD
}

func runDiskutilPlist(ctx context.Context, target string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "diskutil", "info", "-plist", target)
	return cmd.Output()
}

func workersForClass(cls DriveClass) int {
	switch cls {
	case DriveNetwork:
		return workersNetwork
	case DriveHDD:
		return workersHDD
	case DriveSSD:
		return ssdWorkerCount()
	default:
		return workersDefault
	}
}
