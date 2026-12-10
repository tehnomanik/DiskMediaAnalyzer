//go:build !windows

package scanner

import "os"

// readDirUnsorted enumerates immediate entries of dir without sorting using os.File.ReadDir(-1).
// Entries read prior to a mid-enumeration error are still delivered via cb;
// any error is returned solely so the caller increments SkippedDirs and continues.
func readDirUnsorted(dir string, cb DirEntryCallback) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()

	entries, readErr := f.ReadDir(-1)
	for _, d := range entries {
		isSymlink := d.Type()&os.ModeSymlink != 0
		isDir := d.IsDir()
		var size int64
		if !isDir && !isSymlink {
			if info, err := d.Info(); err == nil {
				size = info.Size()
			}
		}
		cb(d.Name(), size, isDir, isSymlink)
	}
	return readErr
}

// ReadDirUnsortedWithModTime enumerates immediate entries of dir without sorting,
// providing size and modification time (via d.Info() lstat on Unix) and symlink status.
func ReadDirUnsortedWithModTime(dir string, cb DirEntryModTimeCallback) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()

	entries, readErr := f.ReadDir(-1)
	for _, d := range entries {
		isSymlink := d.Type()&os.ModeSymlink != 0
		isDir := d.IsDir()
		var size int64
		var modTimeNano int64
		if !isDir && !isSymlink {
			if info, err := d.Info(); err == nil {
				size = info.Size()
				modTimeNano = info.ModTime().UnixNano()
			}
		}
		cb(d.Name(), size, modTimeNano, isDir, isSymlink)
	}
	return readErr
}
