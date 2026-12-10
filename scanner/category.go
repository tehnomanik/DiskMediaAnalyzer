package scanner

// CategoryID identifies a broad file category for zero-allocation aggregation.
type CategoryID uint8

const (
	CatVideo CategoryID = iota
	CatArchive
	CatAudio
	CatDocCode
	CatSystemApp
	CatImage
	CatOther
	CategoryCount
)

// CategoryStats holds total bytes per CategoryID without map hashing overhead.
type CategoryStats [CategoryCount]int64

// Add accumulates another CategoryStats into c.
func (c *CategoryStats) Add(other CategoryStats) {
	for i := range c {
		c[i] += other[i]
	}
}

var categoryNames = [CategoryCount]string{
	CatVideo:     "Video",
	CatArchive:   "Archive / Disk",
	CatAudio:     "Audio",
	CatDocCode:   "Document / Code",
	CatSystemApp: "System / App",
	CatImage:     "Image",
	CatOther:     "Other",
}

var categoryColors = [CategoryCount]string{
	CatVideo:     "#9685b3",
	CatArchive:   "#c49a6c",
	CatAudio:     "#6c9eb0",
	CatDocCode:   "#5e81ac",
	CatSystemApp: "#b86b72",
	CatImage:     "#7ea88b",
	CatOther:     "#646e82",
}

// CategoryName returns the display name for a CategoryID.
func CategoryName(id CategoryID) string {
	if id < CategoryCount {
		return categoryNames[id]
	}
	return categoryNames[CatOther]
}

// CategoryColor returns the hex color for a CategoryID.
func CategoryColor(id CategoryID) string {
	if id < CategoryCount {
		return categoryColors[id]
	}
	return categoryColors[CatOther]
}

// Read-only extension lookup table. Using categoryMap[string(buf[:n])] triggers
// the Go compiler's mapaccess1_faststr zero-copy optimization (0 allocs/op).
var categoryMap = map[string]CategoryID{
	// Video
	".mkv":  CatVideo,
	".mp4":  CatVideo,
	".avi":  CatVideo,
	".mov":  CatVideo,
	".wmv":  CatVideo,
	".m4v":  CatVideo,
	".webm": CatVideo,
	".flv":  CatVideo,
	".vob":  CatVideo,
	".ts":   CatVideo,
	".mts":  CatVideo,
	".m2ts": CatVideo,

	// Archive / Disk
	".zip":  CatArchive,
	".rar":  CatArchive,
	".7z":   CatArchive,
	".tar":  CatArchive,
	".gz":   CatArchive,
	".bz2":  CatArchive,
	".xz":   CatArchive,
	".iso":  CatArchive,
	".img":  CatArchive,
	".vmdk": CatArchive,
	".vdi":  CatArchive,
	".vhdx": CatArchive,
	".cab":  CatArchive,
	".dmg":  CatArchive,

	// Audio
	".mp3":  CatAudio,
	".flac": CatAudio,
	".wav":  CatAudio,
	".aac":  CatAudio,
	".m4a":  CatAudio,
	".ogg":  CatAudio,
	".wma":  CatAudio,
	".opus": CatAudio,
	".alac": CatAudio,
	".aiff": CatAudio,

	// Document / Code
	".pdf":  CatDocCode,
	".doc":  CatDocCode,
	".docx": CatDocCode,
	".xls":  CatDocCode,
	".xlsx": CatDocCode,
	".ppt":  CatDocCode,
	".pptx": CatDocCode,
	".txt":  CatDocCode,
	".csv":  CatDocCode,
	".json": CatDocCode,
	".xml":  CatDocCode,
	".html": CatDocCode,
	".css":  CatDocCode,
	".js":   CatDocCode,
	".go":   CatDocCode,
	".rs":   CatDocCode,
	".py":   CatDocCode,
	".c":    CatDocCode,
	".cpp":  CatDocCode,
	".h":    CatDocCode,
	".cs":   CatDocCode,
	".md":   CatDocCode,
	".sql":  CatDocCode,
	".log":  CatDocCode,

	// System / App
	".exe":   CatSystemApp,
	".dll":   CatSystemApp,
	".sys":   CatSystemApp,
	".msi":   CatSystemApp,
	".bin":   CatSystemApp,
	".app":   CatSystemApp,
	".so":    CatSystemApp,
	".dylib": CatSystemApp,
	".dat":   CatSystemApp,

	// Image
	".jpg":  CatImage,
	".jpeg": CatImage,
	".png":  CatImage,
	".gif":  CatImage,
	".webp": CatImage,
	".bmp":  CatImage,
	".svg":  CatImage,
	".raw":  CatImage,
	".tiff": CatImage,
	".ico":  CatImage,
	".psd":  CatImage,
}

// ClassifyFileName classifies a file name (or extension) into a CategoryID with zero heap allocations.
func ClassifyFileName(name string) CategoryID {
	dot := -1
	for i := len(name) - 1; i >= 0; i-- {
		c := name[i]
		if c == '.' {
			dot = i
			break
		}
		if c == '\\' || c == '/' {
			return CatOther
		}
	}
	if dot < 0 {
		return CatOther
	}
	extLen := len(name) - dot
	if extLen <= 1 || extLen > 12 {
		return CatOther
	}

	var buf [12]byte
	for i := 0; i < extLen; i++ {
		c := name[dot+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}

	if id, ok := categoryMap[string(buf[:extLen])]; ok {
		return id
	}
	return CatOther
}
