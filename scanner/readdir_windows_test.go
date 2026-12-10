//go:build windows

package scanner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildWin32SearchPattern(t *testing.T) {
	longSeg := strings.Repeat("a", 240)

	cases := []struct {
		in   string
		want string
	}{
		{`C:\`, `C:\*`},
		{`C:\Users\`, `C:\Users\*`},
		{`C:\Users`, `C:\Users\*`},
		{`\\server\share\`, `\\server\share\*`},
		{`\\server\share\` + longSeg, `\\?\UNC\server\share\` + longSeg + `\*`},
		{`C:\` + longSeg + `\sub`, `\\?\C:\` + longSeg + `\sub\*`},
		{`\\?\C:\already\prefixed\`, `\\?\C:\already\prefixed\*`},
		{`\\.\C:\device\path\`, `\\.\C:\device\path\*`},
	}

	for _, tc := range cases {
		got := buildWin32SearchPattern(tc.in)
		if got != tc.want {
			t.Errorf("buildWin32SearchPattern(%q) =\n  %q\nwant:\n  %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, `\\?\C:\\`) {
			t.Errorf("double backslash after drive root in %q", got)
		}
	}
}

func TestLongPathTransitionWindows(t *testing.T) {
	root := t.TempDir()

	// Build a nested path exceeding 250 characters using \\?\ prefix for creation.
	deepRel := filepath.Join(
		strings.Repeat("a", 70),
		strings.Repeat("b", 70),
		strings.Repeat("c", 70),
		strings.Repeat("d", 50),
	)
	deepDir := filepath.Join(root, deepRel)
	extDir := `\\?\` + deepDir
	if err := os.MkdirAll(extDir, 0755); err != nil {
		t.Fatalf("MkdirAll long path: %v", err)
	}
	if err := os.WriteFile(extDir+`\deepfile.mkv`, make([]byte, 8192), 0644); err != nil {
		t.Fatalf("WriteFile long path: %v", err)
	}

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel: %v", err)
	}
	if tree.Root.Size != 8192 || tree.Root.FileCount != 1 {
		t.Fatalf("long path file dropped: size=%d count=%d, want 8192/1", tree.Root.Size, tree.Root.FileCount)
	}

	// Canonical index key must match without \\?\ prefix.
	res, ok := tree.QueryNode(deepDir)
	if !ok {
		t.Fatalf("QueryNode on >240-char canonical path failed")
	}
	if len(res.Entries) != 1 || res.Entries[0].Name != "deepfile.mkv" {
		t.Fatalf("unexpected entries at deepDir: %+v", res.Entries)
	}
}

func TestJunctionLoopSafetyWindows(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	writeSizedFile(t, filepath.Join(realDir, "data.bin"), 4096)

	// Create an NTFS directory junction pointing back to root (would loop infinitely if traversed).
	junctionPath := filepath.Join(realDir, "loop_junction")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junctionPath, root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, string(out))
	}

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel: %v", err)
	}

	// Junction must be skipped: exact size 4096, 1 file, and junction does not appear as a 0-byte file.
	if tree.Root.Size != 4096 || tree.Root.FileCount != 1 {
		t.Fatalf("junction not skipped cleanly: size=%d count=%d, want 4096/1", tree.Root.Size, tree.Root.FileCount)
	}
	res, ok := tree.QueryNode(realDir)
	if !ok {
		t.Fatalf("QueryNode(realDir) failed")
	}
	for _, e := range res.Entries {
		if e.Name == "loop_junction" {
			t.Fatalf("junction appeared in entries: %+v", e)
		}
	}
}
