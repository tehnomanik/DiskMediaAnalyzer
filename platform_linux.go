//go:build linux

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"DiskMediaAnalyzer/media"
)

func getPlatformDrives() []DriveInfo {
	var drives []DriveInfo
	seen := make(map[string]bool)

	// Always inspect root "/"
	seen["/"] = true
	if d, ok := queryMount("/", "Root (/)"); ok {
		drives = append(drives, d)
	}

	// Also parse /proc/mounts to find mounted storage drives/partitions
	f, err := os.Open("/proc/mounts")
	if err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 3 {
				continue
			}
			device := fields[0]
			mountPoint := fields[1]
			fsType := fields[2]

			// Skip pseudo-filesystems and already inspected
			if seen[mountPoint] {
				continue
			}
			// Only include actual block devices (/dev/*) or network/fuse mounts
			isBlockDev := strings.HasPrefix(device, "/dev/")
			isStorageFs := fsType == "ext4" || fsType == "xfs" || fsType == "btrfs" || fsType == "vfat" || fsType == "ntfs" || fsType == "fuseblk" || fsType == "nfs" || fsType == "cifs"

			if !isBlockDev && !isStorageFs {
				continue
			}
			// Skip boot/efi/snap mounts if noisy
			if strings.HasPrefix(mountPoint, "/snap") || strings.HasPrefix(mountPoint, "/boot/efi") {
				continue
			}

			seen[mountPoint] = true
			name := filepath.Base(mountPoint)
			if name == "/" || name == "." {
				name = mountPoint
			}

			if d, ok := queryMount(mountPoint, name); ok {
				drives = append(drives, d)
			}
		}
	}

	return drives
}

func queryMount(path, name string) (DriveInfo, bool) {
	var stat syscall.Statfs_t
	err := syscall.Statfs(path, &stat)
	if err != nil {
		return DriveInfo{}, false
	}

	bsize := uint64(stat.Bsize)
	totalBytes := stat.Blocks * bsize
	freeBytes := stat.Bavail * bsize

	if totalBytes == 0 {
		return DriveInfo{}, false
	}

	usedBytes := totalBytes - freeBytes
	pct := float64(usedBytes) / float64(totalBytes) * 100.0

	return DriveInfo{
		Name:         name,
		Path:         path,
		TotalBytes:   totalBytes,
		FreeBytes:    freeBytes,
		TotalDisplay: media.FormatBytes(int64(totalBytes)),
		FreeDisplay:  media.FormatBytes(int64(freeBytes)),
		PercentUsed:  pct,
	}, true
}

func openPlatformExplorer(path string) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	target := path
	if !fi.IsDir() {
		target = filepath.Dir(path)
	}
	exec.Command("xdg-open", target).Start()
}

func openPlatformFile(path string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	exec.Command("xdg-open", path).Start()
}
