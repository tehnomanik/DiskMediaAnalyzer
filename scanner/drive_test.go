package scanner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnescapeMountField(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`/mnt/My\040Drive`, `/mnt/My Drive`},
		{`/mnt/tab\011name`, "/mnt/tab\tname"},
		{`/mnt/nl\012name`, "/mnt/nl\nname"},
		{`/mnt/slash\134name`, `/mnt/slash\name`},
		{`/mnt/\134040literal`, `/mnt/\040literal`},
		{`/plain/path`, `/plain/path`},
	}

	for _, tc := range cases {
		if got := unescapeMountField(tc.in); got != tc.want {
			t.Errorf("unescapeMountField(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseAndMatchMountInfo(t *testing.T) {
	sample := `
29 1 0:25 /@ / rw,relatime shared:1 - btrfs /dev/nvme0n1p2 rw,ssd,space_cache=v2
44 29 0:39 / /mnt/data rw,relatime shared:22 master:5 - fuse.sshfs user@nas:/media rw,user_id=1000
45 29 8:17 / /mnt/data2 rw,relatime - fuse.ntfs-3g /dev/sdb1 rw
46 29 0:42 / /mnt/My\040NAS rw,relatime shared:23 - fuse.glusterfs nas:/vol\0401 rw
47 29 0:43 / /mnt/bare rw,relatime - fuse /dev/fuse rw
48 29 0:44 / /mnt/overlay rw,relatime - overlay overlay rw
49 29 8:33 / /mnt/usb rw,relatime - fuseblk UUID=1234-ABCD rw
`
	entries := parseMountInfo(sample)
	if len(entries) != 7 {
		t.Fatalf("expected 7 mountinfo entries, got %d", len(entries))
	}

	// Segment-boundary check: /mnt/data2/foo must NOT match /mnt/data.
	e, ok := matchMountInfo("/mnt/data2/foo/bar.mkv", entries)
	if !ok || e.MountPoint != "/mnt/data2" || !isLocalBlockFUSE(e.FSType) {
		t.Fatalf("unexpected match for /mnt/data2/foo/bar.mkv: ok=%v entry=%+v", ok, e)
	}

	// Remote FUSE check.
	e, ok = matchMountInfo("/mnt/data/movies", entries)
	if !ok || e.MountPoint != "/mnt/data" || !isRemoteFUSE(e.FSType) {
		t.Fatalf("expected remote FUSE for /mnt/data/movies, got ok=%v entry=%+v", ok, e)
	}

	// Escaped spaces in both mount point and source.
	e, ok = matchMountInfo("/mnt/My NAS/shows", entries)
	if !ok || e.MountPoint != "/mnt/My NAS" || e.Source != "nas:/vol 1" || !isRemoteFUSE(e.FSType) {
		t.Fatalf("escaped mountinfo mismatch: ok=%v entry=%+v", ok, e)
	}

	// Bare fuse is neither remote nor local block (falls back to default).
	e, ok = matchMountInfo("/mnt/bare/x", entries)
	if !ok || isRemoteFUSE(e.FSType) || isLocalBlockFUSE(e.FSType) {
		t.Fatalf("bare fuse classification unexpected: ok=%v entry=%+v", ok, e)
	}

	// Root fallback (Btrfs backing device).
	e, ok = matchMountInfo("/home/user/docs", entries)
	if !ok || e.MountPoint != "/" || e.Source != "/dev/nvme0n1p2" {
		t.Fatalf("root fallback mismatch: ok=%v entry=%+v", ok, e)
	}

	// Local fuseblk with UUID source.
	e, ok = matchMountInfo("/mnt/usb/files", entries)
	if !ok || !isLocalBlockFUSE(e.FSType) || e.Source != "UUID=1234-ABCD" {
		t.Fatalf("fuseblk UUID mismatch: ok=%v entry=%+v", ok, e)
	}
}

func writeTextFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestResolveSysfsRotational(t *testing.T) {
	sys := t.TempDir()

	// 1. Whole SSD disk (queue/rotational = 0)
	nvme0 := filepath.Join(sys, "nvme0n1")
	writeTextFile(t, filepath.Join(nvme0, "queue", "rotational"), "0\n")
	if rot, ok := resolveSysfsDeviceRotational(nvme0); !ok || rot {
		t.Errorf("SSD whole disk: got rot=%v ok=%v, want false/true", rot, ok)
	}

	// 2. Whole HDD disk (queue/rotational = 1)
	sda := filepath.Join(sys, "sda")
	writeTextFile(t, filepath.Join(sda, "queue", "rotational"), "1\n")
	if rot, ok := resolveSysfsDeviceRotational(sda); !ok || !rot {
		t.Errorf("HDD whole disk: got rot=%v ok=%v, want true/true", rot, ok)
	}

	// 3. Partition without queue/ falling back to parent ../queue/rotational.
	sda1 := filepath.Join(sda, "sda1")
	if err := os.MkdirAll(sda1, 0755); err != nil {
		t.Fatalf("mkdir sda1: %v", err)
	}
	if rot, ok := resolveSysfsDeviceRotational(sda1); !ok || !rot {
		t.Errorf("partition parent fallback: got rot=%v ok=%v, want true/true", rot, ok)
	}

	// 4. dm-0 with stale queue/rotational = 1, but SSD slaves = 0 -> slaves/ MUST win (false).
	dm0 := filepath.Join(sys, "dm-0")
	writeTextFile(t, filepath.Join(dm0, "queue", "rotational"), "1\n")
	writeTextFile(t, filepath.Join(dm0, "slaves", "nvme0n1", "queue", "rotational"), "0\n")
	if rot, ok := resolveSysfsDeviceRotational(dm0); !ok || rot {
		t.Errorf("dm-0 SSD slave override: got rot=%v ok=%v, want false/true", rot, ok)
	}

	// 5. md0 with mixed SSD (0) + HDD (1) slaves -> any "1" wins (true).
	md0 := filepath.Join(sys, "md0")
	writeTextFile(t, filepath.Join(md0, "queue", "rotational"), "0\n")
	writeTextFile(t, filepath.Join(md0, "slaves", "nvme0n1", "queue", "rotational"), "0\n")
	writeTextFile(t, filepath.Join(md0, "slaves", "sda", "queue", "rotational"), "1\n")
	if rot, ok := resolveSysfsDeviceRotational(md0); !ok || !rot {
		t.Errorf("md0 mixed slaves: got rot=%v ok=%v, want true/true", rot, ok)
	}

	// 6. Unreadable slaves/ falls through to direct queue/rotational.
	dm1 := filepath.Join(sys, "dm-1")
	writeTextFile(t, filepath.Join(dm1, "queue", "rotational"), "0\n")
	if err := os.MkdirAll(filepath.Join(dm1, "slaves", "empty_slave"), 0755); err != nil {
		t.Fatalf("mkdir empty_slave: %v", err)
	}
	if rot, ok := resolveSysfsDeviceRotational(dm1); !ok || rot {
		t.Errorf("dm-1 unreadable slaves fallthrough: got rot=%v ok=%v, want false/true", rot, ok)
	}

	// 7. Missing device returns ok=false.
	if _, ok := resolveSysfsDeviceRotational(filepath.Join(sys, "nonexistent")); ok {
		t.Errorf("missing device: expected ok=false")
	}
}

func TestParseDiskutilPlist(t *testing.T) {
	ssdPlist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>DeviceIdentifier</key><string>disk3s1s1</string>
  <key>SolidState</key><true/>
</dict></plist>`
	info := parseDiskutilPlist([]byte(ssdPlist))
	if !info.HasSolidState || !info.SolidState {
		t.Errorf("SSD plist: got %+v, want HasSolidState=true SolidState=true", info)
	}

	hddPlist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>DeviceIdentifier</key><string>disk4s2</string>
  <key>SolidState</key><false/>
</dict></plist>`
	info = parseDiskutilPlist([]byte(hddPlist))
	if !info.HasSolidState || info.SolidState {
		t.Errorf("HDD plist: got %+v, want HasSolidState=true SolidState=false", info)
	}

	apfsPlist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>DeviceIdentifier</key><string>disk3s1s1</string>
  <key>APFSContainerReference</key><string>disk3</string>
  <key>APFSPhysicalStores</key>
  <array>
    <dict>
      <key>APFSPhysicalStore</key><string>disk0s2</string>
    </dict>
  </array>
  <key>ParentWholeDisk</key><string>disk3</string>
</dict></plist>`
	info = parseDiskutilPlist([]byte(apfsPlist))
	if info.HasSolidState {
		t.Errorf("APFS plist without SolidState: expected HasSolidState=false, got %+v", info)
	}
	if info.APFSPhysicalStore != "disk0s2" || info.ParentWholeDisk != "disk3" {
		t.Errorf("APFS plist follow-up keys: got %+v, want APFSPhysicalStore=disk0s2 ParentWholeDisk=disk3", info)
	}

	// Malformed/empty plist must return zero value without panicking.
	if info := parseDiskutilPlist([]byte("<not-valid-xml")); info.HasSolidState || info.APFSPhysicalStore != "" {
		t.Errorf("malformed plist: expected zero value, got %+v", info)
	}
}
