package scanner

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type mountInfoEntry struct {
	MountPoint string
	FSType     string
	Source     string
}

// unescapeMountField decodes Linux /proc/self/mountinfo octal escapes (\040, \011, \012, \134)
// in a single pass so escaped backslashes followed by digits (e.g. \134040) are preserved accurately.
func unescapeMountField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			switch s[i+1 : i+4] {
			case "040":
				sb.WriteByte(' ')
				i += 3
				continue
			case "011":
				sb.WriteByte('\t')
				i += 3
				continue
			case "012":
				sb.WriteByte('\n')
				i += 3
				continue
			case "134":
				sb.WriteByte('\\')
				i += 3
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// parseMountInfo parses /proc/self/mountinfo lines by splitting on " - " to handle
// variable-length optional fields before the separator.
func parseMountInfo(content string) []mountInfoEntry {
	lines := strings.Split(content, "\n")
	entries := make([]mountInfoEntry, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sepIdx := strings.Index(line, " - ")
		if sepIdx < 0 {
			continue
		}
		leftFields := strings.Fields(line[:sepIdx])
		rightFields := strings.Fields(line[sepIdx+3:])
		if len(leftFields) < 5 || len(rightFields) < 2 {
			continue
		}
		entries = append(entries, mountInfoEntry{
			MountPoint: unescapeMountField(leftFields[4]),
			FSType:     rightFields[0],
			Source:     unescapeMountField(rightFields[1]),
		})
	}
	return entries
}

// matchMountInfo returns the longest-prefix mount entry matching targetPath on
// strict path-segment boundaries (e.g. /mnt/data matches /mnt/data/movies, not /mnt/data2).
func matchMountInfo(targetPath string, entries []mountInfoEntry) (mountInfoEntry, bool) {
	target := path.Clean(strings.ReplaceAll(targetPath, "\\", "/"))
	var best mountInfoEntry
	bestLen := -1

	for _, e := range entries {
		mp := path.Clean(strings.ReplaceAll(e.MountPoint, "\\", "/"))
		matched := false
		if mp == "/" {
			matched = strings.HasPrefix(target, "/")
		} else {
			matched = target == mp || strings.HasPrefix(target, mp+"/")
		}
		if matched && len(mp) > bestLen {
			best = e
			bestLen = len(mp)
		}
	}
	return best, bestLen >= 0
}

var remoteFUSETypes = map[string]struct{}{
	"fuse.sshfs":         {},
	"fuse.rclone":        {},
	"fuse.gvfsd-fuse":    {},
	"fuse.s3fs":          {},
	"fuse.smbnetfs":      {},
	"fuse.glusterfs":     {},
	"fuse.mountpoint-s3": {},
	"fuse.juicefs":       {},
}

func isRemoteFUSE(fsType string) bool {
	_, ok := remoteFUSETypes[fsType]
	return ok
}

func isLocalBlockFUSE(fsType string) bool {
	return fsType == "fuseblk" || fsType == "fuse.ntfs-3g"
}

// resolveSysfsRotational reads Linux sysfs rotational status for major:minor under sysfsRoot.
// Order: non-empty slaves/ union first (prevents stale dm-* values from shadowing backing disks),
// then direct queue/rotational, then parent ../queue/rotational (for partitions).
func resolveSysfsRotational(sysfsRoot string, major, minor uint32) (rotational bool, ok bool) {
	blockLink := filepath.Join(sysfsRoot, "dev", "block", fmt.Sprintf("%d:%d", major, minor))
	return resolveSysfsDeviceRotational(blockLink)
}

func resolveSysfsDeviceRotational(blockLink string) (rotational bool, ok bool) {
	devDir, err := filepath.EvalSymlinks(blockLink)
	if err != nil {
		// Fall back to direct path (also supports synthetic test dirs without symlinks).
		if _, statErr := os.Stat(blockLink); statErr != nil {
			return false, false
		}
		devDir = blockLink
	}

	// Step 1: Check slaves/ first (LVM, LUKS dm-*, RAID md*).
	slavesDir := filepath.Join(devDir, "slaves")
	if slaves, err := os.ReadDir(slavesDir); err == nil && len(slaves) > 0 {
		sawReadable := false
		for _, sl := range slaves {
			slPath := filepath.Join(slavesDir, sl.Name())
			resolvedSlave, err := filepath.EvalSymlinks(slPath)
			if err != nil {
				resolvedSlave = slPath
			}
			if rot, valid := readRotationalWithParentFallback(resolvedSlave); valid {
				sawReadable = true
				if rot {
					return true, true
				}
			}
		}
		if sawReadable {
			return false, true
		}
		// No slave was readable: fall through to Step 2.
	}

	// Step 2 & 3: Direct queue/rotational, then parent ../queue/rotational (partitions).
	return readRotationalWithParentFallback(devDir)
}

func readRotationalWithParentFallback(devDir string) (bool, bool) {
	if rot, ok := readRotationalFile(filepath.Join(devDir, "queue", "rotational")); ok {
		return rot, true
	}
	if rot, ok := readRotationalFile(filepath.Join(filepath.Dir(devDir), "queue", "rotational")); ok {
		return rot, true
	}
	return false, false
}

func readRotationalFile(p string) (bool, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return false, false
	}
	switch strings.TrimSpace(string(data)) {
	case "1":
		return true, true
	case "0":
		return false, true
	default:
		return false, false
	}
}

type diskutilInfo struct {
	HasSolidState     bool
	SolidState        bool
	APFSPhysicalStore string
	ParentWholeDisk   string
}

// parseDiskutilPlist parses macOS `diskutil info -plist` XML output using a token-based
// decoder to handle sibling <key>/<value> pairs and nested <array><dict> APFSPhysicalStores.
func parseDiskutilPlist(data []byte) diskutilInfo {
	var info diskutilInfo
	dec := xml.NewDecoder(bytes.NewReader(data))

	var lastKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return diskutilInfo{}
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "key":
			var keyText string
			if err := dec.DecodeElement(&keyText, &se); err != nil {
				return diskutilInfo{}
			}
			lastKey = strings.TrimSpace(keyText)
		case "true":
			if lastKey == "SolidState" && !info.HasSolidState {
				info.HasSolidState = true
				info.SolidState = true
			}
			lastKey = ""
		case "false":
			if lastKey == "SolidState" && !info.HasSolidState {
				info.HasSolidState = true
				info.SolidState = false
			}
			lastKey = ""
		case "string":
			var val string
			if err := dec.DecodeElement(&val, &se); err != nil {
				return diskutilInfo{}
			}
			val = strings.TrimSpace(val)
			switch lastKey {
			case "APFSPhysicalStore":
				if info.APFSPhysicalStore == "" {
					info.APFSPhysicalStore = val
				}
			case "ParentWholeDisk":
				if info.ParentWholeDisk == "" {
					info.ParentWholeDisk = val
				}
			}
			lastKey = ""
		case "dict", "array":
			lastKey = ""
		default:
			lastKey = ""
		}
	}

	return info
}
