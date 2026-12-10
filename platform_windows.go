//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"

	"DiskMediaAnalyzer/media"
	"golang.org/x/sys/windows"
)

func getPlatformDrives() []DriveInfo {
	var drives []DriveInfo

	for c := 'A'; c <= 'Z'; c++ {
		root := fmt.Sprintf("%c:\\", c)
		var freeBytesAvailable, totalNumberOfBytes, totalNumberOfFreeBytes uint64

		pRoot, err := windows.UTF16PtrFromString(root)
		if err != nil {
			continue
		}

		err = windows.GetDiskFreeSpaceEx(pRoot, &freeBytesAvailable, &totalNumberOfBytes, &totalNumberOfFreeBytes)
		if err == nil && totalNumberOfBytes > 0 {
			usedBytes := totalNumberOfBytes - totalNumberOfFreeBytes
			pct := float64(usedBytes) / float64(totalNumberOfBytes) * 100.0

			drives = append(drives, DriveInfo{
				Name:         fmt.Sprintf("%c:", c),
				Path:         root,
				TotalBytes:   totalNumberOfBytes,
				FreeBytes:    totalNumberOfFreeBytes,
				TotalDisplay: media.FormatBytes(int64(totalNumberOfBytes)),
				FreeDisplay:  media.FormatBytes(int64(totalNumberOfFreeBytes)),
				PercentUsed:  pct,
			})
		}
	}

	return drives
}

func openPlatformExplorer(path string) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	if fi.IsDir() {
		exec.Command("explorer.exe", path).Start()
		return
	}
	exec.Command("explorer.exe", "/select,", path).Start()
}

func openPlatformFile(path string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	exec.Command("cmd", "/c", "start", "", path).Start()
}
