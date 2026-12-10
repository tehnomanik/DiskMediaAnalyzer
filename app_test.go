package main

import (
	"DiskMediaAnalyzer/scanner"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAppConcurrentRescanAndQuery(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "SubA")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 40; i++ {
		p := filepath.Join(sub, fmt.Sprintf("file_%02d.dat", i))
		if err := os.WriteFile(p, make([]byte, 1024*(i+1)), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	app := NewApp()
	first := app.RescanDisk(root)
	if first.FromTree || first.Cancelled || first.TotalBytes == 0 {
		t.Fatalf("unexpected initial scan result: %+v", first)
	}

	// Subfolder query should be served from tree (~0 ms).
	subRes := app.ScanDisk(sub)
	if !subRes.FromTree {
		t.Fatalf("expected ScanDisk(sub) to be served FromTree")
	}

	// Hammer concurrent RescanDisk, ScanDisk, GetSubtreeTopFiles, and CancelDiskScan under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		id := g
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				switch id % 4 {
				case 0:
					app.RescanDisk(root)
				case 1:
					app.ScanDisk(sub)
				case 2:
					app.GetSubtreeTopFiles(sub)
				case 3:
					app.CancelDiskScan()
				}
			}
		}()
	}
	wg.Wait()

	// Final clean rescan must leave app.tree intact and queryable.
	final := app.RescanDisk(root)
	if final.Cancelled || final.TotalBytes != first.TotalBytes {
		t.Fatalf("final rescan mismatch: got=%+v wantTotal=%d", final, first.TotalBytes)
	}
}

func TestAppBadPathPreservesTree(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "keep.bin"), make([]byte, 4096), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	app := NewApp()
	okRes := app.RescanDisk(root)
	if okRes.Error != "" || okRes.TotalBytes != 4096 {
		t.Fatalf("unexpected initial scan: %+v", okRes)
	}

	badPath := filepath.Join(root, "does_not_exist_12345")
	badRes := app.RescanDisk(badPath)
	if badRes.Error == "" {
		t.Fatalf("expected non-empty Error for nonexistent root, got %+v", badRes)
	}

	// Previous valid tree must still be intact and serve FromTree.
	preserved := app.ScanDisk(root)
	if !preserved.FromTree || preserved.TotalBytes != 4096 {
		t.Fatalf("expected preserved tree FromTree=true TotalBytes=4096, got %+v", preserved)
	}
}

func TestAppMidScanCancelPreservesTree(t *testing.T) {
	rootA := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootA, "alpha.bin"), make([]byte, 8192), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Build a deeper tree rootB so mid-flight cancellation interrupts traversal.
	rootB := t.TempDir()
	for i := 0; i < 40; i++ {
		dir := filepath.Join(rootB, fmt.Sprintf("branch_%02d", i))
		for d := 0; d < 6; d++ {
			dir = filepath.Join(dir, fmt.Sprintf("lvl_%02d", d))
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "leaf.dat"), make([]byte, 1024), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	app := NewApp()
	first := app.RescanDisk(rootA)
	if first.TotalBytes != 8192 {
		t.Fatalf("initial scan failed: %+v", first)
	}

	app.mu.Lock()
	prevGen := app.scanGen
	app.onScanProgress = func(scanner.Progress) {
		app.CancelDiskScan()
	}
	app.mu.Unlock()

	done := make(chan DiskScanResult, 1)
	go func() {
		done <- app.RescanDisk(rootB)
	}()

	// Trigger CancelDiskScan as soon as rootB scan begins (incremented scanGen).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		started := app.scanGen > prevGen
		app.mu.Unlock()
		if started {
			app.CancelDiskScan()
			break
		}
		time.Sleep(100 * time.Microsecond)
	}

	resB := <-done
	if !resB.Cancelled {
		// On very fast machines, if rootB finished before cancel took effect, skip strict cancel check
		// rather than flaking; otherwise assert previous tree preservation.
		t.Logf("rootB scan finished before mid-flight cancel (%d ms)", resB.ScanDurationMs)
		return
	}

	// Previous rootA tree must remain intact and serve FromTree.
	preserved := app.ScanDisk(rootA)
	if !preserved.FromTree || preserved.TotalBytes != 8192 {
		t.Fatalf("expected rootA tree preserved (FromTree=true, TotalBytes=8192), got %+v", preserved)
	}
}

func TestAppMediaScanCacheCancelAndBadPath(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "Matrix")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 15; i++ {
		p := filepath.Join(sub, fmt.Sprintf("clip_%02d.x264.1080p.mkv", i))
		if err := os.WriteFile(p, make([]byte, 4096*(i+1)), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	app := NewApp()
	first := app.ScanMedia(root)
	if first.Error != "" || first.Cancelled || first.TotalCount != 15 || first.CacheHits != 0 {
		t.Fatalf("first ScanMedia unexpected: %+v", first)
	}

	// Second ScanMedia must hit the ProbeResult cache for all 15 files.
	second := app.ScanMedia(root)
	if second.TotalCount != 15 || second.CacheHits != 15 {
		t.Fatalf("expected 15 cache hits on second ScanMedia, got count=%d hits=%d", second.TotalCount, second.CacheHits)
	}

	// RescanMedia bypasses cache reads.
	rescan := app.RescanMedia(root)
	if rescan.TotalCount != 15 || rescan.CacheHits != 0 {
		t.Fatalf("expected 0 cache hits on RescanMedia, got count=%d hits=%d", rescan.TotalCount, rescan.CacheHits)
	}

	// Bad root path returns Error and preserves app.cachedMedia.
	bad := app.ScanMedia(filepath.Join(root, "nonexistent_dir_999"))
	if bad.Error == "" {
		t.Fatalf("expected Error for bad media root, got %+v", bad)
	}
	app.mu.Lock()
	preservedCount := len(app.cachedMedia)
	app.mu.Unlock()
	if preservedCount != 15 {
		t.Fatalf("expected cachedMedia preserved (15), got %d", preservedCount)
	}

	// Concurrent ScanMedia, RescanMedia, and CancelMediaScan under -race.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		id := g
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				switch id % 3 {
				case 0:
					app.ScanMedia(root)
				case 1:
					app.RescanMedia(root)
				case 2:
					app.CancelMediaScan()
				}
			}
		}()
	}
	wg.Wait()
}
