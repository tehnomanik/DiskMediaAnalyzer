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
	darwinDriveCache    sync.Map // map[string]driveClass
	diskutilUnavailable atomic.Bool
)

func classifyDrive(rootPath string) (driveClass, int) {
	var stfs unix.Statfs_t
	if err := unix.Statfs(rootPath, &stfs); err != nil {
		return driveDefault, workersDefault
	}

	// On macOS, the kernel clears MNT_LOCAL for all remote mounts (SMB, NFS, AFP, WebDAV).
	if (stfs.Flags & unix.MNT_LOCAL) == 0 {
		return driveNetwork, workersNetwork
	}

	// unix.ByteSliceToString stops at the first NUL byte.
	dev := unix.ByteSliceToString(stfs.Mntfromname[:])
	if !strings.HasPrefix(dev, "/dev/disk") {
		return driveDefault, workersDefault
	}

	if cached, ok := darwinDriveCache.Load(dev); ok {
		cls := cached.(driveClass)
		return cls, workersForClass(cls)
	}

	if diskutilUnavailable.Load() {
		return driveDefault, workersDefault
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cls := detectDarwinDeviceClass(ctx, dev)
	darwinDriveCache.Store(dev, cls)
	return cls, workersForClass(cls)
}

func detectDarwinDeviceClass(ctx context.Context, dev string) driveClass {
	out, err := runDiskutilPlist(ctx, dev)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			diskutilUnavailable.Store(true)
		}
		return driveDefault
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
		return driveDefault
	}
	if info.SolidState {
		return driveSSD
	}
	return driveHDD
}

func runDiskutilPlist(ctx context.Context, target string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "diskutil", "info", "-plist", target)
	return cmd.Output()
}

func workersForClass(cls driveClass) int {
	switch cls {
	case driveNetwork:
		return workersNetwork
	case driveHDD:
		return workersHDD
	case driveSSD:
		return ssdWorkerCount()
	default:
		return workersDefault
	}
}
