package scanner

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type DiskEntry struct {
	Name      string
	Path      string
	IsDir     bool
	Size      int64
	FileCount int
}

type TopFile struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Extension string `json:"extension"`
}

type ScanOutput struct {
	Entries       []DiskEntry
	TopFiles      []TopFile
	CategoryBytes map[string]int64
}

// GetCategory classifies a file extension into broad media/data categories
func GetCategory(ext string) string {
	ext = strings.ToLower(ext)
	switch ext {
	case ".mkv", ".mp4", ".avi", ".mov", ".wmv", ".m4v", ".webm", ".flv", ".vob", ".ts", ".mts", ".m2ts":
		return "Video"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz", ".iso", ".img", ".vmdk", ".vdi", ".vhdx", ".cab", ".dmg":
		return "Archive / Disk"
	case ".mp3", ".flac", ".wav", ".aac", ".m4a", ".ogg", ".wma", ".opus", ".alac", ".aiff":
		return "Audio"
	case ".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".txt", ".csv", ".json", ".xml", ".html", ".css", ".js", ".go", ".rs", ".py", ".c", ".cpp", ".h", ".cs", ".md", ".sql", ".log":
		return "Document / Code"
	case ".exe", ".dll", ".sys", ".msi", ".bin", ".app", ".so", ".dylib", ".dat":
		return "System / App"
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg", ".raw", ".tiff", ".ico", ".psd":
		return "Image"
	default:
		return "Other"
	}
}

func insertTopFile(list *[]TopFile, item TopFile, limit int) {
	if len(*list) < limit {
		*list = append(*list, item)
		if len(*list) == limit {
			sort.Slice(*list, func(i, j int) bool {
				return (*list)[i].Size > (*list)[j].Size
			})
		}
		return
	}

	if item.Size <= (*list)[limit-1].Size {
		return
	}

	// Replace the smallest element
	(*list)[limit-1] = item
	// Bubble up to its sorted position
	for i := limit - 1; i > 0; i-- {
		if (*list)[i].Size > (*list)[i-1].Size {
			(*list)[i], (*list)[i-1] = (*list)[i-1], (*list)[i]
		} else {
			break
		}
	}
}

// ScanImmediateChildren traverses immediate children and aggregates directory stats, top 20 files, and category distributions
func ScanImmediateChildren(rootPath string) ScanOutput {
	files, err := os.ReadDir(rootPath)
	if err != nil {
		return ScanOutput{}
	}

	entries := make([]DiskEntry, len(files))
	numWorkers := 8
	if len(files) < numWorkers {
		numWorkers = len(files)
	}

	type childTask struct {
		index int
		entry os.DirEntry
	}

	tasks := make(chan childTask, len(files))
	var wg sync.WaitGroup

	workerTopFiles := make([][]TopFile, numWorkers)
	workerCats := make([]map[string]int64, numWorkers)
	for i := 0; i < numWorkers; i++ {
		workerCats[i] = make(map[string]int64)
	}

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		workerIdx := w
		go func() {
			defer wg.Done()
			for t := range tasks {
				fullPath := filepath.Join(rootPath, t.entry.Name())
				isDir := t.entry.IsDir()

				var size int64
				var count int

				if isDir {
					size, count = calcDirStats(fullPath, &workerTopFiles[workerIdx], workerCats[workerIdx])
				} else {
					if info, err := t.entry.Info(); err == nil {
						size = info.Size()
						count = 1
						ext := filepath.Ext(t.entry.Name())
						workerCats[workerIdx][GetCategory(ext)] += size
						insertTopFile(&workerTopFiles[workerIdx], TopFile{
							Name:      t.entry.Name(),
							Path:      fullPath,
							Size:      size,
							Extension: ext,
						}, 20)
					}
				}

				entries[t.index] = DiskEntry{
					Name:      t.entry.Name(),
					Path:      fullPath,
					IsDir:     isDir,
					Size:      size,
					FileCount: count,
				}
			}
		}()
	}

	for i, f := range files {
		tasks <- childTask{index: i, entry: f}
	}
	close(tasks)

	wg.Wait()

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Size > entries[j].Size
	})

	// Merge categories across all workers
	globalCats := make(map[string]int64)
	for _, m := range workerCats {
		for k, v := range m {
			globalCats[k] += v
		}
	}

	// Merge top files across all workers
	var mergedTop []TopFile
	for _, tfList := range workerTopFiles {
		mergedTop = append(mergedTop, tfList...)
	}
	sort.Slice(mergedTop, func(i, j int) bool {
		return mergedTop[i].Size > mergedTop[j].Size
	})
	if len(mergedTop) > 20 {
		mergedTop = mergedTop[:20]
	}

	return ScanOutput{
		Entries:       entries,
		TopFiles:      mergedTop,
		CategoryBytes: globalCats,
	}
}

func calcDirStats(dir string, topFiles *[]TopFile, cats map[string]int64) (int64, int) {
	var totalSize int64
	var count int

	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		// Skip traversing into symlinks / junctions to prevent infinite loops and stalls
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				sz := info.Size()
				totalSize += sz
				count++
				ext := filepath.Ext(d.Name())
				cats[GetCategory(ext)] += sz
				insertTopFile(topFiles, TopFile{
					Name:      d.Name(),
					Path:      path,
					Size:      sz,
					Extension: ext,
				}, 20)
			}
		}
		return nil
	})

	return totalSize, count
}
