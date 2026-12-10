package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var (
	seasonRe = regexp.MustCompile(`(?i)^(?:Season\s*|S)(\d{1,2})$`)
	fileRe   = regexp.MustCompile(`(?i)[sS](\d{1,2})[eE]\d{1,2}`)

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
			b := make([]byte, 512*1024)
			return &b
		},
	}
)

type MediaFileInfo struct {
	Title               string
	Season              string
	FileName            string
	FullPath            string
	DirectoryPath       string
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

// ReadMediaInfo reads and parses media metadata using high-performance single-pass I/O.
func ReadMediaInfo(path string, rootFolder string, knownSize int64) MediaFileInfo {
	fileSize := knownSize
	if fileSize <= 0 {
		if fi, err := os.Stat(path); err == nil {
			fileSize = fi.Size()
		}
	}

	media := MediaFileInfo{
		FileName:            filepath.Base(path),
		FullPath:            path,
		DirectoryPath:       filepath.Dir(path),
		FileSize:            fileSize,
		VideoCodec:          "Unknown",
		Resolution:          "Unknown",
		AudioChannelDisplay: "Unknown",
	}

	extractTitlesAndSeason(&media, path, rootFolder)

	if fileSize > 0 {
		f, err := os.Open(path)
		if err == nil {
			defer f.Close()

			readLen := int(fileSize)
			if readLen > 512*1024 {
				readLen = 512 * 1024
			}
			bufPtr := headBufPool.Get().(*[]byte)
			defer headBufPool.Put(bufPtr)

			headBuf := (*bufPtr)[:readLen]
			n, _ := io.ReadFull(f, headBuf)
			headBuf = headBuf[:n]

			ext := strings.ToLower(filepath.Ext(path))

			if ext == ".mkv" || ext == ".webm" {
				if len(headBuf) >= 4 && headBuf[0] == 0x1A && headBuf[1] == 0x45 && headBuf[2] == 0xDF && headBuf[3] == 0xA3 {
					parseMatroskaTracks(headBuf, &media)

					// Only read forward if video codec or audio codec wasn't resolved in the first 512KB
					if (media.VideoCodec == "Unknown" || media.AudioCodec == "") && int64(len(headBuf)) < fileSize {
						extra := make([]byte, 1024*1024)
						if en, err := f.Read(extra); err == nil && en > 0 {
							headBuf = append(headBuf, extra[:en]...)
							parseMatroskaTracks(headBuf, &media)
						}
					}
				}
			} else if ext == ".mp4" || ext == ".m4v" || ext == ".mov" {
				parseMp4Accurate(f, fileSize, headBuf, &media)
			} else if ext == ".avi" {
				parseAviBuf(headBuf, &media)
			}

			// In-Memory Signature Scan (100% CPU, ZERO disk reads!)
			if media.VideoCodec == "Unknown" || media.Height == 0 || media.AudioCodec == "" {
				detectFromBytes(headBuf, &media)
			}
		}
	}

	supplementFromFilename(&media)

	if media.Height > 0 || media.Width > 0 {
		media.Resolution = formatResolution(media.Width, media.Height)
	}
	if media.AudioChannels > 0 {
		media.AudioChannelDisplay = formatAudioChannels(media.AudioChannels)
	}

	return media
}

func extractTitlesAndSeason(media *MediaFileInfo, path, rootFolder string) {
	rel, err := filepath.Rel(rootFolder, path)
	if err != nil {
		rel = path
	}
	parts := strings.Split(rel, string(filepath.Separator))

	if len(parts) == 1 {
		media.Title = strings.TrimSuffix(media.FileName, filepath.Ext(media.FileName))
	} else if len(parts) == 2 {
		media.Title = parts[0]
	} else if len(parts) >= 3 {
		if m := seasonRe.FindStringSubmatch(parts[1]); len(m) > 1 {
			media.Title = parts[0]
			media.Season = fmt.Sprintf("S%02s", m[1])
		} else if m := seasonRe.FindStringSubmatch(parts[2]); len(m) > 1 {
			media.Title = parts[1]
			media.Season = fmt.Sprintf("S%02s", m[1])
		} else {
			media.Title = parts[0]
		}
	}

	if media.Season == "" {
		if m := fileRe.FindStringSubmatch(media.FileName); len(m) > 1 {
			media.Season = fmt.Sprintf("S%02s", m[1])
		}
	}
}

// --------------------------------------------------------------------------------
// 1. Matroska (.mkv, .webm) EBML In-Memory Parser
// --------------------------------------------------------------------------------

func findMatroskaTracks(buf []byte) int {
	needle := []byte{0x16, 0x54, 0xAE, 0x6B}
	offset := 0
	for {
		idx := bytes.Index(buf[offset:], needle)
		if idx == -1 {
			break
		}
		realIdx := offset + idx
		// Ignore if this is a SeekID inside SeekHead (preceded by 0x53, 0xAB)
		isSeekID := false
		if realIdx >= 2 && buf[realIdx-2] == 0x53 && buf[realIdx-1] == 0xAB {
			isSeekID = true
		} else if realIdx >= 3 && buf[realIdx-3] == 0x53 && buf[realIdx-2] == 0xAB {
			isSeekID = true
		}
		if !isSeekID {
			return realIdx
		}
		offset = realIdx + 4
	}
	return -1
}

func parseMatroskaTracks(buf []byte, media *MediaFileInfo) {
	tracksIdx := findMatroskaTracks(buf)
	var tracksBuf []byte
	if tracksIdx != -1 {
		pos := tracksIdx + 4
		tracksLen := readEbmlVarint(buf, &pos)
		end := len(buf)
		if tracksLen > 0 && pos+int(tracksLen) < len(buf) {
			end = pos + int(tracksLen)
		}
		tracksBuf = buf[pos:end]
	} else {
		tracksBuf = buf
	}

	bytesRead := len(tracksBuf)
	pos := 0

	for pos < bytesRead-4 {
		if tracksBuf[pos] == 0xAE { // TrackEntry
			pos++
			entryLen := readEbmlVarint(tracksBuf[:bytesRead], &pos)
			if entryLen == 0 {
				continue
			}

			entryEnd := bytesRead
			if entryLen > 0 && pos+int(entryLen) < bytesRead {
				entryEnd = pos + int(entryLen)
			}

			var trackType uint32
			var codecID string
			var codecPrivate []byte
			var width, height, channels int

			for pos < entryEnd {
				elemID := readEbmlID(tracksBuf[:entryEnd], &pos)
				elemSize := readEbmlVarint(tracksBuf[:entryEnd], &pos)
				if elemSize < 0 || pos+int(elemSize) > entryEnd {
					break
				}

				sz := int(elemSize)
				valBytes := tracksBuf[pos : pos+sz]

				switch elemID {
				case 0x83: // TrackType (1=Video, 2=Audio)
					trackType = uint32(readEbmlUint(valBytes))
				case 0x86: // CodecID
					codecID = string(valBytes)
				case 0x63A2: // CodecPrivate
					codecPrivate = valBytes
				case 0xE0: // VideoSettings
					vEnd := pos + sz
					vPos := pos
					for vPos < vEnd {
						vID := readEbmlID(tracksBuf[:vEnd], &vPos)
						vSz := readEbmlVarint(tracksBuf[:vEnd], &vPos)
						if vSz < 0 || vPos+int(vSz) > vEnd {
							break
						}
						vVal := tracksBuf[vPos : vPos+int(vSz)]
						if vID == 0xB0 { // PixelWidth
							width = int(readEbmlUint(vVal))
						} else if vID == 0xBA { // PixelHeight
							height = int(readEbmlUint(vVal))
						} else if vID == 0x54B0 && width == 0 {
							width = int(readEbmlUint(vVal))
						} else if vID == 0x54BA && height == 0 {
							height = int(readEbmlUint(vVal))
						}
						vPos += int(vSz)
					}
				case 0xE1: // AudioSettings
					aEnd := pos + sz
					aPos := pos
					for aPos < aEnd {
						aID := readEbmlID(tracksBuf[:aEnd], &aPos)
						aSz := readEbmlVarint(tracksBuf[:aEnd], &aPos)
						if aSz < 0 || aPos+int(aSz) > aEnd {
							break
						}
						aVal := tracksBuf[aPos : aPos+int(aSz)]
						if aID == 0x9F { // Channels
							channels = int(readEbmlUint(aVal))
						}
						aPos += int(aSz)
					}
				}

				pos += sz
			}

			if trackType == 1 { // Video Track
				idUpper := strings.ToUpper(codecID)
				if strings.Contains(idUpper, "HEVC") || strings.Contains(idUpper, "H265") || strings.Contains(idUpper, "X265") {
					media.VideoCodec = "x265"
				} else if strings.Contains(idUpper, "AVC") || strings.Contains(idUpper, "H264") || strings.Contains(idUpper, "X264") || strings.Contains(idUpper, "AVC1") {
					media.VideoCodec = "x264"
				} else if strings.Contains(idUpper, "AV1") {
					media.VideoCodec = "AV1"
				} else if strings.Contains(idUpper, "VP9") {
					media.VideoCodec = "VP9"
				} else if strings.Contains(idUpper, "VFW") && len(codecPrivate) >= 20 {
					fourcc := strings.ToUpper(string(codecPrivate[16:20]))
					if fourcc == "AVC1" || fourcc == "H264" || fourcc == "X264" || fourcc == "DAVC" {
						media.VideoCodec = "x264"
					} else if fourcc == "HEVC" || fourcc == "H265" || fourcc == "X265" {
						media.VideoCodec = "x265"
					} else if fourcc == "XVID" || fourcc == "DIVX" || fourcc == "DX50" {
						media.VideoCodec = "XviD"
					} else {
						media.VideoCodec = fourcc
					}
					if width == 0 && len(codecPrivate) >= 8 {
						w := binary.LittleEndian.Uint32(codecPrivate[4:8])
						if w > 0 {
							width = int(w)
						}
					}
					if height == 0 && len(codecPrivate) >= 12 {
						h := int32(binary.LittleEndian.Uint32(codecPrivate[8:12]))
						if h < 0 {
							h = -h
						}
						if h > 0 {
							height = int(h)
						}
					}
				} else if codecID != "" {
					media.VideoCodec = strings.TrimPrefix(codecID, "V_")
				}

				if width > 0 {
					media.Width = width
				}
				if height > 0 {
					media.Height = height
				}
			} else if trackType == 2 { // Audio Track
				finalChannels := channels

				// Inspect AudioSpecificConfig in CodecPrivate for AAC
				idUpper := strings.ToUpper(codecID)
				if strings.Contains(idUpper, "AAC") {
					if media.AudioCodec == "" {
						media.AudioCodec = "AAC"
					}
					if len(codecPrivate) >= 2 {
						if ascCh := parseAscChannels(codecPrivate); ascCh > 0 {
							if ascCh > finalChannels {
								finalChannels = ascCh
							}
						}
					}
				}

				// Select the highest channel track (e.g. 5.1 or 7.1 main track instead of 2.0 commentary)
				if finalChannels > media.AudioChannels {
					media.AudioChannels = finalChannels
					media.AudioCodec = cleanAudioCodecID(codecID)
				} else if media.AudioCodec == "" && codecID != "" {
					media.AudioCodec = cleanAudioCodecID(codecID)
				}
			}
		} else {
			pos++
		}
	}

	// Direct scan fallback for PixelWidth (0xB0) and PixelHeight (0xBA) if structured walk didn't find them
	if media.Width == 0 || media.Height == 0 {
		for k := 0; k < len(buf)-8; k++ {
			if buf[k] == 0xB0 && (buf[k+1] == 0x82 || buf[k+1] == 0x81 || buf[k+1] == 0x84) {
				sz := int(buf[k+1] & 0x7F)
				if k+2+sz <= len(buf) {
					w := int(readEbmlUint(buf[k+2 : k+2+sz]))
					if w >= 160 && w <= 8192 && media.Width == 0 {
						media.Width = w
					}
				}
			}
			if buf[k] == 0xBA && (buf[k+1] == 0x82 || buf[k+1] == 0x81 || buf[k+1] == 0x84) {
				sz := int(buf[k+1] & 0x7F)
				if k+2+sz <= len(buf) {
					h := int(readEbmlUint(buf[k+2 : k+2+sz]))
					if h >= 120 && h <= 8192 && media.Height == 0 {
						media.Height = h
					}
				}
			}
		}
	}
}

func readEbmlID(buf []byte, pos *int) uint32 {
	if *pos >= len(buf) {
		return 0
	}
	b := buf[*pos]
	numBytes := 1
	if (b & 0x80) != 0 {
		numBytes = 1
	} else if (b & 0x40) != 0 {
		numBytes = 2
	} else if (b & 0x20) != 0 {
		numBytes = 3
	} else if (b & 0x10) != 0 {
		numBytes = 4
	}

	if *pos+numBytes > len(buf) {
		return 0
	}

	var id uint32
	for i := 0; i < numBytes; i++ {
		id = (id << 8) | uint32(buf[*pos])
		*pos++
	}
	return id
}

func readEbmlVarint(buf []byte, pos *int) int64 {
	if *pos >= len(buf) {
		return -1
	}
	b := buf[*pos]
	numBytes := 0
	var mask byte

	if (b & 0x80) != 0 {
		numBytes, mask = 1, 0x7F
	} else if (b & 0x40) != 0 {
		numBytes, mask = 2, 0x3F
	} else if (b & 0x20) != 0 {
		numBytes, mask = 3, 0x1F
	} else if (b & 0x10) != 0 {
		numBytes, mask = 4, 0x0F
	} else if (b & 0x08) != 0 {
		numBytes, mask = 5, 0x07
	} else if (b & 0x04) != 0 {
		numBytes, mask = 6, 0x03
	} else if (b & 0x02) != 0 {
		numBytes, mask = 7, 0x01
	} else if (b & 0x01) != 0 {
		numBytes, mask = 8, 0x00
	} else {
		return -1
	}

	if *pos+numBytes > len(buf) {
		return -1
	}

	val := int64(buf[*pos] & mask)
	*pos++
	for i := 1; i < numBytes; i++ {
		val = (val << 8) | int64(buf[*pos])
		*pos++
	}
	return val
}

func readEbmlUint(buf []byte) uint64 {
	var val uint64
	for _, b := range buf {
		val = (val << 8) | uint64(b)
	}
	return val
}

// --------------------------------------------------------------------------------
// 2. Accurate MP4 / MOV Parser with Precise moov Location and 5.1/7.1 AAC Detection
// --------------------------------------------------------------------------------

func parseMp4Accurate(f *os.File, fileSize int64, headBuf []byte, media *MediaFileInfo) {
	moovIdx := bytes.Index(headBuf, []byte("moov"))

	if moovIdx != -1 {
		// Scan moov chunk directly from headBuf first!
		scanMp4Moov(headBuf[moovIdx:], media)

		// If video codec, height, and audio codec were already found in the initial 512KB, DO NOT read more!
		if media.VideoCodec != "Unknown" && media.AudioCodec != "" && media.Height > 0 {
			return
		}

		// moov is in headBuf: check total size of moov
		var moovSize int64 = 0
		if moovIdx >= 4 {
			moovSize = int64(binary.BigEndian.Uint32(headBuf[moovIdx-4 : moovIdx]))
		}

		// Only read further if we still miss video codec or audio codec
		if (media.VideoCodec == "Unknown" || media.AudioCodec == "") && int64(len(headBuf)) < fileSize {
			readSize := int(moovSize)
			if readSize <= 0 || readSize > 2*1024*1024 {
				readSize = 2 * 1024 * 1024 // 2 MB is plenty for faststart moov sample tables
			}
			moovStart := int64(moovIdx - 4)
			if moovStart < 0 {
				moovStart = int64(moovIdx)
			}
			moovBuf := make([]byte, readSize)
			if _, err := f.Seek(moovStart, io.SeekStart); err == nil {
				if n, err := io.ReadFull(f, moovBuf); err == nil || n > 0 {
					scanMp4Moov(moovBuf[:n], media)
					return
				}
			}
		}
		return
	} else {
		// Walk top-level box headers to find exact moov offset
		var pos int64 = 0
		var moovOffset int64 = -1
		var moovSize int64 = 0

		header := make([]byte, 16)
		for pos+8 <= fileSize {
			if _, err := f.Seek(pos, io.SeekStart); err != nil {
				break
			}
			if _, err := io.ReadFull(f, header[:8]); err != nil {
				break
			}

			boxSize := int64(binary.BigEndian.Uint32(header[0:4]))
			boxType := string(header[4:8])

			if boxSize == 1 {
				// 64-bit size
				if _, err := io.ReadFull(f, header[8:16]); err == nil {
					boxSize = int64(binary.BigEndian.Uint64(header[8:16]))
				}
			} else if boxSize == 0 {
				boxSize = fileSize - pos
			}

			if boxSize < 8 {
				break
			}

			if boxType == "moov" {
				moovOffset = pos
				moovSize = boxSize
				break
			}

			pos += boxSize
		}

		if moovOffset != -1 {
			readSize := int(moovSize)
			if readSize > 4*1024*1024 {
				readSize = 4 * 1024 * 1024
			}
			moovBuf := make([]byte, readSize)
			if _, err := f.Seek(moovOffset, io.SeekStart); err == nil {
				if n, err := io.ReadFull(f, moovBuf); err == nil || n > 0 {
					scanMp4Moov(moovBuf[:n], media)
				}
			}
		} else {
			// Fallback: Read last 4 MB of the file
			tailSize := int(fileSize)
			if tailSize > 4*1024*1024 {
				tailSize = 4 * 1024 * 1024
			}
			tailBuf := make([]byte, tailSize)
			if _, err := f.Seek(-int64(tailSize), io.SeekEnd); err == nil {
				if n, err := io.ReadFull(f, tailBuf); err == nil || n > 0 {
					scanMp4Moov(tailBuf[:n], media)
				}
			}
		}
	}
}

func scanMp4Moov(data []byte, media *MediaFileInfo) {
	if len(data) < 36 {
		return
	}

	for i := 0; i <= len(data)-36; i++ {
		tag := data[i : i+4]

		// Real Visual Sample Entries have 6 zero reserved bytes at i+4..i+10
		// (This filters out 'ftyp' compatible brand strings like "avc1" / "hvc1")
		isSampleEntry := false
		if i+10 <= len(data) {
			isSampleEntry = (data[i+4] == 0 && data[i+5] == 0 && data[i+6] == 0 && data[i+7] == 0 && data[i+8] == 0 && data[i+9] == 0)
		}

		// Video FourCCs
		if bytes.EqualFold(tag, []byte("avc1")) || bytes.EqualFold(tag, []byte("avc3")) || bytes.EqualFold(tag, []byte("h264")) || bytes.EqualFold(tag, []byte("x264")) {
			media.VideoCodec = "x264"
			if isSampleEntry {
				extractMp4Dimensions(data, i, media)
			}
		} else if bytes.EqualFold(tag, []byte("hvc1")) || bytes.EqualFold(tag, []byte("hev1")) || bytes.EqualFold(tag, []byte("h265")) || bytes.EqualFold(tag, []byte("x265")) {
			media.VideoCodec = "x265"
			if isSampleEntry {
				extractMp4Dimensions(data, i, media)
			}
		} else if bytes.Equal(tag, []byte("av01")) {
			media.VideoCodec = "AV1"
			if isSampleEntry {
				extractMp4Dimensions(data, i, media)
			}
		} else if bytes.Equal(tag, []byte("vp09")) {
			media.VideoCodec = "VP9"
			if isSampleEntry {
				extractMp4Dimensions(data, i, media)
			}
		} else if bytes.EqualFold(tag, []byte("mp4v")) {
			if media.VideoCodec == "Unknown" {
				media.VideoCodec = "MPEG4"
			}
			if isSampleEntry {
				extractMp4Dimensions(data, i, media)
			}
		}

		// Audio FourCCs: mp4a (AAC), ac-3, ec-3, dtsh, dtsl, Opus, fLaC
		if bytes.EqualFold(tag, []byte("mp4a")) {
			if media.AudioCodec == "" {
				media.AudioCodec = "AAC"
			}
			ch := 2
			// Parse true channel configuration from esds descriptor (handles 5.1 and 7.1 accurately)
			if esdsCh := parseEsdsChannelConfig(data[i:]); esdsCh > 0 {
				ch = esdsCh
			} else {
				extractMp4AudioChannels(data, i, media)
				if media.AudioChannels > 0 {
					ch = media.AudioChannels
				}
			}
			if ch > media.AudioChannels {
				media.AudioChannels = ch
			}
			if media.AudioChannels == 0 {
				media.AudioChannels = 2 // Default AAC to Stereo if no channel header was detected
			}
		} else if bytes.Equal(tag, []byte("ac-3")) {
			ch := parseDac3Channels(data[i:])
			if ch == 0 {
				extractMp4AudioChannels(data, i, media)
				ch = media.AudioChannels
			}
			if ch == 0 {
				ch = 2
			}
			if media.AudioCodec == "" || ch > media.AudioChannels {
				media.AudioCodec = "AC3"
				media.AudioChannels = ch
			}
		} else if bytes.Equal(tag, []byte("ec-3")) {
			ch := 6 // Default E-AC3 is standard 5.1
			extractMp4AudioChannels(data, i, media)
			if media.AudioChannels > ch {
				ch = media.AudioChannels
			}
			if media.AudioCodec == "" || ch > media.AudioChannels {
				media.AudioCodec = "E-AC3"
				media.AudioChannels = ch
			}
		} else if bytes.Equal(tag, []byte("dtsh")) || bytes.Equal(tag, []byte("dtsl")) {
			if media.AudioCodec == "" {
				media.AudioCodec = "DTS"
			}
			extractMp4AudioChannels(data, i, media)
		} else if bytes.EqualFold(tag, []byte("opus")) {
			if media.AudioCodec == "" {
				media.AudioCodec = "Opus"
			}
			extractMp4AudioChannels(data, i, media)
		} else if bytes.Equal(tag, []byte("fLaC")) {
			if media.AudioCodec == "" {
				media.AudioCodec = "FLAC"
			}
			extractMp4AudioChannels(data, i, media)
		}
	}

	// Always extract track dimensions from 'tkhd' boxes (100% reliable for all MP4 tracks)
	extractTkhdDimensions(data, media)
}

func extractTkhdDimensions(data []byte, media *MediaFileInfo) {
	for i := 0; i <= len(data)-88; i++ {
		if bytes.Equal(data[i:i+4], []byte("tkhd")) {
			version := data[i+4]
			var w, h int
			if version == 0 && i+88 <= len(data) {
				w = int(binary.BigEndian.Uint16(data[i+80 : i+82]))
				h = int(binary.BigEndian.Uint16(data[i+84 : i+86]))
			} else if version != 0 && i+100 <= len(data) {
				w = int(binary.BigEndian.Uint16(data[i+92 : i+94]))
				h = int(binary.BigEndian.Uint16(data[i+96 : i+98]))
			}

			if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
				if media.Width == 0 || w > media.Width {
					media.Width = w
					media.Height = h
				}
			}
		}
	}
}

func parseEsdsChannelConfig(data []byte) int {
	idx := bytes.Index(data, []byte("esds"))
	if idx == -1 {
		return 0
	}

	esdsData := data[idx:]
	searchEnd := len(esdsData)
	if searchEnd > 256 {
		searchEnd = 256
	}

	// Look for tag 0x05 (DecoderSpecificInfo)
	for i := 4; i < searchEnd-4; i++ {
		if esdsData[i] == 0x05 {
			p := i + 1
			for p < searchEnd && (esdsData[p]&0x80) != 0 {
				p++
			}
			ascStart := p + 1
			if ascStart+2 <= len(esdsData) {
				return parseAscChannels(esdsData[ascStart:])
			}
		}
	}
	return 0
}

func parseAscChannels(asc []byte) int {
	if len(asc) < 2 {
		return 0
	}

	audioObjectType := (asc[0] >> 3) & 0x1F
	var channelConfig int

	if audioObjectType == 31 && len(asc) >= 3 {
		samplingFreqIndex := ((asc[1] & 0x07) << 1) | ((asc[2] >> 7) & 0x01)
		if samplingFreqIndex == 15 && len(asc) >= 6 {
			channelConfig = int((asc[5] >> 3) & 0x0F)
		} else {
			channelConfig = int((asc[2] >> 3) & 0x0F)
		}
	} else {
		samplingFreqIndex := ((asc[0] & 0x07) << 1) | ((asc[1] >> 7) & 0x01)
		if samplingFreqIndex == 15 && len(asc) >= 5 {
			channelConfig = int((asc[4] >> 3) & 0x0F)
		} else {
			channelConfig = int((asc[1] >> 3) & 0x0F)
		}
	}

	switch channelConfig {
	case 1:
		return 1 // Mono
	case 2:
		return 2 // Stereo
	case 3:
		return 3
	case 4:
		return 4
	case 5:
		return 5
	case 6:
		return 6 // 5.1 Surround!
	case 7, 11, 12, 14:
		return 8 // 7.1 Surround!
	default:
		return 0
	}
}

func parseDac3Channels(data []byte) int {
	idx := bytes.Index(data, []byte("dac3"))
	if idx == -1 || idx+6 > len(data) {
		return 0
	}
	b1 := data[idx+5]
	acmod := (b1 >> 3) & 0x07
	lfeon := (b1 >> 2) & 0x01
	ch := 2
	switch acmod {
	case 1:
		ch = 1 // Mono
	case 2:
		ch = 2 // Stereo
	case 3:
		ch = 3
	case 4:
		ch = 3
	case 5:
		ch = 4
	case 6:
		ch = 4
	case 7:
		ch = 5 // 5 channels
	}
	if lfeon == 1 {
		ch++ // 5.1, 2.1, etc.
	}
	return ch
}

func extractMp4Dimensions(data []byte, fourccPos int, media *MediaFileInfo) {
	if fourccPos+32 <= len(data) && media.Height == 0 {
		w := int(binary.BigEndian.Uint16(data[fourccPos+28 : fourccPos+30]))
		h := int(binary.BigEndian.Uint16(data[fourccPos+30 : fourccPos+32]))
		if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
			media.Width = w
			media.Height = h
		}
	}
}

func extractMp4AudioChannels(data []byte, fourccPos int, media *MediaFileInfo) {
	if fourccPos+22 <= len(data) {
		ch := int(binary.BigEndian.Uint16(data[fourccPos+20 : fourccPos+22]))
		if ch > 0 && ch <= 16 && ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	}
}

// --------------------------------------------------------------------------------
// 3. Complete AVI Parser with avih & strf BITMAPINFOHEADER and Audio Detection
// --------------------------------------------------------------------------------

func parseAviBuf(buf []byte, media *MediaFileInfo) {
	// 1. Check avih for Main AVI Header width and height
	if avihIdx := bytes.Index(buf, []byte("avih")); avihIdx != -1 {
		if avihIdx+48 <= len(buf) {
			w := int(binary.LittleEndian.Uint32(buf[avihIdx+40 : avihIdx+44]))
			h := int(binary.LittleEndian.Uint32(buf[avihIdx+44 : avihIdx+48]))
			if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
				media.Width = w
				media.Height = h
			}
		}
	}

	// 2. Scan for video FourCC in 'vids'
	for i := 0; i < len(buf)-24; i++ {
		if bytes.Equal(buf[i:i+4], []byte("vids")) {
			fourcc := strings.ToUpper(string(buf[i+4 : i+8]))
			switch fourcc {
			case "AVC1", "H264", "X264", "DAVC":
				media.VideoCodec = "x264"
			case "HEVC", "H265", "X265":
				media.VideoCodec = "x265"
			case "XVID", "DIVX", "DX50", "MP4V":
				media.VideoCodec = "XviD"
			default:
				media.VideoCodec = fourcc
			}
			break
		}
	}

	// 3. Scan for BITMAPINFOHEADER in 'strf' for video dimensions (fallback)
	for i := 0; i < len(buf)-48; i++ {
		if bytes.Equal(buf[i:i+4], []byte("strf")) {
			biSize := binary.LittleEndian.Uint32(buf[i+8 : i+12])
			if biSize >= 40 {
				w := int(int32(binary.LittleEndian.Uint32(buf[i+12 : i+16])))
				h := int(int32(binary.LittleEndian.Uint32(buf[i+16 : i+20])))
				if h < 0 {
					h = -h
				}
				if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
					if media.Width == 0 {
						media.Width = w
						media.Height = h
					}
				}
				if i+28 <= len(buf) && media.VideoCodec == "Unknown" {
					compression := strings.ToUpper(string(buf[i+24 : i+28]))
					if compression == "XVID" || compression == "DIVX" || compression == "DX50" {
						media.VideoCodec = "XviD"
					}
				}
			}
		}
	}

	// 4. Scan for audio in AVI 'auds' / WAVEFORMATEX
	for i := 0; i < len(buf)-30; i++ {
		if bytes.Equal(buf[i:i+4], []byte("auds")) {
			searchEnd := i + 256
			if searchEnd > len(buf) {
				searchEnd = len(buf)
			}
			if strfIdx := bytes.Index(buf[i:searchEnd], []byte("strf")); strfIdx != -1 {
				wfPos := i + strfIdx + 8
				if wfPos+16 <= len(buf) {
					wFormatTag := binary.LittleEndian.Uint16(buf[wfPos : wfPos+2])
					nChannels := int(binary.LittleEndian.Uint16(buf[wfPos+2 : wfPos+4]))

					if nChannels > 0 && nChannels > media.AudioChannels {
						media.AudioChannels = nChannels
					}

					switch wFormatTag {
					case 0x0055: // MP3
						if media.AudioCodec == "" {
							media.AudioCodec = "MP3"
						}
					case 0x2000: // AC3
						if media.AudioCodec == "" {
							media.AudioCodec = "AC3"
						}
					case 0x00FF, 0x1600, 0x706D: // AAC
						if media.AudioCodec == "" {
							media.AudioCodec = "AAC"
						}
					case 0x2001: // DTS
						if media.AudioCodec == "" {
							media.AudioCodec = "DTS"
						}
					}
				}
			}
			break
		}
	}
}

// --------------------------------------------------------------------------------
// 4. In-Memory Text Signature Detection
// --------------------------------------------------------------------------------

func detectFromBytes(buf []byte, media *MediaFileInfo) {
	if media.VideoCodec == "Unknown" {
		if bytes.Contains(buf, []byte("V_MPEGH/ISO/HEVC")) || bytes.Contains(buf, []byte("hvc1")) || bytes.Contains(buf, []byte("hev1")) || bytes.Contains(buf, []byte("libx265")) {
			media.VideoCodec = "x265"
		} else if bytes.Contains(buf, []byte("V_MPEG4/ISO/AVC")) || bytes.Contains(buf, []byte("avc1")) || bytes.Contains(buf, []byte("AVC1")) || bytes.Contains(buf, []byte("avc3")) || bytes.Contains(buf, []byte("libx264")) {
			media.VideoCodec = "x264"
		} else if bytes.Contains(buf, []byte("V_AV1")) || bytes.Contains(buf, []byte("av01")) {
			media.VideoCodec = "AV1"
		} else if bytes.Contains(buf, []byte("V_VP9")) || bytes.Contains(buf, []byte("vp09")) {
			media.VideoCodec = "VP9"
		} else if bytes.Contains(buf, []byte("XVID")) || bytes.Contains(buf, []byte("xvid")) {
			media.VideoCodec = "XviD"
		}
	}

	has71 := bytes.Contains(buf, []byte("7.1")) || bytes.Contains(buf, []byte("7_1")) || bytes.Contains(buf, []byte("8ch")) || bytes.Contains(buf, []byte("8 channels"))
	has51 := bytes.Contains(buf, []byte("5.1")) || bytes.Contains(buf, []byte("5_1")) || bytes.Contains(buf, []byte("6ch")) || bytes.Contains(buf, []byte("6 channels"))

	if bytes.Contains(buf, []byte("A_TRUEHD")) || bytes.Contains(buf, []byte("TrueHD")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "TrueHD"
		}
		ch := 6
		if has71 {
			ch = 8
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_DTS")) || bytes.Contains(buf, []byte("DTS-HD")) || bytes.Contains(buf, []byte("dtsh")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "DTS"
		}
		ch := 6
		if has71 {
			ch = 8
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_EAC3")) || bytes.Contains(buf, []byte("ec-3")) || bytes.Contains(buf, []byte("EAC3")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "E-AC3"
		}
		ch := 6
		if has71 {
			ch = 8
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_AC3")) || bytes.Contains(buf, []byte("ac-3")) || bytes.Contains(buf, []byte("AC3")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "AC3"
		}
		ch := 6
		if has71 {
			ch = 8
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_AAC")) || bytes.Contains(buf, []byte("mp4a")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "AAC"
		}
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		} else if media.AudioChannels > 0 {
			ch = media.AudioChannels
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_FLAC")) || bytes.Contains(buf, []byte("fLaC")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "FLAC"
		}
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		} else if media.AudioChannels > 0 {
			ch = media.AudioChannels
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	} else if bytes.Contains(buf, []byte("A_OPUS")) || bytes.Contains(buf, []byte("Opus")) {
		if media.AudioCodec == "" {
			media.AudioCodec = "Opus"
		}
		ch := 2
		if has71 {
			ch = 8
		} else if has51 {
			ch = 6
		} else if media.AudioChannels > 0 {
			ch = media.AudioChannels
		}
		if ch > media.AudioChannels {
			media.AudioChannels = ch
		}
	}
}

// --------------------------------------------------------------------------------
// 5. Filename & Directory Fallback Parser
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
	if re71.MatchString(name) {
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
			// YTS / YIFY, ION10, Solar releases are standard AAC audio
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
