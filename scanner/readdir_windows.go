//go:build windows

package scanner

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modkernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procFindFirstFileExW = modkernel32.NewProc("FindFirstFileExW")
	procFindNextFileW    = modkernel32.NewProc("FindNextFileW")
)

const (
	findExInfoBasic        = 1
	findExSearchNameMatch  = 0
	findFirstExLargeFetch  = 0x2
	ioReparseTagMountPoint = 0xA0000003
	ioReparseTagSymlink    = 0xA000000C
)

// win32FindDataW matches the full C WIN32_FIND_DATAW struct (592 bytes).
// We cannot reuse windows.Win32finddata because Go's exported struct truncates
// FileName to [MAX_PATH-1] and AlternateFileName to [13].
type win32FindDataW struct {
	FileAttributes    uint32
	CreationTime      windows.Filetime
	LastAccessTime    windows.Filetime
	LastWriteTime     windows.Filetime
	FileSizeHigh      uint32
	FileSizeLow       uint32
	Reserved0         uint32 // Reparse tag when FILE_ATTRIBUTE_REPARSE_POINT is set
	Reserved1         uint32
	FileName          [260]uint16
	AlternateFileName [14]uint16
}

// buildWin32SearchPattern constructs a FindFirstFileExW search pattern ("...\*")
// with extended-length \\?\ or \\?\UNC\ prefixing when len(trimmed)+2 >= 248.
func buildWin32SearchPattern(dir string) string {
	trimmed := strings.TrimRight(dir, "\\/")
	if trimmed == "" {
		return "\\*"
	}

	// Already in extended-length or device namespace: never double-prefix.
	if strings.HasPrefix(trimmed, `\\?\`) || strings.HasPrefix(trimmed, `\\.\`) {
		return trimmed + `\*`
	}

	// Check threshold including the "\*" suffix.
	if len(trimmed)+2 >= 248 {
		if strings.HasPrefix(trimmed, `\\`) {
			// UNC path: \\server\share\... -> \\?\UNC\server\share\...\*
			return `\\?\UNC\` + trimmed[2:] + `\*`
		}
		// Drive path: C:\... -> \\?\C:\...\*
		return `\\?\` + trimmed + `\*`
	}

	return trimmed + `\*`
}

// readDirUnsorted enumerates immediate entries of dir without sorting using
// FindFirstFileExW (FindExInfoBasic + FIND_FIRST_EX_LARGE_FETCH).
// Entries read prior to a mid-enumeration error are still delivered via cb;
// any error is returned solely so the caller increments SkippedDirs and continues.
func readDirUnsorted(dir string, cb DirEntryCallback) error {
	pattern := buildWin32SearchPattern(dir)
	patternPtr, err := windows.UTF16PtrFromString(pattern)
	if err != nil {
		return err
	}

	var data win32FindDataW
	r1, _, callErr := procFindFirstFileExW.Call(
		uintptr(unsafe.Pointer(patternPtr)),
		uintptr(findExInfoBasic),
		uintptr(unsafe.Pointer(&data)),
		uintptr(findExSearchNameMatch),
		0,
		uintptr(findFirstExLargeFetch),
	)
	handle := windows.Handle(r1)
	if handle == windows.InvalidHandle {
		if callErr == windows.ERROR_FILE_NOT_FOUND || callErr == windows.ERROR_NO_MORE_FILES {
			return nil
		}
		return callErr
	}
	defer windows.FindClose(handle)

	for {
		// Fast check to skip "." and ".." without UTF-16 string conversion.
		c0 := data.FileName[0]
		isDot := c0 == '.' && (data.FileName[1] == 0 || (data.FileName[1] == '.' && data.FileName[2] == 0))
		if !isDot {
			isDir := (data.FileAttributes & windows.FILE_ATTRIBUTE_DIRECTORY) != 0
			isReparse := (data.FileAttributes & windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0

			skip := false
			if isReparse {
				if isDir {
					// Skip directory symlinks, junctions (IO_REPARSE_TAG_MOUNT_POINT),
					// mount points, and DFS roots to guarantee loop safety.
					skip = true
				} else if data.Reserved0 == ioReparseTagSymlink || data.Reserved0 == ioReparseTagMountPoint {
					// Skip file symlinks/mount points, while counting OneDrive cloud
					// placeholders (IO_REPARSE_TAG_CLOUD*) and DEDUP files normally.
					skip = true
				}
			}

			size := int64(data.FileSizeHigh)<<32 | int64(data.FileSizeLow)
			name := windows.UTF16ToString(data.FileName[:])
			cb(name, size, isDir, skip)
		}

		r1, _, nextErr := procFindNextFileW.Call(
			uintptr(handle),
			uintptr(unsafe.Pointer(&data)),
		)
		if r1 == 0 {
			if nextErr == windows.ERROR_NO_MORE_FILES {
				return nil
			}
			return nextErr
		}
	}
}

// ReadDirUnsortedWithModTime enumerates immediate entries of dir without sorting,
// passing LastWriteTime (zero extra syscalls on Windows) and reparse/symlink flags.
func ReadDirUnsortedWithModTime(dir string, cb DirEntryModTimeCallback) error {
	pattern := buildWin32SearchPattern(dir)
	patternPtr, err := windows.UTF16PtrFromString(pattern)
	if err != nil {
		return err
	}

	var data win32FindDataW
	r1, _, callErr := procFindFirstFileExW.Call(
		uintptr(unsafe.Pointer(patternPtr)),
		uintptr(findExInfoBasic),
		uintptr(unsafe.Pointer(&data)),
		uintptr(findExSearchNameMatch),
		0,
		uintptr(findFirstExLargeFetch),
	)
	handle := windows.Handle(r1)
	if handle == windows.InvalidHandle {
		if callErr == windows.ERROR_FILE_NOT_FOUND || callErr == windows.ERROR_NO_MORE_FILES {
			return nil
		}
		return callErr
	}
	defer windows.FindClose(handle)

	for {
		c0 := data.FileName[0]
		isDot := c0 == '.' && (data.FileName[1] == 0 || (data.FileName[1] == '.' && data.FileName[2] == 0))
		if !isDot {
			isDir := (data.FileAttributes & windows.FILE_ATTRIBUTE_DIRECTORY) != 0
			isReparse := (data.FileAttributes & windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0

			isSymlink := false
			if isReparse {
				if isDir || data.Reserved0 == ioReparseTagSymlink || data.Reserved0 == ioReparseTagMountPoint {
					isSymlink = true
				}
			}

			size := int64(data.FileSizeHigh)<<32 | int64(data.FileSizeLow)
			modTimeNano := data.LastWriteTime.Nanoseconds()
			name := windows.UTF16ToString(data.FileName[:])
			cb(name, size, modTimeNano, isDir, isSymlink)
		}

		r1, _, nextErr := procFindNextFileW.Call(
			uintptr(handle),
			uintptr(unsafe.Pointer(&data)),
		)
		if r1 == 0 {
			if nextErr == windows.ERROR_NO_MORE_FILES {
				return nil
			}
			return nextErr
		}
	}
}
