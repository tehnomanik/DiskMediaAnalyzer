package media

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	headReadSize = 64 * 1024
	deepReadSize = 256 * 1024
)

var (
	seasonRe   = regexp.MustCompile(`(?i)^(?:Season|S)[\s._-]*(\d{1,2})$`)
	specialsRe = regexp.MustCompile(`(?i)^specials$`)
	fileRe     = regexp.MustCompile(`(?i)[sS](\d{1,2})[eE]\d{1,3}`)

	reX265 = regexp.MustCompile(`(?i)\b(?:x265|h\.?265|hevc)\b`)
	reX264 = regexp.MustCompile(`(?i)\b(?:x264|h\.?264|avc1?|avc)\b`)
	reAv1  = regexp.MustCompile(`(?i)\bav1\b`)
	reXvid = regexp.MustCompile(`(?i)\b(?:xvid|divx)\b`)

	re4K   = regexp.MustCompile(`(?i)\b(?:2160p?|4k|uhd)\b`)
	re2K   = regexp.MustCompile(`(?i)\b(?:1440p?|2k)\b`)
	re1080 = regexp.MustCompile(`(?i)\b(?:1080p?|1080i|1080\b)`)
	re720  = regexp.MustCompile(`(?i)\b(?:720p?|720\b)`)
	re480  = regexp.MustCompile(`(?i)\b(?:480p?|576p?|dvd(?:rip)?)\b`)

	re71     = regexp.MustCompile(`(?i)\b(?:7\.1|7[._-]1|8ch|truehd(?:-7\.1)?|atmos)\b`)
	re51     = regexp.MustCompile(`(?i)\b(?:5\.1|5[._-]1|6ch|ddp5\.1|ac3-5\.1|dts-5\.1|aac5\.1)\b`)
	reStereo = regexp.MustCompile(`(?i)\b(?:2\.0|2[._-]0|stereo|2ch|aac2\.0)\b`)

	reTrueHD = regexp.MustCompile(`(?i)\btruehd\b`)
	reAtmos  = regexp.MustCompile(`(?i)\b(?:atmos|ddp|eac3)\b`)
	reDts    = regexp.MustCompile(`(?i)\b(?:dts-hd|dts)\b`)
	reAc3    = regexp.MustCompile(`(?i)\bac3\b`)
	reAac    = regexp.MustCompile(`(?i)\baac\b`)
	reFlac   = regexp.MustCompile(`(?i)\bflac\b`)
	reOpus   = regexp.MustCompile(`(?i)\bopus\b`)
	reGroup  = regexp.MustCompile(`(?i)\b(?:yts|yify|ion10|solar)\b`)

	headBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, headReadSize)
			return &b
		},
	}

	deepBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, deepReadSize)
			return &b
		},
	}
)

// ProbeResult holds only container-derived metadata (independent of scan rootFolder).
type ProbeResult struct {
	VideoCodec    string
	Width         int
	Height        int
	AudioCodec    string
	AudioChannels int
	Complete      bool
}

type MediaFileInfo struct {
	Title               string
	Season              string
	FileName            string
	FullPath            string
	DirectoryPath       string
	ShowDir             string
	FileSize            int64
	VideoCodec          string
	Width               int
	Height              int
	Resolution          string
	AudioChannels       int
	AudioChannelDisplay string
	AudioCodec          string
}

func (m *MediaFileInfo) IsX265() bool {
	c := strings.ToLower(m.VideoCodec)
	return strings.Contains(c, "265") || strings.Contains(c, "hevc")
}

func (m *MediaFileInfo) IsX264() bool {
	c := strings.ToLower(m.VideoCodec)
	return !m.IsX265() && (strings.Contains(c, "264") || strings.Contains(c, "avc"))
}

func IsVideoFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".mkv", ".mp4", ".m4v", ".avi", ".mov", ".ts", ".m2ts", ".webm", ".wmv":
		return true
	default:
		return false
	}
}

// updateVideoTrack applies the consistent multi-track video selection policy:
// highest pixel area (Width * Height), preferring tracks with a known codec;
// ties keep the first track in container order.
func (p *ProbeResult) updateVideoTrack(codec string, width, height int) {
	if codec == "" {
		codec = "Unknown"
	}
	curKnown := p.VideoCodec != "" && p.VideoCodec != "Unknown"
	newKnown := codec != "Unknown"
	curArea := p.Width * p.Height
	newArea := width * height

	if !curKnown && newKnown {
		p.VideoCodec = codec
		if width > 0 && height > 0 {
			p.Width, p.Height = width, height
		}
		return
	}
	if curKnown && !newKnown {
		// Fill missing dimensions on an already-known video codec without overwriting codec.
		if p.Width == 0 && width > 0 && height > 0 {
			p.Width, p.Height = width, height
		}
		return
	}
	if newArea > curArea {
		if newKnown {
			p.VideoCodec = codec
		}
		p.Width, p.Height = width, height
	}
}

func audioCodecPriority(codec string) int {
	switch strings.ToUpper(codec) {
	case "TRUEHD":
		return 7
	case "DTS":
		return 6
	case "E-AC3", "EAC3":
		return 5
	case "AC3":
		return 4
	case "FLAC":
		return 3
	case "OPUS":
		return 2
	case "AAC":
		return 2
	case "MPEG AUDIO", "MP3", "VORBIS":
		return 1
	default:
		if codec != "" {
			return 1
		}
		return 0
	}
}

// updateAudioTrack applies the consistent multi-track audio selection policy:
// highest AudioChannels wins; ties keep the first track in container order.
// When channel count is unavailable (0 on both), falls back to codec priority.
func (p *ProbeResult) updateAudioTrack(codec string, channels int) {
	if channels > p.AudioChannels {
		p.AudioChannels = channels
		p.AudioCodec = codec
		return
	}
	if channels == p.AudioChannels {
		if p.AudioCodec == "" && codec != "" {
			p.AudioCodec = codec
		} else if channels == 0 && audioCodecPriority(codec) > audioCodecPriority(p.AudioCodec) {
			p.AudioCodec = codec
		}
	}
}

// ReadMediaInfo opens and probes path using tiered pooled I/O and supplements
// any remaining unknown fields from the filename/directory structure.
func ReadMediaInfo(path string, rootFolder string, knownSize int64) MediaFileInfo {
	fileSize := knownSize
	if fileSize <= 0 {
		if fi, err := os.Stat(path); err == nil {
			fileSize = fi.Size()
		}
	}

	var probe ProbeResult
	if fileSize > 0 {
		if f, err := os.Open(path); err == nil {
			ext := strings.ToLower(filepath.Ext(path))
			probe = probeReader(f, ext, fileSize)
			_ = f.Close()
		}
	}

	return buildMediaFileInfo(path, rootFolder, fileSize, probe)
}

func buildMediaFileInfo(path, rootFolder string, fileSize int64, probe ProbeResult) MediaFileInfo {
	videoCodec := probe.VideoCodec
	if videoCodec == "" {
		videoCodec = "Unknown"
	}

	info := MediaFileInfo{
		FileName:            filepath.Base(path),
		FullPath:            path,
		DirectoryPath:       filepath.Dir(path),
		FileSize:            fileSize,
		VideoCodec:          videoCodec,
		Width:               probe.Width,
		Height:              probe.Height,
		Resolution:          "Unknown",
		AudioChannels:       probe.AudioChannels,
		AudioChannelDisplay: "Unknown",
		AudioCodec:          probe.AudioCodec,
	}

	extractTitlesAndSeason(&info, path, rootFolder)
	supplementFromFilename(&info)

	if info.Height > 0 || info.Width > 0 {
		info.Resolution = formatResolution(info.Width, info.Height)
	}
	if info.AudioChannels > 0 {
		info.AudioChannelDisplay = formatAudioChannels(info.AudioChannels)
	}

	return info
}

// probeReader inspects container metadata from r using a pooled 64 KB head buffer
// and only escalates to targeted deep reads when structural parsing is incomplete.
func probeReader(r io.ReadSeeker, ext string, fileSize int64) ProbeResult {
	res := ProbeResult{VideoCodec: "Unknown"}
	if r == nil || fileSize <= 0 {
		return res
	}

	readLen := headReadSize
	if fileSize < int64(readLen) {
		readLen = int(fileSize)
	}

	bufPtr := headBufPool.Get().(*[]byte)
	defer headBufPool.Put(bufPtr)

	headBuf := (*bufPtr)[:readLen]
	n, _ := io.ReadFull(r, headBuf)
	headBuf = headBuf[:n]
	if len(headBuf) == 0 {
		return res
	}

	switch ext {
	case ".mkv", ".webm":
		probeMatroska(r, fileSize, headBuf, &res)
	case ".mp4", ".m4v", ".mov":
		probeMP4(r, fileSize, headBuf, &res)
	case ".avi":
		parseAviBuf(headBuf, &res)
	case ".ts", ".m2ts":
		probeMPEGTS(r, fileSize, headBuf, &res)
	}

	// Only run raw signature fallback when structured container parsing did not complete.
	if !res.Complete {
		detectFromBytes(headBuf, &res)
	}

	return res
}

func matchSeasonFolder(name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	if specialsRe.MatchString(trimmed) {
		return "S00", true
	}
	if m := seasonRe.FindStringSubmatch(trimmed); len(m) > 1 {
		return fmt.Sprintf("S%02s", m[1]), true
	}
	return "", false
}

func extractTitlesAndSeason(media *MediaFileInfo, path, rootFolder string) {
	rel, err := filepath.Rel(rootFolder, path)
	if err != nil {
		rel = path
	}
	parts := strings.Split(rel, string(filepath.Separator))

	seasonIdx := -1
	for i := len(parts) - 2; i >= 0; i-- {
		if season, ok := matchSeasonFolder(parts[i]); ok {
			media.Season = season
			if i > 0 {
				media.Title = parts[i-1]
			} else {
				media.Title = filepath.Base(rootFolder)
			}
			seasonIdx = i
			break
		}
	}

	if seasonIdx < 0 {
		if len(parts) == 1 {
			if season, ok := matchSeasonFolder(filepath.Base(rootFolder)); ok {
				media.Season = season
				media.Title = filepath.Base(filepath.Dir(rootFolder))
			} else {
				media.Title = strings.TrimSuffix(media.FileName, filepath.Ext(media.FileName))
			}
		} else {
			// Preserve existing parts[0] fallback when no season folder exists.
			media.Title = parts[0]
		}
	}

	if media.Season == "" {
		if m := fileRe.FindStringSubmatch(media.FileName); len(m) > 1 {
			media.Season = fmt.Sprintf("S%02s", m[1])
		}
	}

	media.Title = strings.TrimSpace(media.Title)

	// Derive ShowDir (DirectoryPath serves as SeasonDir for TV episodes).
	if seasonIdx >= 0 {
		elems := make([]string, 0, 1+seasonIdx)
		elems = append(elems, rootFolder)
		elems = append(elems, parts[:seasonIdx]...)
		media.ShowDir = filepath.Join(elems...)
	} else {
		media.ShowDir = media.DirectoryPath
		if media.Season != "" {
			if _, isSeasonDir := matchSeasonFolder(filepath.Base(media.DirectoryPath)); isSeasonDir {
				parent := filepath.Dir(media.DirectoryPath)
				if parent != "" && parent != media.DirectoryPath {
					media.ShowDir = parent
				}
			}
		}
	}
}

// --------------------------------------------------------------------------------
// In-Memory Text Signature Fallback (only used when structured parsing is incomplete)
// --------------------------------------------------------------------------------

func detectFromBytes(buf []byte, res *ProbeResult) {
	if res.VideoCodec == "" || res.VideoCodec == "Unknown" {
		if bytes.Contains(buf, []byte("V_MPEGH/ISO/HEVC")) || bytes.Contains(buf, []byte("hvc1")) || bytes.Contains(buf, []byte("hev1")) || bytes.Contains(buf, []byte("libx265")) {
			res.VideoCodec = "x265"
		} else if bytes.Contains(buf, []byte("V_MPEG4/ISO/AVC")) || bytes.Contains(buf, []byte("avc1")) || bytes.Contains(buf, []byte("AVC1")) || bytes.Contains(buf, []byte("avc3")) || bytes.Contains(buf, []byte("libx264")) {
			res.VideoCodec = "x264"
		} else if bytes.Contains(buf, []byte("V_AV1")) || bytes.Contains(buf, []byte("av01")) {
			res.VideoCodec = "AV1"
		} else if bytes.Contains(buf, []byte("V_VP9")) || bytes.Contains(buf, []byte("vp09")) {
			res.VideoCodec = "VP9"
		} else if bytes.Contains(buf, []byte("XVID")) || bytes.Contains(buf, []byte("xvid")) {
			res.VideoCodec = "XviD"
		}
	}

	has71 := bytes.Contains(buf, []byte("7.1")) || bytes.Contains(buf, []byte("7_1")) || bytes.Contains(buf, []byte("8ch")) || bytes.Contains(buf, []byte("8 channels"))
	has51 := bytes.Contains(buf, []byte("5.1")) || bytes.Contains(buf, []byte("5_1")) || bytes.Contains(buf, []byte("6ch")) || bytes.Contains(buf, []byte("6 channels"))

	if bytes.Contains(buf, []byte("A_TRUEHD")) || bytes.Contains(buf, []byte("TrueHD")) {
		ch := 6
		if has71 {
			ch = 8
		}
		res.updateAudioTrack("TrueHD", ch)
	} else if bytes.Contains(buf, []byte("A_DTS")) || bytes.Contains(buf, []byte("DTS-HD")) || bytes.Contains(buf, []byte("dtsh")) {
		ch := 6
		if has71 {
			ch = 8
		}
		res.updateAudioTrack("DTS", ch)
	} else if bytes.Contains(buf, []byte("A_EAC3")) || bytes.Contains(buf, []byte("ec-3")) || bytes.Contains(buf, []byte("EAC3")) {
		ch := 6
		if has71 {
			ch = 8
		}
		res.updateAudioTrack("E-AC3", ch)
	} else if bytes.Contains(buf, []byte("A_AC3")) || bytes.Contains(buf, []byte("ac-3")) || bytes.Contains(buf, []byte("AC3")) {
		ch := 6
		if has71 {
			ch = 8
		}
		res.updateAudioTrack("AC3", ch)
	} else if bytes.Contains(buf, []byte("A_AAC")) || bytes.Contains(buf, []byte("mp4a")) {
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		}
		res.updateAudioTrack("AAC", ch)
	} else if bytes.Contains(buf, []byte("A_FLAC")) || bytes.Contains(buf, []byte("fLaC")) {
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		}
		res.updateAudioTrack("FLAC", ch)
	} else if bytes.Contains(buf, []byte("A_OPUS")) || bytes.Contains(buf, []byte("Opus")) {
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		}
		res.updateAudioTrack("Opus", ch)
	}
}

// --------------------------------------------------------------------------------
// Filename & Directory Fallback Parser
// --------------------------------------------------------------------------------

func supplementFromFilename(media *MediaFileInfo) {
	name := media.FileName + " " + media.DirectoryPath

	// 1. Video Codec
	if media.VideoCodec == "Unknown" {
		if reX265.MatchString(name) {
			media.VideoCodec = "x265"
		} else if reX264.MatchString(name) {
			media.VideoCodec = "x264"
		} else if reAv1.MatchString(name) {
			media.VideoCodec = "AV1"
		} else if reXvid.MatchString(name) {
			media.VideoCodec = "XviD"
		}
	}

	// 2. Resolution
	if media.Height == 0 {
		if re4K.MatchString(name) {
			media.Width, media.Height = 3840, 2160
		} else if re2K.MatchString(name) {
			media.Width, media.Height = 2560, 1440
		} else if re1080.MatchString(name) {
			media.Width, media.Height = 1920, 1080
		} else if re720.MatchString(name) {
			media.Width, media.Height = 1280, 720
		} else if re480.MatchString(name) {
			media.Width, media.Height = 720, 480
		}
	}

	// 3. Audio Channels
	if re71.MatchString(name) && media.AudioChannels < 8 {
		media.AudioChannels = 8
		if media.AudioCodec == "" {
			media.AudioCodec = "7.1"
		}
	} else if re51.MatchString(name) && media.AudioChannels < 6 {
		media.AudioChannels = 6
	} else if media.AudioChannels == 0 && reStereo.MatchString(name) {
		media.AudioChannels = 2
	}

	// 4. Audio Codec
	if media.AudioCodec == "" || media.AudioCodec == "7.1" {
		if reTrueHD.MatchString(name) {
			media.AudioCodec = "TrueHD"
		} else if reAtmos.MatchString(name) {
			media.AudioCodec = "E-AC3"
		} else if reDts.MatchString(name) {
			media.AudioCodec = "DTS"
		} else if reAc3.MatchString(name) {
			media.AudioCodec = "AC3"
		} else if reAac.MatchString(name) {
			media.AudioCodec = "AAC"
			if media.AudioChannels == 0 {
				media.AudioChannels = 2
			}
		} else if reFlac.MatchString(name) {
			media.AudioCodec = "FLAC"
			if media.AudioChannels == 0 {
				media.AudioChannels = 2
			}
		} else if reOpus.MatchString(name) {
			media.AudioCodec = "Opus"
			if media.AudioChannels == 0 {
				media.AudioChannels = 2
			}
		} else if reGroup.MatchString(name) {
			media.AudioCodec = "AAC"
			if media.AudioChannels == 0 {
				media.AudioChannels = 2
			}
		}
	}
}

func cleanAudioCodecID(codecID string) string {
	c := strings.ToUpper(strings.TrimPrefix(codecID, "A_"))
	switch {
	case strings.Contains(c, "AC3"):
		return "AC3"
	case strings.Contains(c, "EAC3"):
		return "E-AC3"
	case strings.Contains(c, "DTS"):
		return "DTS"
	case strings.Contains(c, "TRUEHD"):
		return "TrueHD"
	case strings.Contains(c, "AAC"):
		return "AAC"
	case strings.Contains(c, "FLAC"):
		return "FLAC"
	case strings.Contains(c, "OPUS"):
		return "Opus"
	case strings.Contains(c, "VORBIS"):
		return "Vorbis"
	default:
		return c
	}
}

func FormatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func formatResolution(width, height int) string {
	if height >= 2000 || width >= 3800 {
		return "2160p (4K)"
	} else if height >= 1400 || width >= 2500 {
		return "1440p (2K)"
	} else if height >= 1000 || width >= 1900 {
		return "1080p (FHD)"
	} else if height >= 700 || width >= 1200 {
		return "720p (HD)"
	} else if height >= 450 || width >= 700 {
		return "480p (SD)"
	} else if height > 0 {
		return fmt.Sprintf("%dx%d", width, height)
	}
	return "Unknown"
}

func formatAudioChannels(channels int) string {
	switch {
	case channels >= 8:
		return "7.1"
	case channels >= 6:
		return "5.1"
	case channels >= 3:
		return fmt.Sprintf("%d.0", channels)
	case channels == 2:
		return "2.0 (Stereo)"
	case channels == 1:
		return "1.0 (Mono)"
	default:
		return fmt.Sprintf("%d ch", channels)
	}
}
