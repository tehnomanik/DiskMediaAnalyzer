package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"DiskMediaAnalyzer/media"
	"DiskMediaAnalyzer/scanner"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// DriveInfo holds information about a physical/logical drive
type DriveInfo struct {
	Name         string  `json:"name"`
	Path         string  `json:"path"`
	TotalBytes   uint64  `json:"totalBytes"`
	FreeBytes    uint64  `json:"freeBytes"`
	TotalDisplay string  `json:"totalDisplay"`
	FreeDisplay  string  `json:"freeDisplay"`
	PercentUsed  float64 `json:"percentUsed"`
}

// DiskEntryDto represents a folder or file row in the Disk Analyzer
type DiskEntryDto struct {
	Name         string  `json:"name"`
	Path         string  `json:"path"`
	IsDir        bool    `json:"isDir"`
	Size         int64   `json:"size"`
	SizeDisplay  string  `json:"sizeDisplay"`
	Percent      float64 `json:"percent"`
	FileCount    int     `json:"fileCount"`
	ItemsDisplay string  `json:"itemsDisplay"`
}

// TopFileDto represents one of the largest files found in the scanned location
type TopFileDto struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SizeDisplay string `json:"sizeDisplay"`
	Extension   string `json:"extension"`
}

// CategoryItemDto represents the aggregated storage size and percentage for a file category
type CategoryItemDto struct {
	Name         string  `json:"name"`
	Bytes        int64   `json:"bytes"`
	BytesDisplay string  `json:"bytesDisplay"`
	Percent      float64 `json:"percent"`
	Color        string  `json:"color"`
}

// DiskScanResult represents the result of scanning or querying a folder
type DiskScanResult struct {
	CurrentPath         string            `json:"currentPath"`
	ParentPath          string            `json:"parentPath"`
	TotalBytes          int64             `json:"totalBytes"`
	TotalDisplay        string            `json:"totalDisplay"`
	ScanDurationMs      int64             `json:"scanDurationMs"`
	ScanDurationDisplay string            `json:"scanDurationDisplay"`
	FromTree            bool              `json:"fromTree"`
	TopFilesCached      bool              `json:"topFilesCached"`
	SkippedDirs         int64             `json:"skippedDirs"`
	Cancelled           bool              `json:"cancelled"`
	Error               string            `json:"error,omitempty"`
	Entries             []DiskEntryDto    `json:"entries"`
	TopFiles            []TopFileDto      `json:"topFiles"`
	Categories          []CategoryItemDto `json:"categories"`
}

// MediaItemDto represents a single analyzed movie or TV episode
type MediaItemDto struct {
	Title        string `json:"title"`
	Season       string `json:"season"`
	FileName     string `json:"fileName"`
	FullPath     string `json:"fullPath"`
	FileSize     int64  `json:"fileSize"`
	SizeDisplay  string `json:"sizeDisplay"`
	VideoCodec   string `json:"videoCodec"`
	IsX264       bool   `json:"isX264"`
	IsX265       bool   `json:"isX265"`
	Resolution   string `json:"resolution"`
	AudioDisplay string `json:"audioDisplay"`
}

// MediaScanResult represents collection-level KPIs and file items
type MediaScanResult struct {
	TotalCount          int            `json:"totalCount"`
	TotalBytes          int64          `json:"totalBytes"`
	TotalDisplay        string         `json:"totalDisplay"`
	X264Count           int            `json:"x264Count"`
	X264Bytes           int64          `json:"x264Bytes"`
	X264Display         string         `json:"x264Display"`
	X265Count           int            `json:"x265Count"`
	X265Bytes           int64          `json:"x265Bytes"`
	X265Display         string         `json:"x265Display"`
	EstSavings          int64          `json:"estSavings"`
	EstSavingsDisplay   string         `json:"estSavingsDisplay"`
	ScanDurationMs      int64          `json:"scanDurationMs"`
	ScanDurationDisplay string         `json:"scanDurationDisplay"`
	Items               []MediaItemDto `json:"items"`
}

// App struct
type App struct {
	ctx            context.Context
	mu             sync.Mutex
	cachedMedia    []media.MediaFileInfo
	tree           *scanner.ScanTree
	scanCancel     context.CancelFunc
	scanGen        uint64
	onScanProgress scanner.ProgressFunc // optional test hook
}

// NewApp creates a new App application struct
func NewApp() *App {
	return &App{}
}

// startup is called when the app starts.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// GetSystemDrives returns all available drives with space metrics
func (a *App) GetSystemDrives() []DriveInfo {
	return getPlatformDrives()
}

// BrowseFolder opens a native Windows folder picker
func (a *App) BrowseFolder(title string) string {
	if title == "" {
		title = "Select Folder or Drive"
	}
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: title,
	})
	if err != nil {
		return ""
	}
	return dir
}

// ScanDisk returns the folder view from the in-memory ScanTree if available (~0 ms),
// or performs a fresh parallel disk scan if path is outside the cached tree.
func (a *App) ScanDisk(path string) DiskScanResult {
	cleaned := normalizeInputPath(path)

	a.mu.Lock()
	tree := a.tree
	a.mu.Unlock()

	if tree != nil {
		if res, ok := tree.QueryNode(cleaned); ok {
			return buildDiskScanResult(res, 0, true)
		}
	}

	return a.runFullScan(cleaned)
}

// RescanDisk always performs a fresh parallel disk scan of path and replaces the cached tree.
func (a *App) RescanDisk(path string) DiskScanResult {
	cleaned := normalizeInputPath(path)
	return a.runFullScan(cleaned)
}

// CancelDiskScan cancels any in-flight disk scan, preserving the previously cached tree.
func (a *App) CancelDiskScan() {
	a.mu.Lock()
	cancel := a.scanCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// GetSubtreeTopFiles returns the exact Top 100 largest files for a subfolder in the cached tree.
func (a *App) GetSubtreeTopFiles(path string) []TopFileDto {
	a.mu.Lock()
	tree := a.tree
	a.mu.Unlock()

	if tree == nil {
		return nil
	}

	topFiles, ok := tree.GetSubtreeTopFiles(context.Background(), path)
	if !ok {
		return nil
	}

	return toTopFileDtos(topFiles)
}

func normalizeInputPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "C:\\"
	}
	return scanner.NormalizePath(path)
}

func (a *App) runFullScan(cleaned string) DiskScanResult {
	start := time.Now()

	a.mu.Lock()
	if a.scanCancel != nil {
		a.scanCancel()
	}
	a.scanGen++
	gen := a.scanGen
	ctx, cancel := context.WithCancel(context.Background())
	a.scanCancel = cancel
	a.mu.Unlock()

	defer func() {
		cancel()
		a.mu.Lock()
		if a.scanGen == gen {
			a.scanCancel = nil
		}
		a.mu.Unlock()
	}()

	var onProgress scanner.ProgressFunc
	if a.ctx != nil || a.onScanProgress != nil {
		hook := a.onScanProgress
		onProgress = func(p scanner.Progress) {
			if a.ctx != nil {
				runtime.EventsEmit(a.ctx, "disk:progress", p)
			}
			if hook != nil {
				hook(p)
			}
		}
	}

	tree, err := scanner.ScanTreeParallel(ctx, cleaned, onProgress)
	if err != nil {
		// On cancellation or root read error, keep previous a.tree intact.
		if errors.Is(err, context.Canceled) {
			return DiskScanResult{
				CurrentPath: cleaned,
				Cancelled:   true,
			}
		}
		return DiskScanResult{
			CurrentPath: cleaned,
			Error:       err.Error(),
		}
	}

	a.mu.Lock()
	if a.scanGen == gen {
		a.tree = tree
	}
	a.mu.Unlock()

	res, ok := tree.QueryNode(cleaned)
	if !ok {
		return DiskScanResult{
			CurrentPath:         cleaned,
			ScanDurationMs:      time.Since(start).Milliseconds(),
			ScanDurationDisplay: formatDuration(time.Since(start)),
			SkippedDirs:         tree.SkippedDirs,
		}
	}

	return buildDiskScanResult(res, time.Since(start), false)
}

func buildDiskScanResult(res scanner.QueryResult, elapsed time.Duration, fromTree bool) DiskScanResult {
	cleaned := res.Path
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		parent = ""
	}

	var totalSize int64
	for _, e := range res.Entries {
		totalSize += e.Size
	}

	dtos := make([]DiskEntryDto, 0, len(res.Entries))
	for _, e := range res.Entries {
		var pct float64
		if totalSize > 0 {
			pct = float64(e.Size) / float64(totalSize) * 100.0
		}

		var itemsDisp string
		if e.IsDir {
			itemsDisp = fmt.Sprintf("%d items", e.FileCount)
		} else {
			itemsDisp = "1 file"
		}

		dtos = append(dtos, DiskEntryDto{
			Name:         e.Name,
			Path:         e.Path,
			IsDir:        e.IsDir,
			Size:         e.Size,
			SizeDisplay:  media.FormatBytes(e.Size),
			Percent:      pct,
			FileCount:    e.FileCount,
			ItemsDisplay: itemsDisp,
		})
	}

	var catTotalBytes int64
	for id := scanner.CategoryID(0); id < scanner.CategoryCount; id++ {
		catTotalBytes += res.Categories[id]
	}

	categoryDtos := make([]CategoryItemDto, 0, scanner.CategoryCount)
	for id := scanner.CategoryID(0); id < scanner.CategoryCount; id++ {
		b := res.Categories[id]
		if b > 0 {
			pct := 0.0
			if catTotalBytes > 0 {
				pct = float64(b) / float64(catTotalBytes) * 100.0
			}
			categoryDtos = append(categoryDtos, CategoryItemDto{
				Name:         scanner.CategoryName(id),
				Bytes:        b,
				BytesDisplay: media.FormatBytes(b),
				Percent:      pct,
				Color:        scanner.CategoryColor(id),
			})
		}
	}

	return DiskScanResult{
		CurrentPath:         cleaned,
		ParentPath:          parent,
		TotalBytes:          totalSize,
		TotalDisplay:        media.FormatBytes(totalSize),
		ScanDurationMs:      elapsed.Milliseconds(),
		ScanDurationDisplay: formatDuration(elapsed),
		FromTree:            fromTree,
		TopFilesCached:      res.TopFilesCached,
		SkippedDirs:         res.SkippedDirs,
		Entries:             dtos,
		TopFiles:            toTopFileDtos(res.TopFiles),
		Categories:          categoryDtos,
	}
}

func toTopFileDtos(topFiles []scanner.TopFile) []TopFileDto {
	if len(topFiles) == 0 {
		return nil
	}
	out := make([]TopFileDto, 0, len(topFiles))
	for _, tf := range topFiles {
		out = append(out, TopFileDto{
			Name:        tf.Name,
			Path:        tf.Path,
			Size:        tf.Size,
			SizeDisplay: media.FormatBytes(tf.Size),
			Extension:   tf.Extension,
		})
	}
	return out
}

// ScanMedia scans a directory recursively for video files and analyzes x264 vs x265
func (a *App) ScanMedia(folder string) MediaScanResult {
	start := time.Now()
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return MediaScanResult{}
	}

	// Phase 1: Fast directory traversal to collect video paths using WalkDir (zero Lstat overhead)
	type candidateFile struct {
		path string
		size int64
	}
	var candidateFiles []candidateFile
	_ = filepath.WalkDir(folder, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && media.IsVideoFile(path) {
			var sz int64
			if info, err := d.Info(); err == nil {
				sz = info.Size()
			}
			candidateFiles = append(candidateFiles, candidateFile{path: path, size: sz})
		}
		return nil
	})

	if len(candidateFiles) == 0 {
		elapsed := time.Since(start)
		return MediaScanResult{
			ScanDurationMs:      elapsed.Milliseconds(),
			ScanDurationDisplay: formatDuration(elapsed),
		}
	}

	// Phase 2: High-speed single-pass header streaming with bounded I/O concurrency (8 workers).
	// Pipelines OS/network latency smoothly while preventing disk queue head thrashing on HDDs and SMB shares.
	numWorkers := 8
	if len(candidateFiles) < numWorkers {
		numWorkers = len(candidateFiles)
	}

	type task struct {
		index int
		path  string
		size  int64
	}
	type result struct {
		index int
		item  media.MediaFileInfo
	}

	tasks := make(chan task, len(candidateFiles))
	results := make(chan result, len(candidateFiles))

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range tasks {
				m := media.ReadMediaInfo(t.path, folder, t.size)
				results <- result{index: t.index, item: m}
			}
		}()
	}

	for i, c := range candidateFiles {
		tasks <- task{index: i, path: c.path, size: c.size}
	}
	close(tasks)

	wg.Wait()
	close(results)

	items := make([]media.MediaFileInfo, len(candidateFiles))
	for r := range results {
		items[r.index] = r.item
	}

	// Sort largest files first
	sort.Slice(items, func(i, j int) bool {
		return items[i].FileSize > items[j].FileSize
	})

	var totalBytes, x264Bytes, x265Bytes int64
	var x264Count, x265Count int

	var dtos []MediaItemDto
	for _, m := range items {
		totalBytes += m.FileSize
		isX264 := m.IsX264()
		isX265 := m.IsX265()

		if isX264 {
			x264Count++
			x264Bytes += m.FileSize
		} else if isX265 {
			x265Count++
			x265Bytes += m.FileSize
		}

		var audioDisp string
		if m.AudioCodec != "" && m.AudioChannels > 0 {
			audioDisp = fmt.Sprintf("%s %s", m.AudioChannelDisplay, m.AudioCodec)
		} else if m.AudioChannels > 0 {
			audioDisp = m.AudioChannelDisplay
		} else if m.AudioCodec != "" {
			audioDisp = m.AudioCodec
		} else {
			audioDisp = "-"
		}

		dtos = append(dtos, MediaItemDto{
			Title:        m.Title,
			Season:       m.Season,
			FileName:     m.FileName,
			FullPath:     m.FullPath,
			FileSize:     m.FileSize,
			SizeDisplay:  media.FormatBytes(m.FileSize),
			VideoCodec:   m.VideoCodec,
			IsX264:       isX264,
			IsX265:       isX265,
			Resolution:   m.Resolution,
			AudioDisplay: strings.TrimSpace(audioDisp),
		})
	}

	estSavings := int64(float64(x264Bytes) * 0.45)
	elapsed := time.Since(start)

	a.mu.Lock()
	a.cachedMedia = items
	a.mu.Unlock()

	return MediaScanResult{
		TotalCount:          len(items),
		TotalBytes:          totalBytes,
		TotalDisplay:        media.FormatBytes(totalBytes),
		X264Count:           x264Count,
		X264Bytes:           x264Bytes,
		X264Display:         media.FormatBytes(x264Bytes),
		X265Count:           x265Count,
		X265Bytes:           x265Bytes,
		X265Display:         media.FormatBytes(x265Bytes),
		EstSavings:          estSavings,
		EstSavingsDisplay:   media.FormatBytes(estSavings),
		ScanDurationMs:      elapsed.Milliseconds(),
		ScanDurationDisplay: formatDuration(elapsed),
		Items:               dtos,
	}
}

func formatDuration(d time.Duration) string {
	totalSec := int(d.Seconds())
	min := totalSec / 60
	sec := totalSec % 60
	return fmt.Sprintf("%02d:%02d", min, sec)
}

// ExportX264Csv exports the list of x264 files to a CSV file on the Desktop
func (a *App) ExportX264Csv() (string, error) {
	a.mu.Lock()
	items := a.cachedMedia
	a.mu.Unlock()

	var x264List []media.MediaFileInfo
	for _, m := range items {
		if m.IsX264() {
			x264List = append(x264List, m)
		}
	}

	if len(x264List) == 0 {
		return "", fmt.Errorf("no x264 files available to export")
	}

	home, _ := os.UserHomeDir()
	desktop := filepath.Join(home, "Desktop")
	if _, err := os.Stat(desktop); err != nil {
		desktop = home
	}

	outPath := filepath.Join(desktop, "x264_movies_to_migrate.csv")

	var sb strings.Builder
	sb.WriteString("Title,Season,Codec,Resolution,Audio,Size_GB,FileName,FullPath\n")
	for _, m := range x264List {
		sizeGb := float64(m.FileSize) / (1024 * 1024 * 1024)
		titleEscaped := strings.ReplaceAll(m.Title, "\"", "\"\"")
		fnEscaped := strings.ReplaceAll(m.FileName, "\"", "\"\"")
		fpEscaped := strings.ReplaceAll(m.FullPath, "\"", "\"\"")

		sb.WriteString(fmt.Sprintf("\"%s\",\"%s\",\"%s\",\"%s\",\"%s %s\",%.2f,\"%s\",\"%s\"\n",
			titleEscaped,
			m.Season,
			m.VideoCodec,
			m.Resolution,
			m.AudioChannelDisplay,
			m.AudioCodec,
			sizeGb,
			fnEscaped,
			fpEscaped,
		))
	}

	err := os.WriteFile(outPath, []byte(sb.String()), 0644)
	if err != nil {
		return "", err
	}

	return outPath, nil
}

// OpenInExplorer opens the file manager and selects or navigates to the item
func (a *App) OpenInExplorer(path string) {
	openPlatformExplorer(path)
}

// OpenFile opens a file with its default registered program
func (a *App) OpenFile(path string) {
	openPlatformFile(path)
}
