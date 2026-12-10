package media

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
)

const (
	ebmlIDSegment  uint32 = 0x18538067
	ebmlIDSeekHead uint32 = 0x114D9B74
	ebmlIDSeek     uint32 = 0x4DBB
	ebmlIDSeekID   uint32 = 0x53AB
	ebmlIDSeekPos  uint32 = 0x53AC
	ebmlIDTracks   uint32 = 0x1654AE6B
)

// probeMatroska parses MKV/WebM metadata in 3 tiers (worst-case I/O <= 384 KB):
// Tier 1: 64 KB head buffer (handles unknown-size Segment).
// Tier 2: SeekHead -> targeted 64 KB seek to Tracks (with <=1 secondary SeekHead hop).
// Tier 3: 256 KB tail window fallback for files with trailing Tracks and no SeekHead.
func probeMatroska(r io.ReadSeeker, fileSize int64, headBuf []byte, res *ProbeResult) {
	if len(headBuf) < 4 || headBuf[0] != 0x1A || headBuf[1] != 0x45 || headBuf[2] != 0xDF || headBuf[3] != 0xA3 {
		return
	}

	// Tier 1: Check if Tracks is already inside the 64 KB head buffer.
	if parseMatroskaTracks(headBuf, res) {
		res.Complete = true
		return
	}

	// Tier 2: Use SeekHead to jump directly to Tracks (even past multi-MB attachments or at EOF).
	segDataStart := findSegmentDataStart(headBuf)
	if segDataStart > 0 {
		tracksRelPos, secSeekHeadPos := findSeekHeadTargets(headBuf)
		if tracksRelPos < 0 && secSeekHeadPos >= 0 {
			// At most 1 secondary SeekHead hop.
			secOff := segDataStart + secSeekHeadPos
			if secOff > 0 && secOff < fileSize {
				bufPtr := headBufPool.Get().(*[]byte)
				secBuf := readChunkAt(r, secOff, fileSize, *bufPtr)
				if len(secBuf) > 0 {
					tracksRelPos, _ = findSeekHeadTargets(secBuf)
				}
				headBufPool.Put(bufPtr)
			}
		}

		if tracksRelPos >= 0 {
			tracksOff := segDataStart + tracksRelPos
			if tracksOff > 0 && tracksOff < fileSize {
				bufPtr := headBufPool.Get().(*[]byte)
				tracksBuf := readChunkAt(r, tracksOff, fileSize, *bufPtr)
				if len(tracksBuf) > 0 && parseMatroskaTracks(tracksBuf, res) {
					res.Complete = true
					headBufPool.Put(bufPtr)
					return
				}
				headBufPool.Put(bufPtr)
			}
		}
	}

	// Tier 3: 256 KB tail window fallback (catches trailing Tracks with no SeekHead, even past Cues).
	if fileSize > int64(len(headBuf)) {
		tailOff := fileSize - deepReadSize
		if tailOff < 0 {
			tailOff = 0
		}
		bufPtr := deepBufPool.Get().(*[]byte)
		defer deepBufPool.Put(bufPtr)

		tailBuf := readChunkAt(r, tailOff, fileSize, *bufPtr)
		if len(tailBuf) > 0 && parseMatroskaTracks(tailBuf, res) {
			res.Complete = true
		}
	}
}

func readChunkAt(r io.ReadSeeker, off, fileSize int64, dst []byte) []byte {
	if off < 0 || off >= fileSize || len(dst) == 0 {
		return nil
	}
	if _, err := r.Seek(off, io.SeekStart); err != nil {
		return nil
	}
	toRead := len(dst)
	if off+int64(toRead) > fileSize {
		toRead = int(fileSize - off)
	}
	n, _ := io.ReadFull(r, dst[:toRead])
	return dst[:n]
}

// findSegmentDataStart returns the file offset where Segment's payload begins
// (immediately after the Segment ID 0x18538067 and its VINT size, including unknown-size VINTs).
func findSegmentDataStart(buf []byte) int64 {
	idx := bytes.Index(buf, []byte{0x18, 0x53, 0x80, 0x67})
	if idx == -1 || idx+5 > len(buf) {
		return -1
	}
	pos := idx + 4
	_, ok := readEbmlVarintRaw(buf, &pos)
	if !ok {
		return -1
	}
	return int64(pos)
}

// findSeekHeadTargets scans SeekHead (0x114D9B74) entries in buf and returns:
// (tracksRelPos, secondarySeekHeadRelPos), each -1 if not found.
func findSeekHeadTargets(buf []byte) (int64, int64) {
	needle := []byte{0x11, 0x4D, 0x9B, 0x74}
	tracksPos := int64(-1)
	secSeekHeadPos := int64(-1)

	searchOff := 0
	for searchOff < len(buf)-8 {
		idx := bytes.Index(buf[searchOff:], needle)
		if idx == -1 {
			break
		}
		realIdx := searchOff + idx
		// Ignore SeekID references inside another SeekHead (preceded by 0x53 0xAB).
		if (realIdx >= 2 && buf[realIdx-2] == 0x53 && buf[realIdx-1] == 0xAB) ||
			(realIdx >= 3 && buf[realIdx-3] == 0x53 && buf[realIdx-2] == 0xAB) {
			searchOff = realIdx + 4
			continue
		}

		pos := realIdx + 4
		shSize, unknown, ok := readEbmlSize(buf, &pos)
		if !ok {
			searchOff = realIdx + 4
			continue
		}
		shEnd := len(buf)
		if !unknown && shSize > 0 && pos+int(shSize) < shEnd {
			shEnd = pos + int(shSize)
		}

		for pos < shEnd-4 {
			elemID := readEbmlID(buf[:shEnd], &pos)
			elemSz, elemUnknown, ok := readEbmlSize(buf[:shEnd], &pos)
			if !ok || elemID == 0 {
				break
			}
			elemEnd := shEnd
			if !elemUnknown && elemSz >= 0 && pos+int(elemSz) <= shEnd {
				elemEnd = pos + int(elemSz)
			}

			if elemID == ebmlIDSeek {
				var targetID uint32
				targetPos := int64(-1)
				sPos := pos
				for sPos < elemEnd {
					fID := readEbmlID(buf[:elemEnd], &sPos)
					fSz, fUnknown, fOk := readEbmlSize(buf[:elemEnd], &sPos)
					if !fOk || fUnknown || fSz < 0 || sPos+int(fSz) > elemEnd {
						break
					}
					val := buf[sPos : sPos+int(fSz)]
					switch fID {
					case ebmlIDSeekID:
						targetID = uint32(readEbmlUint(val))
					case ebmlIDSeekPos:
						targetPos = int64(readEbmlUint(val))
					}
					sPos += int(fSz)
				}
				if targetPos >= 0 {
					if targetID == ebmlIDTracks && tracksPos < 0 {
						tracksPos = targetPos
					} else if targetID == ebmlIDSeekHead && secSeekHeadPos < 0 {
						secSeekHeadPos = targetPos
					}
				}
			}

			if elemUnknown {
				break
			}
			pos = elemEnd
		}

		if tracksPos >= 0 {
			return tracksPos, secSeekHeadPos
		}
		searchOff = realIdx + 4
	}

	return tracksPos, secSeekHeadPos
}

func findMatroskaTracks(buf []byte) int {
	needle := []byte{0x16, 0x54, 0xAE, 0x6B}
	offset := 0
	for {
		idx := bytes.Index(buf[offset:], needle)
		if idx == -1 {
			break
		}
		realIdx := offset + idx
		// Ignore SeekID inside SeekHead (preceded by 0x53 0xAB)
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

// parseMatroskaTracks parses the Tracks element (0x1654AE6B) if present in buf.
// Returns true when structurally complete (reached tracksEnd, or unknown-size Tracks
// after parsing >= 1 TrackEntry).
func parseMatroskaTracks(buf []byte, res *ProbeResult) bool {
	tracksIdx := findMatroskaTracks(buf)
	if tracksIdx == -1 {
		return false
	}

	pos := tracksIdx + 4
	tracksLen, unknownSize, ok := readEbmlSize(buf, &pos)
	if !ok {
		return false
	}

	end := len(buf)
	reachedEnd := false
	if !unknownSize && tracksLen > 0 {
		if pos+int(tracksLen) <= len(buf) {
			end = pos + int(tracksLen)
			reachedEnd = true
		}
	}

	tracksBuf := buf[pos:end]
	bytesRead := len(tracksBuf)
	p := 0
	parsedEntries := 0

	for p < bytesRead-2 {
		if tracksBuf[p] != 0xAE { // TrackEntry
			p++
			continue
		}
		p++
		entryLen, entryUnknown, ok := readEbmlSize(tracksBuf[:bytesRead], &p)
		if !ok || (!entryUnknown && entryLen == 0) {
			continue
		}

		entryEnd := bytesRead
		if !entryUnknown && entryLen > 0 && p+int(entryLen) <= bytesRead {
			entryEnd = p + int(entryLen)
		}

		var trackType uint32
		var codecID string
		var codecPrivate []byte
		var width, height, channels int

		for p < entryEnd {
			elemID := readEbmlID(tracksBuf[:entryEnd], &p)
			elemSize, elemUnknown, ok := readEbmlSize(tracksBuf[:entryEnd], &p)
			if !ok || elemUnknown || elemSize < 0 || p+int(elemSize) > entryEnd {
				break
			}

			sz := int(elemSize)
			valBytes := tracksBuf[p : p+sz]

			switch elemID {
			case 0x83: // TrackType (1=Video, 2=Audio)
				trackType = uint32(readEbmlUint(valBytes))
			case 0x86: // CodecID
				codecID = string(valBytes)
			case 0x63A2: // CodecPrivate
				codecPrivate = valBytes
			case 0xE0: // VideoSettings
				vEnd := p + sz
				vPos := p
				for vPos < vEnd {
					vID := readEbmlID(tracksBuf[:vEnd], &vPos)
					vSz, vUnk, vOk := readEbmlSize(tracksBuf[:vEnd], &vPos)
					if !vOk || vUnk || vSz < 0 || vPos+int(vSz) > vEnd {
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
				aEnd := p + sz
				aPos := p
				for aPos < aEnd {
					aID := readEbmlID(tracksBuf[:aEnd], &aPos)
					aSz, aUnk, aOk := readEbmlSize(tracksBuf[:aEnd], &aPos)
					if !aOk || aUnk || aSz < 0 || aPos+int(aSz) > aEnd {
						break
					}
					aVal := tracksBuf[aPos : aPos+int(aSz)]
					if aID == 0x9F { // Channels
						channels = int(readEbmlUint(aVal))
					}
					aPos += int(aSz)
				}
			}

			p += sz
		}

		parsedEntries++

		if trackType == 1 { // Video Track
			vCodec := ""
			idUpper := strings.ToUpper(codecID)
			if strings.Contains(idUpper, "HEVC") || strings.Contains(idUpper, "H265") || strings.Contains(idUpper, "X265") {
				vCodec = "x265"
			} else if strings.Contains(idUpper, "AVC") || strings.Contains(idUpper, "H264") || strings.Contains(idUpper, "X264") || strings.Contains(idUpper, "AVC1") {
				vCodec = "x264"
			} else if strings.Contains(idUpper, "AV1") {
				vCodec = "AV1"
			} else if strings.Contains(idUpper, "VP9") {
				vCodec = "VP9"
			} else if strings.Contains(idUpper, "VFW") && len(codecPrivate) >= 20 {
				fourcc := strings.ToUpper(string(codecPrivate[16:20]))
				if fourcc == "AVC1" || fourcc == "H264" || fourcc == "X264" || fourcc == "DAVC" {
					vCodec = "x264"
				} else if fourcc == "HEVC" || fourcc == "H265" || fourcc == "X265" {
					vCodec = "x265"
				} else if fourcc == "XVID" || fourcc == "DIVX" || fourcc == "DX50" {
					vCodec = "XviD"
				} else {
					vCodec = fourcc
				}
				if width == 0 && len(codecPrivate) >= 8 {
					if w := binary.LittleEndian.Uint32(codecPrivate[4:8]); w > 0 {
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
				vCodec = strings.TrimPrefix(codecID, "V_")
			}

			res.updateVideoTrack(vCodec, width, height)
		} else if trackType == 2 { // Audio Track
			finalChannels := channels
			idUpper := strings.ToUpper(codecID)
			if strings.Contains(idUpper, "AAC") && len(codecPrivate) >= 2 {
				if ascCh := parseAscChannels(codecPrivate); ascCh > finalChannels {
					finalChannels = ascCh
				}
			}
			aCodec := ""
			if codecID != "" {
				aCodec = cleanAudioCodecID(codecID)
			}
			res.updateAudioTrack(aCodec, finalChannels)
		}
	}

	if reachedEnd && parsedEntries > 0 {
		return true
	}
	if unknownSize && parsedEntries > 0 {
		return true
	}
	return false
}

func readEbmlID(buf []byte, pos *int) uint32 {
	if *pos >= len(buf) {
		return 0
	}
	b := buf[*pos]
	numBytes := 0
	if (b & 0x80) != 0 {
		numBytes = 1
	} else if (b & 0x40) != 0 {
		numBytes = 2
	} else if (b & 0x20) != 0 {
		numBytes = 3
	} else if (b & 0x10) != 0 {
		numBytes = 4
	} else {
		return 0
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

// readEbmlVarintRaw reads an EBML VINT without checking for unknown-size all-1s.
func readEbmlVarintRaw(buf []byte, pos *int) (int64, bool) {
	val, _, ok := readEbmlSize(buf, pos)
	return val, ok
}

// readEbmlSize reads an EBML data size VINT and reports whether it is an unknown-size sentinel (all data bits 1).
func readEbmlSize(buf []byte, pos *int) (val int64, unknown bool, ok bool) {
	if *pos >= len(buf) {
		return -1, false, false
	}
	b := buf[*pos]
	numBytes := 0
	var mask byte

	switch {
	case (b & 0x80) != 0:
		numBytes, mask = 1, 0x7F
	case (b & 0x40) != 0:
		numBytes, mask = 2, 0x3F
	case (b & 0x20) != 0:
		numBytes, mask = 3, 0x1F
	case (b & 0x10) != 0:
		numBytes, mask = 4, 0x0F
	case (b & 0x08) != 0:
		numBytes, mask = 5, 0x07
	case (b & 0x04) != 0:
		numBytes, mask = 6, 0x03
	case (b & 0x02) != 0:
		numBytes, mask = 7, 0x01
	case (b & 0x01) != 0:
		numBytes, mask = 8, 0x00
	default:
		return -1, false, false
	}

	if *pos+numBytes > len(buf) {
		return -1, false, false
	}

	first := buf[*pos] & mask
	allOnes := first == mask
	val = int64(first)
	*pos++
	for i := 1; i < numBytes; i++ {
		c := buf[*pos]
		if c != 0xFF {
			allOnes = false
		}
		val = (val << 8) | int64(c)
		*pos++
	}
	if allOnes {
		return -1, true, true
	}
	return val, false, true
}

func readEbmlUint(buf []byte) uint64 {
	var val uint64
	for _, b := range buf {
		val = (val << 8) | uint64(b)
	}
	return val
}
