package media

import (
	"bytes"
	"encoding/binary"
	"strings"
)

// parseAviBuf parses RIFF AVI headers (avih, vids, strf BITMAPINFOHEADER, auds WAVEFORMATEX).
func parseAviBuf(buf []byte, res *ProbeResult) {
	foundAvih := false

	// 1. Check avih for Main AVI Header width and height.
	var avihW, avihH int
	if avihIdx := bytes.Index(buf, []byte("avih")); avihIdx != -1 && avihIdx+48 <= len(buf) {
		foundAvih = true
		w := int(binary.LittleEndian.Uint32(buf[avihIdx+40 : avihIdx+44]))
		h := int(binary.LittleEndian.Uint32(buf[avihIdx+44 : avihIdx+48]))
		if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
			avihW, avihH = w, h
		}
	}

	// 2. Scan for video FourCC in 'vids'.
	videoCodec := ""
	for i := 0; i < len(buf)-24; i++ {
		if bytes.Equal(buf[i:i+4], []byte("vids")) {
			fourcc := strings.ToUpper(string(buf[i+4 : i+8]))
			switch fourcc {
			case "AVC1", "H264", "X264", "DAVC":
				videoCodec = "x264"
			case "HEVC", "H265", "X265":
				videoCodec = "x265"
			case "XVID", "DIVX", "DX50", "MP4V":
				videoCodec = "XviD"
			default:
				videoCodec = fourcc
			}
			break
		}
	}

	// 3. Scan for BITMAPINFOHEADER in 'strf' for video dimensions / compression fallback.
	for i := 0; i < len(buf)-48; i++ {
		if bytes.Equal(buf[i:i+4], []byte("strf")) {
			biSize := binary.LittleEndian.Uint32(buf[i+8 : i+12])
			if biSize >= 40 {
				w := int(int32(binary.LittleEndian.Uint32(buf[i+12 : i+16])))
				h := int(int32(binary.LittleEndian.Uint32(buf[i+16 : i+20])))
				if h < 0 {
					h = -h
				}
				if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 && avihW == 0 {
					avihW, avihH = w, h
				}
				if i+28 <= len(buf) && videoCodec == "" {
					compression := strings.ToUpper(string(buf[i+24 : i+28]))
					if compression == "XVID" || compression == "DIVX" || compression == "DX50" {
						videoCodec = "XviD"
					}
				}
			}
		}
	}

	if videoCodec != "" || avihW > 0 {
		res.updateVideoTrack(videoCodec, avihW, avihH)
	}

	// 4. Scan for audio in AVI 'auds' / WAVEFORMATEX.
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
					audioCodec := ""
					switch wFormatTag {
					case 0x0055:
						audioCodec = "MP3"
					case 0x2000:
						audioCodec = "AC3"
					case 0x00FF, 0x1600, 0x706D:
						audioCodec = "AAC"
					case 0x2001:
						audioCodec = "DTS"
					}
					if audioCodec != "" || nChannels > 0 {
						res.updateAudioTrack(audioCodec, nChannels)
					}
				}
			}
			break
		}
	}

	if foundAvih && videoCodec != "" {
		res.Complete = true
	}
}
