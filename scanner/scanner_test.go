package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func writeSizedFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	data := make([]byte, size)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestClassifyFileName(t *testing.T) {
	cases := []struct {
		name string
		want CategoryID
	}{
		{"movie.MKV", CatVideo},
		{"clip.Mp4", CatVideo},
		{"archive.ZIP", CatArchive},
		{"song.flac", CatAudio},
		{"notes.MD", CatDocCode},
		{"app.EXE", CatSystemApp},
		{"photo.JPEG", CatImage},
		{"noext", CatOther},
		{"file.verylongextensionname", CatOther},
		{"dir.mkv/noext", CatOther},
		{`dir.mkv\noext`, CatOther},
	}

	for _, tc := range cases {
		if got := ClassifyFileName(tc.name); got != tc.want {
			t.Errorf("ClassifyFileName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestScanTreeAccuracy(t *testing.T) {
	root := t.TempDir()

	// Create 125 files across nested directories with known sizes and categories.
	var wantTotal int64
	var wantCats CategoryStats
	for i := 0; i < 125; i++ {
		dir := filepath.Join(root, fmt.Sprintf("dir_%02d", i%5), fmt.Sprintf("sub_%02d", i%3))
		ext := ".bin"
		cat := CatSystemApp
		switch i % 4 {
		case 0:
			ext = ".MKV"
			cat = CatVideo
		case 1:
			ext = ".zip"
			cat = CatArchive
		case 2:
			ext = ".txt"
			cat = CatDocCode
		}
		sz := (i + 1) * 100
		p := filepath.Join(dir, fmt.Sprintf("file_%03d%s", i, ext))
		writeSizedFile(t, p, sz)
		wantTotal += int64(sz)
		wantCats[cat] += int64(sz)
	}

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel failed: %v", err)
	}

	if tree.Root.Size != wantTotal {
		t.Fatalf("root size = %d, want %d", tree.Root.Size, wantTotal)
	}
	if tree.Root.FileCount != 125 {
		t.Fatalf("root fileCount = %d, want 125", tree.Root.FileCount)
	}
	if tree.Root.Categories != wantCats {
		t.Fatalf("root categories = %v, want %v", tree.Root.Categories, wantCats)
	}

	res, ok := tree.QueryNode(root)
	if !ok {
		t.Fatalf("QueryNode(root) returned !ok")
	}
	if len(res.TopFiles) != TopFilesLimit {
		t.Fatalf("len(TopFiles) = %d, want %d", len(res.TopFiles), TopFilesLimit)
	}
	// Largest file should be file_124 (12500 bytes), smallest in Top 100 should be file_025 (2600 bytes).
	if res.TopFiles[0].Size != 12500 {
		t.Errorf("TopFiles[0].Size = %d, want 12500", res.TopFiles[0].Size)
	}
	if res.TopFiles[TopFilesLimit-1].Size != 2600 {
		t.Errorf("TopFiles[99].Size = %d, want 2600", res.TopFiles[TopFilesLimit-1].Size)
	}
}

func TestTopFilesTieDeterminism(t *testing.T) {
	root := t.TempDir()

	// Create 150 equal-size files across nested directories.
	for i := 0; i < 150; i++ {
		dir := filepath.Join(root, fmt.Sprintf("d%02d", i%10))
		p := filepath.Join(dir, fmt.Sprintf("tie_%03d.dat", i))
		writeSizedFile(t, p, 4096)
	}

	var baseline []TopFile
	for run := 0; run < 5; run++ {
		tree, err := ScanTreeParallel(context.Background(), root, nil)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		res, ok := tree.QueryNode(root)
		if !ok {
			t.Fatalf("run %d: QueryNode failed", run)
		}
		if len(res.TopFiles) != TopFilesLimit {
			t.Fatalf("run %d: got %d top files, want %d", run, len(res.TopFiles), TopFilesLimit)
		}
		if run == 0 {
			baseline = res.TopFiles
			// Verify strictly sorted by Path ASC when sizes are equal.
			for i := 1; i < len(baseline); i++ {
				if baseline[i-1].Path >= baseline[i].Path {
					t.Fatalf("not sorted by Path ASC at %d: %q >= %q", i, baseline[i-1].Path, baseline[i].Path)
				}
			}
		} else if !reflect.DeepEqual(res.TopFiles, baseline) {
			t.Fatalf("run %d: non-deterministic Top 100 on equal-size ties", run)
		}
	}
}

func TestQueryNodeCaseInsensitiveAndMatchesFreshScan(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "AlphaDir", "BetaSub")
	writeSizedFile(t, filepath.Join(sub, "one.mp4"), 2048)
	writeSizedFile(t, filepath.Join(sub, "nested", "two.jpg"), 1024)

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel: %v", err)
	}

	queryPath := sub + string(filepath.Separator)
	if runtime.GOOS == "windows" {
		queryPath = strings.ToUpper(sub) + `\`
	}

	cached, ok := tree.QueryNode(queryPath)
	if !ok {
		t.Fatalf("QueryNode(%q) returned !ok", queryPath)
	}

	fresh := ScanImmediateChildren(sub)
	if len(cached.Entries) != len(fresh.Entries) {
		t.Fatalf("entries len mismatch: cached=%d fresh=%d", len(cached.Entries), len(fresh.Entries))
	}
	for i := range cached.Entries {
		if cached.Entries[i].Name != fresh.Entries[i].Name || cached.Entries[i].Size != fresh.Entries[i].Size {
			t.Errorf("entry[%d] mismatch: cached=%+v fresh=%+v", i, cached.Entries[i], fresh.Entries[i])
		}
	}
}

func TestPrunedGetSubtreeTopFilesMatchesFresh(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "Library")

	// Create many tiny folders (should be pruned) and a few large files.
	for i := 0; i < 40; i++ {
		writeSizedFile(t, filepath.Join(sub, fmt.Sprintf("tiny_%02d", i), "small.txt"), 50+i)
	}
	for i := 0; i < 110; i++ {
		writeSizedFile(t, filepath.Join(sub, fmt.Sprintf("big_%02d", i%5), fmt.Sprintf("f_%03d.mkv", i)), 1000+i*10)
	}

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel: %v", err)
	}

	prunedTop, ok := tree.GetSubtreeTopFiles(context.Background(), sub)
	if !ok {
		t.Fatalf("GetSubtreeTopFiles returned !ok")
	}

	fresh := ScanImmediateChildren(sub)
	if !reflect.DeepEqual(prunedTop, fresh.TopFiles) {
		t.Fatalf("pruned TopFiles differs from fresh scan (pruned=%d fresh=%d)", len(prunedTop), len(fresh.TopFiles))
	}
}

func TestConcurrentGetSubtreeTopFilesAndQueryNode(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "Sub")
	for i := 0; i < 30; i++ {
		writeSizedFile(t, filepath.Join(sub, fmt.Sprintf("d%d", i%3), fmt.Sprintf("f%d.bin", i)), 512*(i+1))
	}

	tree, err := ScanTreeParallel(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("ScanTreeParallel: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, ok := tree.QueryNode(sub); !ok {
					t.Errorf("QueryNode failed")
				}
				if top, ok := tree.GetSubtreeTopFiles(context.Background(), sub); !ok || len(top) != 30 {
					t.Errorf("GetSubtreeTopFiles got ok=%v len=%d", ok, len(top))
				}
			}
		}()
	}
	wg.Wait()
}

func TestCancellationDeepTree(t *testing.T) {
	root := t.TempDir()
	// Build a deep tree so directory-boundary cancellation triggers reliably.
	cur := root
	for i := 0; i < 25; i++ {
		cur = filepath.Join(cur, fmt.Sprintf("level_%02d", i))
		writeSizedFile(t, filepath.Join(cur, "file.bin"), 1024)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Pre-cancelled context must exit immediately with context.Canceled.

	tree, err := ScanTreeParallel(ctx, root, nil)
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got err=%v tree=%v", err, tree)
	}
	if tree != nil {
		t.Fatalf("expected nil tree on cancellation")
	}
}

func BenchmarkClassifyFileName(b *testing.B) {
	names := []string{"movie.MKV", "archive.tar.gz", "document.PDF", "photo.JPG", "noext", "binary.exe"}
	b.ReportAllocs()
	b.ResetTimer()
	var sink CategoryID
	for i := 0; i < b.N; i++ {
		sink = ClassifyFileName(names[i%len(names)])
	}
	_ = sink
}

func BenchmarkTopFilesTrackerFastReject(b *testing.B) {
	var tr TopFilesTracker
	tr.Init(TopFilesLimit)
	for i := 0; i < TopFilesLimit; i++ {
		tr.TryInsert("big.bin", fmt.Sprintf(`C:\big_%03d.bin`, i), ".bin", 10_000_000)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink bool
	for i := 0; i < b.N; i++ {
		sink = tr.MayQualify(4096)
	}
	_ = sink
}
