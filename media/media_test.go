package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// countingReadSeeker wraps a *bytes.Reader to measure exact bytes read for I/O assertions.
type countingReadSeeker struct {
	r         *bytes.Reader
	bytesRead int64
	seeks     int
}

func newCountingReader(data []byte) *countingReadSeeker {
	return &countingReadSeeker{r: bytes.NewReader(data)}
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead += int64(n)
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	c.seeks++
	return c.r.Seek(offset, whence)
}

// --------------------------------------------------------------------------------
// Synthetic Binary Fixture Builders
// --------------------------------------------------------------------------------

func encodeEbmlSize(n int) []byte {
	switch {
	case n < 0x7F:
		return []byte{byte(0x80 | n)}
	case n < 0x3FFF:
		return []byte{byte(0x40 | (n >> 8)), byte(n)}
	case n < 0x1FFFFF:
		return []byte{byte(0x20 | (n >> 16)), byte(n >> 8), byte(n)}
	default:
		return []byte{byte(0x10 | (n >> 24)), byte(n >> 16), byte(n >> 8), byte(n)}
	}
}

func ebmlElem(id []byte, payload []byte) []byte {
	out := make([]byte, 0, len(id)+4+len(payload))
	out = append(out, id...)
	out = append(out, encodeEbmlSize(len(payload))...)
	out = append(out, payload...)
	return out
}

func ebmlUintBytes(v uint64) []byte {
	if v == 0 {
		return []byte{0}
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	i := 0
	for i < 7 && b[i] == 0 {
		i++
	}
	return b[i:]
}

func buildMKVTracks(videoCodecID string, w, h int, audioCodecID string, channels int) []byte {
	var body []byte
	if videoCodecID != "" {
		var vSettings []byte
		if w > 0 {
			vSettings = append(vSettings, ebmlElem([]byte{0xB0}, ebmlUintBytes(uint64(w)))...)
		}
		if h > 0 {
			vSettings = append(vSettings, ebmlElem([]byte{0xBA}, ebmlUintBytes(uint64(h)))...)
		}
		var entry []byte
		entry = append(entry, ebmlElem([]byte{0x83}, []byte{1})...)
		entry = append(entry, ebmlElem([]byte{0x86}, []byte(videoCodecID))...)
		if len(vSettings) > 0 {
			entry = append(entry, ebmlElem([]byte{0xE0}, vSettings)...)
		}
		body = append(body, ebmlElem([]byte{0xAE}, entry)...)
	}
	if audioCodecID != "" {
		var aSettings []byte
		if channels > 0 {
			aSettings = append(aSettings, ebmlElem([]byte{0x9F}, ebmlUintBytes(uint64(channels)))...)
		}
		var entry []byte
		entry = append(entry, ebmlElem([]byte{0x83}, []byte{2})...)
		entry = append(entry, ebmlElem([]byte{0x86}, []byte(audioCodecID))...)
		if len(aSettings) > 0 {
			entry = append(entry, ebmlElem([]byte{0xE1}, aSettings)...)
		}
		body = append(body, ebmlElem([]byte{0xAE}, entry)...)
	}
	return ebmlElem([]byte{0x16, 0x54, 0xAE, 0x6B}, body)
}

func mp4Box(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func mp4Box64(boxType string, payload []byte) []byte {
	out := make([]byte, 16+len(payload))
	binary.BigEndian.PutUint32(out[0:4], 1)
	copy(out[4:8], boxType)
	binary.BigEndian.PutUint64(out[8:16], uint64(len(out)))
	copy(out[16:], payload)
	return out
}

func buildMP4VideoTrak(fourcc string, w, h int, extraStblBoxes ...[]byte) []byte {
	// VisualSampleEntry: 36+ bytes (size(4), fourcc(4), reserved(6), dataRefIdx(2), predef(16), width(2), height(2))
	entry := make([]byte, 40)
	binary.BigEndian.PutUint32(entry[0:4], uint32(len(entry)))
	copy(entry[4:8], fourcc)
	binary.BigEndian.PutUint16(entry[32:34], uint16(w))
	binary.BigEndian.PutUint16(entry[34:36], uint16(h))

	stsdPayload := make([]byte, 8+len(entry))
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	copy(stsdPayload[8:], entry)

	stblPayload := mp4Box("stsd", stsdPayload)
	for _, b := range extraStblBoxes {
		stblPayload = append(stblPayload, b...)
	}
	minf := mp4Box("minf", mp4Box("stbl", stblPayload))
	mdia := mp4Box("mdia", minf)
	return mp4Box("trak", mdia)
}

func buildMP4AudioTrak(fourcc string, channels int) []byte {
	entry := make([]byte, 36)
	binary.BigEndian.PutUint32(entry[0:4], uint32(len(entry)))
	copy(entry[4:8], fourcc)
	binary.BigEndian.PutUint16(entry[24:26], uint16(channels))

	stsdPayload := make([]byte, 8+len(entry))
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	copy(stsdPayload[8:], entry)

	stbl := mp4Box("stbl", mp4Box("stsd", stsdPayload))
	minf := mp4Box("minf", stbl)
	mdia := mp4Box("mdia", minf)
	return mp4Box("trak", mdia)
}

func buildTSPacket(pid uint16, pusi bool, withAdapt bool, payload []byte) []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	pkt[1] = byte((pid >> 8) & 0x1F)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid & 0xFF)
	off := 4
	if withAdapt {
		pkt[3] = 0x30 // adaptation + payload
		pkt[4] = 3    // adaptation_field_length = 3
		off = 8
	} else {
		pkt[3] = 0x10 // payload only
	}
	copy(pkt[off:], payload)
	return pkt
}

func buildPATPayload(pmtPID uint16) []byte {
	// pointer_field(1)=0 + table_id(0x00) + section_len(13) + tsid(2) + ver(1) + sec(1) + last(1) + prog1(4) + crc(4)
	sec := []byte{
		0x00,       // pointer_field
		0x00,       // table_id = PAT
		0xB0, 0x0D, // section_length = 13
		0x00, 0x01, 0xC1, 0x00, 0x00,
		0x00, 0x01, // program_number = 1
		byte(0xE0 | ((pmtPID >> 8) & 0x1F)), byte(pmtPID & 0xFF),
		0x00, 0x00, 0x00, 0x00, // dummy CRC32
	}
	return sec
}

type tsStreamSpec struct {
	streamType byte
	esPID      uint16
	desc       []byte
}

func buildPMTPayload(streams []tsStreamSpec) []byte {
	var esBytes []byte
	for _, s := range streams {
		esBytes = append(esBytes,
			s.streamType,
			byte(0xE0|((s.esPID>>8)&0x1F)), byte(s.esPID&0xFF),
			byte(0xF0|((len(s.desc)>>8)&0x0F)), byte(len(s.desc)&0xFF),
		)
		esBytes = append(esBytes, s.desc...)
	}
	sectionLen := 9 + len(esBytes) + 4 // header after section_length(9) + ES + CRC(4)
	out := []byte{
		0x00, // pointer_field
		0x02, // table_id = PMT
		byte(0xB0 | ((sectionLen >> 8) & 0x0F)), byte(sectionLen & 0xFF),
		0x00, 0x01, 0xC1, 0x00, 0x00,
		0xE1, 0x00, // PCR PID
		0xF0, 0x00, // program_info_length = 0
	}
	out = append(out, esBytes...)
	out = append(out, 0, 0, 0, 0) // dummy CRC32
	return out
}

// --------------------------------------------------------------------------------
// Phase 1b: MP4, Audio-Less Fast Path, Corrupt & Counting-Reader Tests
// --------------------------------------------------------------------------------

func TestMP4LargeMoovSkipsStszAndReadsMinimalBytes(t *testing.T) {
	// 5 MB dummy stsz inside video trak before audio trak (would fail old 2-4 MB moov truncation).
	bigStsz := mp4Box("stsz", make([]byte, 5*1024*1024))
	vTrak := buildMP4VideoTrak("hev1", 3840, 2160, bigStsz)
	aTrak := buildMP4AudioTrak("ec-3", 6)
	moov := mp4Box("moov", append(vTrak, aTrak...))
	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))

	fileBytes := append(ftyp, moov...)
	cr := newCountingReader(fileBytes)
	res := probeReader(cr, ".mp4", int64(len(fileBytes)))

	if !res.Complete {
		t.Fatalf("expected Complete=true")
	}
	if res.VideoCodec != "x265" || res.Width != 3840 || res.Height != 2160 {
		t.Errorf("video mismatch: %+v", res)
	}
	if res.AudioCodec != "E-AC3" || res.AudioChannels != 6 {
		t.Errorf("audio mismatch: %+v", res)
	}
	if cr.bytesRead > 192*1024 {
		t.Errorf("read too many bytes (%d > 192 KB) — stsz was not skipped!", cr.bytesRead)
	}
}

func TestMP4NonFaststartWithDecoyMoovInMdat(t *testing.T) {
	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdatPayload := make([]byte, 2*1024*1024)
	// Plant a decoy "moov" + "avc1" inside mdat (would fool old bytes.Index("moov")).
	copy(mdatPayload[1024:], []byte("moov\x00\x00\x00\x20avc1"))
	mdat := mp4Box64("mdat", mdatPayload) // Also exercises boxSize == 1 (64-bit largesize)!

	// Real moov at EOF with boxSize == 0 (extends to EOF) and x265!
	vTrak := buildMP4VideoTrak("hvc1", 1920, 1080)
	moovPayload := vTrak
	moov := make([]byte, 8+len(moovPayload))
	binary.BigEndian.PutUint32(moov[0:4], 0) // boxSize == 0 -> extends to EOF
	copy(moov[4:8], "moov")
	copy(moov[8:], moovPayload)

	fileBytes := append(append(ftyp, mdat...), moov...)
	cr := newCountingReader(fileBytes)
	res := probeReader(cr, ".mp4", int64(len(fileBytes)))

	if res.VideoCodec != "x265" || res.Width != 1920 || res.Height != 1080 {
		t.Fatalf("expected x265 1920x1080 from real moov at EOF, got %+v", res)
	}
	if cr.bytesRead > 192*1024 {
		t.Errorf("read too many bytes (%d > 192 KB)", cr.bytesRead)
	}
}

func buildMP4AudioTrakWithChild(fourcc string, headerChannels int, childBox []byte) []byte {
	entry := make([]byte, 36+len(childBox))
	binary.BigEndian.PutUint32(entry[0:4], uint32(len(entry)))
	copy(entry[4:8], fourcc)
	binary.BigEndian.PutUint16(entry[24:26], uint16(headerChannels))
	copy(entry[36:], childBox)

	stsdPayload := make([]byte, 8+len(entry))
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	copy(stsdPayload[8:], entry)

	stbl := mp4Box("stbl", mp4Box("stsd", stsdPayload))
	minf := mp4Box("minf", stbl)
	mdia := mp4Box("mdia", minf)
	return mp4Box("trak", mdia)
}

func TestMP4AudioChildBoxes(t *testing.T) {
	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))

	// 1. Conformant dac3 (ETSI TS 102 366 §F.4.1, 3-byte payload):
	//    AC-3 5.1: acmod=7 (111), lfeon=1 -> byte1 = (7<<3)|(1<<2) = 0x3C
	dac3_51 := mp4Box("dac3", []byte{0x10, 0x3C, 0x00})
	//    AC-3 2.0: acmod=2 (010), lfeon=0 -> byte1 = (2<<3) = 0x10
	dac3_20 := mp4Box("dac3", []byte{0x10, 0x10, 0x00})

	// 2. Conformant minimal 9-byte dec3 (ETSI TS 102 366 §F.6.1, 5-byte payload):
	//    E-AC3 2.0: acmod=2, lfeon=0 -> payload[3] = (2<<1)|0 = 0x04 (must NOT be clamped to 6!)
	dec3_20 := mp4Box("dec3", []byte{0x06, 0x00, 0x20, 0x04, 0x00})
	//    E-AC3 5.1: acmod=7, lfeon=1 -> payload[3] = (7<<1)|1 = 0x0F
	dec3_51 := mp4Box("dec3", []byte{0x06, 0x00, 0x20, 0x0F, 0x00})

	// 3. Conformant ISO BMFF dOps (Opus Encapsulation §4.3.2): version=0, OutputChannelCount=6
	dops_51 := mp4Box("dOps", []byte{0x00, 0x06, 0x01, 0x38, 0x00, 0x00, 0xBB, 0x80, 0x00, 0x00, 0x01})

	// 4. Conformant esds with decoy 0x05 byte inside DecoderConfigDescriptor (objectTypeIndication=0x05)
	//    before real 0x05 DecoderSpecificInfo carrying AAC-LC 5.1 ASC (AOT=2, freqIdx=3, chCfg=6 -> 0x11 0xB0).
	esdsPayload := []byte{
		0x00, 0x00, 0x00, 0x00, // FullBox version+flags
		0x03, 0x19, // ES_Descriptor (len=25)
		0x00, 0x01, 0x00, // ES_ID=1, flags=0
		0x04, 0x11, // DecoderConfigDescriptor (len=17)
		0x05,                   // decoy 0x05 byte in objectTypeIndication!
		0x15, 0x00, 0x00, 0x00, // streamType + bufferSizeDB
		0x00, 0x02, 0x00, 0x00, // maxBitrate
		0x00, 0x02, 0x00, 0x00, // avgBitrate (13 bytes total)
		0x05, 0x02, // Real DecoderSpecificInfo (len=2)
		0x11, 0xB0, // AAC-LC 48kHz 5.1 (channelConfig=6)
	}
	esds_51 := mp4Box("esds", esdsPayload)

	cases := []struct {
		name      string
		fourcc    string
		hdrCh     int
		child     []byte
		wantCodec string
		wantCh    int
	}{
		{"dac3_5.1", "ac-3", 2, dac3_51, "AC3", 6},
		{"dac3_2.0", "ac-3", 2, dac3_20, "AC3", 2},
		{"dec3_2.0_no_clamp", "ec-3", 2, dec3_20, "E-AC3", 2},
		{"dec3_5.1", "ec-3", 2, dec3_51, "E-AC3", 6},
		{"dOps_5.1", "Opus", 2, dops_51, "Opus", 6},
		{"esds_5.1_with_decoy_0x05", "mp4a", 2, esds_51, "AAC", 6},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			moov := mp4Box("moov", append(
				buildMP4VideoTrak("hev1", 1920, 1080),
				buildMP4AudioTrakWithChild(tc.fourcc, tc.hdrCh, tc.child)...,
			))
			data := append(ftyp, moov...)
			res := probeReader(newCountingReader(data), ".mp4", int64(len(data)))
			if res.AudioCodec != tc.wantCodec || res.AudioChannels != tc.wantCh {
				t.Errorf("%s: got codec=%q ch=%d, want %q/%d", tc.name, res.AudioCodec, res.AudioChannels, tc.wantCodec, tc.wantCh)
			}
		})
	}
}

func TestMPEGTSDVBDescriptors(t *testing.T) {
	pat := buildTSPacket(0x0000, true, false, buildPATPayload(0x0300))
	pad := buildTSPacket(0x1FFF, false, false, nil)

	cases := []struct {
		name      string
		desc      []byte
		wantAudio string
	}{
		{"DVB_0x6A_AC3", []byte{0x6A, 0x01, 0x00}, "AC3"},
		{"DVB_0x7A_EAC3", []byte{0x7A, 0x01, 0x00}, "E-AC3"},
		{"DVB_0x7B_DTS", []byte{0x7B, 0x01, 0x00}, "DTS"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pmt := buildTSPacket(0x0300, true, false, buildPMTPayload([]tsStreamSpec{
				{streamType: 0x24, esPID: 0x0301},
				{streamType: 0x06, esPID: 0x0302, desc: tc.desc},
			}))
			tsData := append(append(pat, pmt...), pad...)
			res := probeReader(newCountingReader(tsData), ".ts", int64(len(tsData)))
			if !res.Complete || res.VideoCodec != "x265" || res.AudioCodec != tc.wantAudio {
				t.Errorf("%s: got %+v, want x265 + %s", tc.name, res, tc.wantAudio)
			}
		})
	}
}

func TestScanCollectionSymlinksUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test runs on Unix platforms")
	}
	base := t.TempDir()
	lib := filepath.Join(base, "library")
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(lib, 0755); err != nil {
		t.Fatalf("mkdir lib: %v", err)
	}
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	targetFile := filepath.Join(realDir, "linked.x265.1080p.mkv")
	if err := os.WriteFile(targetFile, make([]byte, 4096), 0644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	// File symlink should be followed; directory symlink loop should be skipped.
	if err := os.Symlink(targetFile, filepath.Join(lib, "linked.x265.1080p.mkv")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(lib, filepath.Join(lib, "loop_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	items, _, err := ScanCollection(context.Background(), lib, ScanOptions{})
	if err != nil {
		t.Fatalf("ScanCollection: %v", err)
	}
	if len(items) != 1 || items[0].FileSize != 4096 {
		t.Fatalf("expected 1 symlinked video file, got %+v", items)
	}
}

func TestAudioLessVideoStopsAtTier1(t *testing.T) {
	// Silent MP4 (video only, no audio track) padded to 512 KB.
	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	moov := mp4Box("moov", buildMP4VideoTrak("avc1", 1920, 1080))
	mdat := mp4Box("mdat", make([]byte, 512*1024))
	fileBytes := append(append(ftyp, moov...), mdat...)

	cr := newCountingReader(fileBytes)
	res := probeReader(cr, ".mp4", int64(len(fileBytes)))
	if res.VideoCodec != "x264" || !res.Complete {
		t.Fatalf("silent MP4 failed: %+v", res)
	}
	if cr.bytesRead > headReadSize {
		t.Errorf("silent MP4 escalated past 64 KB fast path: read %d bytes", cr.bytesRead)
	}
}

// --------------------------------------------------------------------------------
// Phase 1c: MKV SeekHead, Trailing Tracks, Multi-Track & Counting-Reader Tests
// --------------------------------------------------------------------------------

func TestMKVSeekHeadDistantTracksAndMinimalIO(t *testing.T) {
	ebmlHdr := ebmlElem([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte{0x42, 0x86, 0x81, 0x01})
	// Unknown-size Segment header: 0x18538067 + 0x01FFFFFFFFFFFFFF
	segHdr := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}

	// Build Tracks to place at ~2.5 MB offset relative to Segment data start.
	tracks := buildMKVTracks("V_MPEGH/ISO/HEVC", 3840, 2160, "A_AC3", 6)

	// Build SeekHead pointing to Tracks at fixed relative offset 2_500_000.
	const targetRelPos = 2_500_000
	seekEntry := append(
		ebmlElem([]byte{0x53, 0xAB}, []byte{0x16, 0x54, 0xAE, 0x6B}),
		ebmlElem([]byte{0x53, 0xAC}, ebmlUintBytes(targetRelPos))...,
	)
	seekHead := ebmlElem([]byte{0x11, 0x4D, 0x9B, 0x74}, ebmlElem([]byte{0x4D, 0xBB}, seekEntry))

	// Pad between SeekHead and targetRelPos with 2.5 MB dummy attachment data.
	padLen := targetRelPos - len(seekHead)
	fileBytes := make([]byte, 0, len(ebmlHdr)+len(segHdr)+targetRelPos+len(tracks)+4096)
	fileBytes = append(fileBytes, ebmlHdr...)
	fileBytes = append(fileBytes, segHdr...)
	fileBytes = append(fileBytes, seekHead...)
	fileBytes = append(fileBytes, make([]byte, padLen)...)
	fileBytes = append(fileBytes, tracks...)
	fileBytes = append(fileBytes, make([]byte, 4096)...)

	cr := newCountingReader(fileBytes)
	res := probeReader(cr, ".mkv", int64(len(fileBytes)))

	if !res.Complete || res.VideoCodec != "x265" || res.Width != 3840 || res.Height != 2160 || res.AudioCodec != "AC3" || res.AudioChannels != 6 {
		t.Fatalf("MKV SeekHead parse failed: %+v", res)
	}
	if cr.bytesRead > 192*1024 {
		t.Errorf("MKV SeekHead read too many bytes (%d > 192 KB)", cr.bytesRead)
	}
}

func TestMKVTrailingTracksNoSeekHead(t *testing.T) {
	ebmlHdr := ebmlElem([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte{0x42, 0x86, 0x81, 0x01})
	segHdr := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	tracks := buildMKVTracks("V_MPEG4/ISO/AVC", 1920, 1080, "A_DTS", 6)

	fileBytes := append(ebmlHdr, segHdr...)
	fileBytes = append(fileBytes, make([]byte, 1024*1024)...) // 1 MB payload with no SeekHead
	fileBytes = append(fileBytes, tracks...)
	fileBytes = append(fileBytes, make([]byte, 1024)...)

	cr := newCountingReader(fileBytes)
	res := probeReader(cr, ".mkv", int64(len(fileBytes)))
	if !res.Complete || res.VideoCodec != "x264" || res.AudioCodec != "DTS" || res.AudioChannels != 6 {
		t.Fatalf("MKV trailing Tracks fallback failed: %+v", res)
	}
}

func TestMultiTrackSelectionPolicy(t *testing.T) {
	// Video: 720p x264 first, then 1080p x265 (larger area wins), then 1080p AV1 (tie -> earlier wins).
	// Audio: 2.0 AAC, then 5.1 AC3 (more channels wins), then 5.1 DTS (tie -> earlier wins).
	var res ProbeResult
	res.updateVideoTrack("x264", 1280, 720)
	res.updateVideoTrack("x265", 1920, 1080)
	res.updateVideoTrack("AV1", 1920, 1080)

	res.updateAudioTrack("AAC", 2)
	res.updateAudioTrack("AC3", 6)
	res.updateAudioTrack("DTS", 6)

	if res.VideoCodec != "x265" || res.Width != 1920 || res.Height != 1080 {
		t.Errorf("video policy mismatch: %+v", res)
	}
	if res.AudioCodec != "AC3" || res.AudioChannels != 6 {
		t.Errorf("audio policy mismatch: %+v", res)
	}
}

// --------------------------------------------------------------------------------
// Phase 1d: MPEG-TS / M2TS PSI & Descriptor Tests
// --------------------------------------------------------------------------------

func TestMPEGTS188AndM2TS192(t *testing.T) {
	pat := buildTSPacket(0x0000, true, true, buildPATPayload(0x0100))
	pmt := buildTSPacket(0x0100, true, false, buildPMTPayload([]tsStreamSpec{
		{streamType: 0x24, esPID: 0x1011}, // HEVC -> x265
		{streamType: 0x82, esPID: 0x1100}, // DTS
	}))
	pad := buildTSPacket(0x1FFF, false, false, nil)

	// 188-byte .ts
	tsData := append(append(pat, pmt...), pad...)
	resTS := probeReader(newCountingReader(tsData), ".ts", int64(len(tsData)))
	if !resTS.Complete || resTS.VideoCodec != "x265" || resTS.AudioCodec != "DTS" {
		t.Fatalf("188-byte TS parse failed: %+v", resTS)
	}

	// 192-byte .m2ts (4-byte TP_extra_header prefix per packet)
	var m2tsData []byte
	for _, pkt := range [][]byte{pat, pmt, pad} {
		m2tsData = append(m2tsData, 0x00, 0x00, 0x00, 0x01)
		m2tsData = append(m2tsData, pkt...)
	}
	resM2TS := probeReader(newCountingReader(m2tsData), ".m2ts", int64(len(m2tsData)))
	if !resM2TS.Complete || resM2TS.VideoCodec != "x265" || resM2TS.AudioCodec != "DTS" {
		t.Fatalf("192-byte M2TS parse failed: %+v", resM2TS)
	}
}

func TestMPEGTSPrivate0x06AndSCTE35Negative(t *testing.T) {
	pat := buildTSPacket(0x0000, true, false, buildPATPayload(0x0200))
	// 0x86 = SCTE-35 splice info (MUST NOT be classified as DTS!)
	// 0x06 + registration_descriptor 'AC-3' -> AC3
	regAC3 := []byte{0x05, 0x04, 'A', 'C', '-', '3'}
	pmt := buildTSPacket(0x0200, true, false, buildPMTPayload([]tsStreamSpec{
		{streamType: 0x1B, esPID: 0x0201},               // H.264 -> x264
		{streamType: 0x86, esPID: 0x0202},               // SCTE-35 splice info (ignore!)
		{streamType: 0x06, esPID: 0x0203, desc: regAC3}, // DVB AC-3 via registration_descriptor
	}))
	pad := buildTSPacket(0x1FFF, false, false, nil)

	tsData := append(append(pat, pmt...), pad...)
	res := probeReader(newCountingReader(tsData), ".ts", int64(len(tsData)))
	if !res.Complete || res.VideoCodec != "x264" || res.AudioCodec != "AC3" {
		t.Fatalf("DVB 0x06 / SCTE-35 test failed: %+v (expected x264 + AC3, NOT DTS)", res)
	}
}

func TestCorruptContainersNoPanic(t *testing.T) {
	corruptInputs := [][]byte{
		{},
		{0x1A, 0x45, 0xDF, 0xA3, 0xFF, 0xFF, 0xFF, 0xFF},
		{0x00, 0x00, 0x00, 0x01, 'm', 'o', 'o', 'v', 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		{0x47, 0x40, 0x00, 0x30, 0xFF},
	}
	exts := []string{".mkv", ".mp4", ".ts", ".m2ts", ".avi"}
	for _, ext := range exts {
		for _, data := range corruptInputs {
			_ = probeReader(newCountingReader(data), ext, int64(len(data)))
		}
	}
}

// --------------------------------------------------------------------------------
// Phase 2: Cache (Two-Root, Halving Eviction, Invalidation) & Pipeline Tests
// --------------------------------------------------------------------------------

func TestCacheDifferentRootFolderRecomputesTitle(t *testing.T) {
	base := t.TempDir()
	movieDir := filepath.Join(base, "Movies", "Inception")
	if err := os.MkdirAll(movieDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	moov := mp4Box("moov", buildMP4VideoTrak("hev1", 1920, 1080))
	moviePath := filepath.Join(movieDir, "film.mp4")
	if err := os.WriteFile(moviePath, append(ftyp, moov...), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	cache := NewCache(100)

	// Scan 1: root = base/Movies -> Title should be "Inception"
	items1, hits1, err := ScanCollection(context.Background(), filepath.Join(base, "Movies"), ScanOptions{Cache: cache})
	if err != nil || len(items1) != 1 || hits1 != 0 {
		t.Fatalf("scan 1 failed: err=%v len=%d hits=%d", err, len(items1), hits1)
	}
	if items1[0].Title != "Inception" || items1[0].VideoCodec != "x265" {
		t.Errorf("scan 1 unexpected item: %+v", items1[0])
	}

	// Scan 2: root = base -> Cache hit on ProbeResult, but Title MUST be recomputed to "Movies" (not stale "Inception")!
	items2, hits2, err := ScanCollection(context.Background(), base, ScanOptions{Cache: cache})
	if err != nil || len(items2) != 1 || hits2 != 1 {
		t.Fatalf("scan 2 failed: err=%v len=%d hits=%d", err, len(items2), hits2)
	}
	if items2[0].Title != "Movies" || items2[0].VideoCodec != "x265" {
		t.Errorf("scan 2 stale title or bad codec: %+v", items2[0])
	}

	// Scan 3: BypassCache=true -> 0 cache hits, repopulates cache.
	items3, hits3, err := ScanCollection(context.Background(), base, ScanOptions{Cache: cache, BypassCache: true})
	if err != nil || len(items3) != 1 || hits3 != 0 {
		t.Fatalf("scan 3 bypass failed: err=%v len=%d hits=%d", err, len(items3), hits3)
	}

	// Touch file with new size -> cache miss on next incremental scan.
	if err := os.WriteFile(moviePath, append(append(ftyp, moov...), make([]byte, 128)...), 0644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	_ = os.Chtimes(moviePath, time.Now().Add(time.Second), time.Now().Add(time.Second))
	_, hits4, err := ScanCollection(context.Background(), base, ScanOptions{Cache: cache})
	if err != nil || hits4 != 0 {
		t.Fatalf("expected cache miss after file modification, got err=%v hits=%d", err, hits4)
	}
}

func TestCacheHalvingEviction(t *testing.T) {
	c := NewCache(10)
	for i := 0; i < 12; i++ {
		c.Put(fmt.Sprintf(`C:\movies\m_%02d.mkv`, i), int64(i+1)*100, 1000, ProbeResult{VideoCodec: "x265"})
	}
	if c.Len() > 10 || c.Len() < 5 {
		t.Fatalf("expected halving eviction to leave 5..10 entries, got %d", c.Len())
	}
}

func TestExtractTitlesAndSeasonAndDirs(t *testing.T) {
	sep := string(filepath.Separator)
	base := filepath.Join(t.TempDir(), "Media")

	cases := []struct {
		name          string
		root          string
		relPath       string
		wantTitle     string
		wantSeason    string
		wantShow      string
		wantSeasonDir string
	}{
		{
			name:          "standard_season_1_padding_regression",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Breaking Bad", "Season 1", "ep01.mkv"),
			wantTitle:     "Breaking Bad",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "Breaking Bad"),
			wantSeasonDir: filepath.Join(base, "TV", "Breaking Bad", "Season 1"),
		},
		{
			name:          "season_underscore_variant",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Dark", "Season_02", "ep.mkv"),
			wantTitle:     "Dark",
			wantSeason:    "S02",
			wantShow:      filepath.Join(base, "TV", "Dark"),
			wantSeasonDir: filepath.Join(base, "TV", "Dark", "Season_02"),
		},
		{
			name:          "S_dot_and_underscore_variants",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Andor", "S.5", "ep.mkv"),
			wantTitle:     "Andor",
			wantSeason:    "S05",
			wantShow:      filepath.Join(base, "TV", "Andor"),
			wantSeasonDir: filepath.Join(base, "TV", "Andor", "S.5"),
		},
		{
			name:          "S_underscore_variant",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Andor", "S_6", "ep.mkv"),
			wantTitle:     "Andor",
			wantSeason:    "S06",
			wantShow:      filepath.Join(base, "TV", "Andor"),
			wantSeasonDir: filepath.Join(base, "TV", "Andor", "S_6"),
		},
		{
			name:          "specials_folder",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Sherlock", "Specials", "special.mkv"),
			wantTitle:     "Sherlock",
			wantSeason:    "S00",
			wantShow:      filepath.Join(base, "TV", "Sherlock"),
			wantSeasonDir: filepath.Join(base, "TV", "Sherlock", "Specials"),
		},
		{
			name:          "arbitrary_deep_nesting",
			root:          base,
			relPath:       filepath.Join("Library", "TV", "Breaking Bad", "Season 04", "ep01.mkv"),
			wantTitle:     "Breaking Bad",
			wantSeason:    "S04",
			wantShow:      filepath.Join(base, "Library", "TV", "Breaking Bad"),
			wantSeasonDir: filepath.Join(base, "Library", "TV", "Breaking Bad", "Season 04"),
		},
		{
			name:          "single_show_folder_as_root",
			root:          filepath.Join(base, "TV", "Breaking Bad"),
			relPath:       filepath.Join("Season 01", "ep01.mkv"),
			wantTitle:     "Breaking Bad",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "Breaking Bad"),
			wantSeasonDir: filepath.Join(base, "TV", "Breaking Bad", "Season 01"),
		},
		{
			name:          "single_season_folder_as_root",
			root:          filepath.Join(base, "TV", "Breaking Bad", "Season 01"),
			relPath:       "ep01.mkv",
			wantTitle:     "Breaking Bad",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "Breaking Bad"),
			wantSeasonDir: filepath.Join(base, "TV", "Breaking Bad", "Season 01"),
		},
		{
			name:          "flat_show_folder_with_3digit_episode",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("One Piece", "One.Piece.S01E105.mkv"),
			wantTitle:     "One Piece",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "One Piece"),
			wantSeasonDir: filepath.Join(base, "TV", "One Piece"),
		},
		{
			name:          "movie_no_season",
			root:          filepath.Join(base, "Movies"),
			relPath:       filepath.Join("Inception (2010)", "Inception.mkv"),
			wantTitle:     "Inception (2010)",
			wantSeason:    "",
			wantShow:      filepath.Join(base, "Movies", "Inception (2010)"),
			wantSeasonDir: filepath.Join(base, "Movies", "Inception (2010)"),
		},
		{
			name:          "nested_disc1_under_season_shares_show_dir",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Lost", "Season 1", "Disc 1", "ep01.mkv"),
			wantTitle:     "Lost",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "Lost"),
			wantSeasonDir: filepath.Join(base, "TV", "Lost", "Season 1", "Disc 1"),
		},
		{
			name:          "nested_disc2_under_season_shares_show_dir",
			root:          filepath.Join(base, "TV"),
			relPath:       filepath.Join("Lost", "Season 1", "Disc 2", "ep05.mkv"),
			wantTitle:     "Lost",
			wantSeason:    "S01",
			wantShow:      filepath.Join(base, "TV", "Lost"),
			wantSeasonDir: filepath.Join(base, "TV", "Lost", "Season 1", "Disc 2"),
		},
	}

	_ = sep
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullPath := filepath.Join(tc.root, tc.relPath)
			info := buildMediaFileInfo(fullPath, tc.root, 1024, ProbeResult{VideoCodec: "x265"})
			if info.Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", info.Title, tc.wantTitle)
			}
			if info.Season != tc.wantSeason {
				t.Errorf("Season = %q, want %q", info.Season, tc.wantSeason)
			}
			if info.ShowDir != tc.wantShow {
				t.Errorf("ShowDir = %q, want %q", info.ShowDir, tc.wantShow)
			}
			if info.DirectoryPath != tc.wantSeasonDir {
				t.Errorf("SeasonDir (DirectoryPath) = %q, want %q", info.DirectoryPath, tc.wantSeasonDir)
			}
		})
	}
}

// --------------------------------------------------------------------------------
// Fuzz Targets & Microbenchmarks
// --------------------------------------------------------------------------------

func FuzzParseMKV(f *testing.F) {
	f.Add([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x18, 0x53, 0x80, 0x67, 0x16, 0x54, 0xAE, 0x6B})
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = probeReader(newCountingReader(data), ".mkv", int64(len(data)))
	})
}

func FuzzParseMP4(f *testing.F) {
	f.Add(mp4Box("moov", buildMP4VideoTrak("hev1", 1920, 1080)))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = probeReader(newCountingReader(data), ".mp4", int64(len(data)))
	})
}

func FuzzParseMPEGTS(f *testing.F) {
	f.Add(buildTSPacket(0x0000, true, false, buildPATPayload(0x0100)))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = probeReader(newCountingReader(data), ".ts", int64(len(data)))
	})
}

func BenchmarkProbeMP4FastPath(b *testing.B) {
	ftyp := mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	moov := mp4Box("moov", append(buildMP4VideoTrak("hev1", 3840, 2160), buildMP4AudioTrak("ec-3", 6)...))
	mdat := mp4Box("mdat", make([]byte, 128*1024))
	data := append(append(ftyp, moov...), mdat...)

	r := bytes.NewReader(data)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.Seek(0, io.SeekStart)
		_ = probeReader(r, ".mp4", int64(len(data)))
	}
}
