package media

import (
	"bytes"
	"encoding/binary"
	"io"
)

const (
	mp4MaxDepth = 8
	mp4MaxBoxes = 2048
)

// windowReader provides cached 64 KB sliding-window reads over an io.ReadSeeker
// so adjacent MP4 box headers inside moov require zero extra syscalls / SMB RTTs,
// while skipping huge stsz/stco/mdat boxes jumps directly without reading them.
type windowReader struct {
	r        io.ReadSeeker
	fileSize int64
	buf      []byte
	winStart int64
	winLen   int
}

func newWindowReader(r io.ReadSeeker, fileSize int64, headBuf []byte, poolBuf []byte) *windowReader {
	w := &windowReader{
		r:        r,
		fileSize: fileSize,
		buf:      poolBuf,
		winStart: 0,
		winLen:   0,
	}
	if len(headBuf) > 0 && len(headBuf) <= len(poolBuf) {
		copy(w.buf, headBuf)
		w.winLen = len(headBuf)
	}
	return w
}

// readSlice returns a slice of length n starting at file offset off.
// For reads <= len(w.buf), it serves from the current 64 KB window (refilling on miss).
func (w *windowReader) readSlice(off int64, n int) ([]byte, bool) {
	if off < 0 || n <= 0 || off+int64(n) > w.fileSize || n > len(w.buf) {
		return nil, false
	}
	if off >= w.winStart && off+int64(n) <= w.winStart+int64(w.winLen) {
		rel := int(off - w.winStart)
		return w.buf[rel : rel+n], true
	}

	if _, err := w.r.Seek(off, io.SeekStart); err != nil {
		return nil, false
	}
	toRead := len(w.buf)
	if off+int64(toRead) > w.fileSize {
		toRead = int(w.fileSize - off)
	}
	got, _ := io.ReadFull(w.r, w.buf[:toRead])
	w.winStart = off
	w.winLen = got
	if got < n {
		return nil, false
	}
	return w.buf[:n], true
}

func (w *windowReader) readBoxHeader(pos, parentEnd int64) (boxType string, payloadStart, boxEnd int64, ok bool) {
	if pos+8 > parentEnd {
		return "", 0, 0, false
	}
	hdr, valid := w.readSlice(pos, 8)
	if !valid {
		return "", 0, 0, false
	}
	size32 := binary.BigEndian.Uint32(hdr[0:4])
	boxType = string(hdr[4:8])

	var boxSize int64
	headerLen := int64(8)
	if size32 == 1 {
		if pos+16 > parentEnd {
			return "", 0, 0, false
		}
		extHdr, valid := w.readSlice(pos+8, 8)
		if !valid {
			return "", 0, 0, false
		}
		u64 := binary.BigEndian.Uint64(extHdr)
		if u64 > uint64(parentEnd-pos) {
			return "", 0, 0, false
		}
		boxSize = int64(u64)
		headerLen = 16
	} else if size32 == 0 {
		boxSize = parentEnd - pos
	} else {
		boxSize = int64(size32)
	}

	if boxSize < headerLen || pos+boxSize > parentEnd {
		return "", 0, 0, false
	}
	return boxType, pos + headerLen, pos + boxSize, true
}

// probeMP4 structurally walks top-level ISO BMFF boxes from offset 0 to locate moov
// (avoiding false-positive "moov" substring matches inside mdat), then descends
// selectively into moov -> trak -> tkhd & mdia -> minf -> stbl -> stsd, skipping
// large sample-table boxes (stsz/stco/ctts) via the 64 KB sliding window.
func probeMP4(r io.ReadSeeker, fileSize int64, headBuf []byte, res *ProbeResult) {
	winBufPtr := headBufPool.Get().(*[]byte)
	defer headBufPool.Put(winBufPtr)

	wr := newWindowReader(r, fileSize, headBuf, *winBufPtr)

	var pos int64
	boxesSeen := 0
	for pos+8 <= fileSize && boxesSeen < mp4MaxBoxes {
		boxType, payloadStart, boxEnd, ok := wr.readBoxHeader(pos, fileSize)
		if !ok {
			break
		}
		boxesSeen++

		if boxType == "moov" {
			walkMoov(wr, payloadStart, boxEnd, res, &boxesSeen)
			res.Complete = true
			return
		}
		pos = boxEnd
	}
}

type mp4TrackAccum struct {
	tkhdW, tkhdH   int
	videoCodec     string
	videoW, videoH int
	audioCodec     string
	audioChannels  int
}

func walkMoov(wr *windowReader, start, end int64, res *ProbeResult, boxesSeen *int) {
	pos := start
	for pos+8 <= end && *boxesSeen < mp4MaxBoxes {
		boxType, payloadStart, boxEnd, ok := wr.readBoxHeader(pos, end)
		if !ok {
			break
		}
		*boxesSeen++
		if boxType == "trak" {
			var tr mp4TrackAccum
			walkTrak(wr, payloadStart, boxEnd, 1, &tr, boxesSeen)
			if tr.videoCodec != "" || tr.videoW > 0 || tr.tkhdW > 0 {
				w, h := tr.videoW, tr.videoH
				if w == 0 || h == 0 {
					w, h = tr.tkhdW, tr.tkhdH
				}
				res.updateVideoTrack(tr.videoCodec, w, h)
			}
			if tr.audioCodec != "" || tr.audioChannels > 0 {
				res.updateAudioTrack(tr.audioCodec, tr.audioChannels)
			}
		}
		pos = boxEnd
	}
}

func walkTrak(wr *windowReader, start, end int64, depth int, tr *mp4TrackAccum, boxesSeen *int) {
	if depth > mp4MaxDepth {
		return
	}
	pos := start
	for pos+8 <= end && *boxesSeen < mp4MaxBoxes {
		boxType, payloadStart, boxEnd, ok := wr.readBoxHeader(pos, end)
		if !ok {
			break
		}
		*boxesSeen++

		switch boxType {
		case "mdia", "minf", "stbl":
			walkTrak(wr, payloadStart, boxEnd, depth+1, tr, boxesSeen)
		case "tkhd":
			parseTkhdBox(wr, payloadStart, boxEnd, tr)
		case "stsd":
			parseStsdBox(wr, payloadStart, boxEnd, tr)
		}
		pos = boxEnd
	}
}

func parseTkhdBox(wr *windowReader, payloadStart, boxEnd int64, tr *mp4TrackAccum) {
	length := int(boxEnd - payloadStart)
	if length < 84 {
		return
	}
	readLen := length
	if readLen > 104 {
		readLen = 104
	}
	data, ok := wr.readSlice(payloadStart, readLen)
	if !ok {
		return
	}
	version := data[0]
	var w, h int
	if version == 0 && len(data) >= 84 {
		w = int(binary.BigEndian.Uint16(data[76:78]))
		h = int(binary.BigEndian.Uint16(data[80:82]))
	} else if version == 1 && len(data) >= 96 {
		w = int(binary.BigEndian.Uint16(data[88:90]))
		h = int(binary.BigEndian.Uint16(data[92:94]))
	}
	if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
		tr.tkhdW, tr.tkhdH = w, h
	}
}

func parseStsdBox(wr *windowReader, payloadStart, boxEnd int64, tr *mp4TrackAccum) {
	// FullBox header: 4 bytes (version+flags) + 4 bytes (entry_count).
	if payloadStart+8 > boxEnd {
		return
	}
	hdr, ok := wr.readSlice(payloadStart, 8)
	if !ok {
		return
	}
	entryCount := binary.BigEndian.Uint32(hdr[4:8])
	if entryCount > 32 {
		entryCount = 32
	}

	pos := payloadStart + 8
	for e := uint32(0); e < entryCount && pos+8 <= boxEnd; e++ {
		fourcc, entryPayload, entryEnd, ok := wr.readBoxHeader(pos, boxEnd)
		if !ok {
			break
		}
		entryLen := int(entryEnd - pos)
		readLen := entryLen
		if readLen > 4096 {
			readLen = 4096
		}
		entryData, ok := wr.readSlice(pos, readLen)
		if ok && len(entryData) >= 16 {
			parseStsdEntry(fourcc, entryData, tr)
		}
		_ = entryPayload
		pos = entryEnd
	}
}

func parseStsdEntry(fourcc string, entryData []byte, tr *mp4TrackAccum) {
	// entryData[0:4] = size, entryData[4:8] = fourcc, entryData[8:14] = 6 reserved zero bytes.
	tag := []byte(fourcc)

	switch {
	case bytes.EqualFold(tag, []byte("avc1")) || bytes.EqualFold(tag, []byte("avc3")) || bytes.EqualFold(tag, []byte("h264")) || bytes.EqualFold(tag, []byte("x264")):
		tr.videoCodec = "x264"
		extractVisualEntryDims(entryData, tr)
	case bytes.EqualFold(tag, []byte("hvc1")) || bytes.EqualFold(tag, []byte("hev1")) || bytes.EqualFold(tag, []byte("h265")) || bytes.EqualFold(tag, []byte("x265")):
		tr.videoCodec = "x265"
		extractVisualEntryDims(entryData, tr)
	case bytes.Equal(tag, []byte("av01")):
		tr.videoCodec = "AV1"
		extractVisualEntryDims(entryData, tr)
	case bytes.Equal(tag, []byte("vp09")):
		tr.videoCodec = "VP9"
		extractVisualEntryDims(entryData, tr)
	case bytes.EqualFold(tag, []byte("mp4v")):
		if tr.videoCodec == "" {
			tr.videoCodec = "MPEG4"
		}
		extractVisualEntryDims(entryData, tr)

	// Audio sample entries
	case bytes.EqualFold(tag, []byte("mp4a")):
		ch := parseEsdsChannelConfig(entryData)
		if ch == 0 {
			ch = extractAudioEntryChannels(entryData)
		}
		if ch == 0 {
			ch = 2
		}
		if ch > tr.audioChannels || tr.audioCodec == "" {
			tr.audioCodec = "AAC"
			if ch > tr.audioChannels {
				tr.audioChannels = ch
			}
		}
	case bytes.Equal(tag, []byte("ac-3")):
		ch := parseDac3Channels(entryData)
		if ch == 0 {
			ch = extractAudioEntryChannels(entryData)
		}
		if ch == 0 {
			ch = 2
		}
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "AC3"
			tr.audioChannels = ch
		}
	case bytes.Equal(tag, []byte("ec-3")):
		ch := parseDec3Channels(entryData)
		if ch == 0 {
			ch = extractAudioEntryChannels(entryData)
		}
		if ch == 0 {
			ch = 6 // Fallback default when no channel metadata is present
		}
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "E-AC3"
			tr.audioChannels = ch
		}
	case bytes.Equal(tag, []byte("dtsh")) || bytes.Equal(tag, []byte("dtsl")) || bytes.Equal(tag, []byte("dtsc")) || bytes.Equal(tag, []byte("dtse")):
		ch := extractAudioEntryChannels(entryData)
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "DTS"
			if ch > tr.audioChannels {
				tr.audioChannels = ch
			}
		}
	case bytes.Equal(tag, []byte("mlpa")):
		ch := extractAudioEntryChannels(entryData)
		if ch == 0 {
			ch = 6
		}
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "TrueHD"
			tr.audioChannels = ch
		}
	case bytes.EqualFold(tag, []byte("opus")):
		ch := parseDopsChannels(entryData)
		if ch == 0 {
			ch = extractAudioEntryChannels(entryData)
		}
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "Opus"
			if ch > tr.audioChannels {
				tr.audioChannels = ch
			}
		}
	case bytes.Equal(tag, []byte("fLaC")):
		ch := extractAudioEntryChannels(entryData)
		if tr.audioCodec == "" || ch > tr.audioChannels {
			tr.audioCodec = "FLAC"
			if ch > tr.audioChannels {
				tr.audioChannels = ch
			}
		}
	}
}

func extractVisualEntryDims(entryData []byte, tr *mp4TrackAccum) {
	// VisualSampleEntry: width at offset 32..34, height at 34..36 (from box start including 4-byte size).
	if len(entryData) >= 36 {
		w := int(binary.BigEndian.Uint16(entryData[32:34]))
		h := int(binary.BigEndian.Uint16(entryData[34:36]))
		if w >= 160 && h >= 120 && w <= 8192 && h <= 8192 {
			tr.videoW, tr.videoH = w, h
		}
	}
}

func extractAudioEntryChannels(entryData []byte) int {
	// AudioSampleEntry: channelcount at offset 24..26 (from box start including 4-byte size).
	if len(entryData) >= 26 {
		ch := int(binary.BigEndian.Uint16(entryData[24:26]))
		if ch > 0 && ch <= 16 {
			return ch
		}
	}
	return 0
}

func parseDopsChannels(entryData []byte) int {
	idx := bytes.Index(entryData, []byte("dOps"))
	if idx == -1 || idx+6 > len(entryData) {
		return 0
	}
	// dOps: version (1 byte at idx+4), OutputChannelCount (1 byte at idx+5).
	ch := int(entryData[idx+5])
	if ch > 0 && ch <= 16 {
		return ch
	}
	return 0
}

func parseDec3Channels(entryData []byte) int {
	idx := bytes.Index(entryData, []byte("dec3"))
	if idx == -1 || idx+8 > len(entryData) {
		return 0
	}
	// dec3 payload starts at idx+4: data_rate(13 bits) + num_ind_sub(3 bits) = 2 bytes.
	// First independent substream starts at idx+6: fscod(2) bsid(5) reserved(1) asvc(1) bsmod(3) acmod(3) lfeon(1)
	b1 := entryData[idx+7]
	acmod := (b1 >> 1) & 0x07
	lfeon := b1 & 0x01
	return acmodToChannels(acmod, lfeon)
}

func readIsoDescriptorLen(data []byte, pos *int) (int, bool) {
	length := 0
	for i := 0; i < 4; i++ {
		if *pos >= len(data) {
			return 0, false
		}
		b := data[*pos]
		*pos++
		length = (length << 7) | int(b&0x7F)
		if (b & 0x80) == 0 {
			return length, true
		}
	}
	return length, true
}

// parseEsdsChannelConfig structurally walks ISO 14496-1 descriptors inside esds
// (0x03 ES_Descriptor -> 0x04 DecoderConfigDescriptor -> 0x05 DecoderSpecificInfo)
// to avoid false-positive 0x05 byte matches inside ES/DCD headers.
func parseEsdsChannelConfig(data []byte) int {
	idx := bytes.Index(data, []byte("esds"))
	if idx == -1 || idx+8 >= len(data) {
		return 0
	}
	// Skip "esds" (4 bytes) + FullBox version/flags (4 bytes).
	buf := data[idx+8:]
	if len(buf) > 512 {
		buf = buf[:512]
	}

	pos := 0
	for pos < len(buf) {
		tag := buf[pos]
		pos++
		descLen, ok := readIsoDescriptorLen(buf, &pos)
		if !ok || descLen < 0 {
			return 0
		}
		descEnd := pos + descLen
		if descEnd > len(buf) {
			descEnd = len(buf)
		}

		switch tag {
		case 0x03: // ES_Descriptor
			if pos+3 > descEnd {
				return 0
			}
			flags := buf[pos+2]
			pos += 3
			if (flags & 0x80) != 0 { // streamDependenceFlag
				pos += 2
			}
			if (flags & 0x40) != 0 { // URL_Flag
				if pos >= descEnd {
					return 0
				}
				pos += 1 + int(buf[pos])
			}
			if (flags & 0x20) != 0 { // OCRstreamFlag
				pos += 2
			}
		case 0x04: // DecoderConfigDescriptor: 13-byte fixed header before child descriptors
			if pos+13 > descEnd {
				return 0
			}
			pos += 13
		case 0x05: // DecoderSpecificInfo (AudioSpecificConfig)
			if pos+2 <= descEnd {
				return parseAscChannels(buf[pos:descEnd])
			}
			return 0
		default:
			pos = descEnd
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
		return 1
	case 2:
		return 2
	case 3:
		return 3
	case 4:
		return 4
	case 5:
		return 5
	case 6:
		return 6
	case 7, 11, 12, 14:
		return 8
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
	return acmodToChannels(acmod, lfeon)
}

func acmodToChannels(acmod, lfeon byte) int {
	ch := 2
	switch acmod {
	case 1:
		ch = 1
	case 2:
		ch = 2
	case 3, 4:
		ch = 3
	case 5, 6:
		ch = 4
	case 7:
		ch = 5
	}
	if lfeon == 1 {
		ch++
	}
	return ch
}
