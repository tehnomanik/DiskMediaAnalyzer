//go:build !windows && !linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
)

func getPlatformDrives() []DriveInfo {
	return []DriveInfo{
		{
			Name:         "Root (/)",
			Path:         "/",
			TotalDisplay: "N/A",
			FreeDisplay:  "N/A",
			PercentUsed:  0,
		},
	}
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
	exec.Command("open", target).Start()
}

func openPlatformFile(path string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	exec.Command("open", path).Start()
}
