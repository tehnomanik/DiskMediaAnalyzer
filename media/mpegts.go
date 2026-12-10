package media

import (
	"bytes"
	"encoding/binary"
	"io"
)

// probeMPEGTS parses 188-byte (.ts) and 192-byte (.m2ts) MPEG-TS PSI tables (PAT -> PMT).
// Scans the 64 KB head buffer first; escalates once to a pooled 256 KB read if PAT/PMT
// has not appeared yet.
func probeMPEGTS(r io.ReadSeeker, fileSize int64, headBuf []byte, res *ProbeResult) {
	if parseMPEGTSBuf(headBuf, res) {
		res.Complete = true
		return
	}

	if fileSize > int64(len(headBuf)) {
		bufPtr := deepBufPool.Get().(*[]byte)
		defer deepBufPool.Put(bufPtr)

		deepBuf := readChunkAt(r, 0, fileSize, *bufPtr)
		if len(deepBuf) > 0 && parseMPEGTSBuf(deepBuf, res) {
			res.Complete = true
		}
	}
}

func detectTSStride(buf []byte) (stride int, syncOffset int, ok bool) {
	// Standard 188-byte MPEG-TS: sync byte 0x47 at 0, 188, 376.
	if len(buf) >= 188*3 && buf[0] == 0x47 && buf[188] == 0x47 && buf[376] == 0x47 {
		return 188, 0, true
	}
	// Blu-ray 192-byte M2TS: 4-byte TP_extra_header + 188-byte TS packet (0x47 at 4, 196, 388).
	if len(buf) >= 192*3 && buf[4] == 0x47 && buf[196] == 0x47 && buf[388] == 0x47 {
		return 192, 4, true
	}
	// Short buffer (2 packets, useful for compact unit test fixtures).
	if len(buf) >= 188*2 && buf[0] == 0x47 && buf[188] == 0x47 {
		return 188, 0, true
	}
	if len(buf) >= 192*2 && buf[4] == 0x47 && buf[196] == 0x47 {
		return 192, 4, true
	}
	return 0, 0, false
}

func extractTSPayload(pkt []byte) (pid uint16, pusi bool, payload []byte, ok bool) {
	if len(pkt) < 188 || pkt[0] != 0x47 {
		return 0, false, nil, false
	}
	pusi = (pkt[1] & 0x40) != 0
	pid = (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
	afc := (pkt[3] >> 4) & 0x03

	// afc: 01 = payload only, 10 = adaptation only, 11 = adaptation + payload
	if afc == 0 || afc == 2 {
		return pid, pusi, nil, false
	}

	off := 4
	if afc == 3 {
		if off >= len(pkt) {
			return pid, pusi, nil, false
		}
		adaptLen := int(pkt[off])
		off += 1 + adaptLen
		if off >= len(pkt) {
			return pid, pusi, nil, false
		}
	}

	return pid, pusi, pkt[off:], true
}

func parseMPEGTSBuf(buf []byte, res *ProbeResult) bool {
	stride, syncOff, ok := detectTSStride(buf)
	if !ok {
		return false
	}

	pmtPID := uint16(0)

	// Pass 1: Find PAT (PID 0x0000) and select the first non-NIT program's PMT PID.
	for off := 0; off+stride <= len(buf); off += stride {
		pkt := buf[off+syncOff : off+syncOff+188]
		pid, pusi, payload, valid := extractTSPayload(pkt)
		if !valid || pid != 0x0000 || !pusi {
			continue
		}
		if foundPID := parsePATSection(payload); foundPID != 0 {
			pmtPID = foundPID
			break
		}
	}

	if pmtPID == 0 {
		return false
	}

	// Pass 2: Find PMT on pmtPID and parse elementary streams.
	for off := 0; off+stride <= len(buf); off += stride {
		pkt := buf[off+syncOff : off+syncOff+188]
		pid, pusi, payload, valid := extractTSPayload(pkt)
		if !valid || pid != pmtPID || !pusi {
			continue
		}
		if parsePMTSection(payload, res) {
			return true
		}
	}

	return false
}

func parsePATSection(payload []byte) uint16 {
	if len(payload) < 1 {
		return 0
	}
	pointer := int(payload[0])
	secStart := 1 + pointer
	if secStart+8 > len(payload) {
		return 0
	}
	sec := payload[secStart:]
	if sec[0] != 0x00 { // table_id == 0x00 (PAT)
		return 0
	}
	sectionLen := int(binary.BigEndian.Uint16(sec[1:3]) & 0x0FFF)
	secEnd := 3 + sectionLen - 4 // exclude 4-byte CRC32
	if secEnd > len(sec) {
		secEnd = len(sec)
	}
	// Program entries start at byte 8 (4 bytes each: program_number(2), reserved+PID(2)).
	for p := 8; p+4 <= secEnd; p += 4 {
		progNum := binary.BigEndian.Uint16(sec[p : p+2])
		pid := binary.BigEndian.Uint16(sec[p+2:p+4]) & 0x1FFF
		if progNum != 0 && pid != 0 {
			return pid
		}
	}
	return 0
}

// parsePMTSection parses a single-packet PMT PSI section (multi-packet PMT
// reassembly is out of scope; sections exceeding one 188-byte packet are clamped).
func parsePMTSection(payload []byte, res *ProbeResult) bool {
	if len(payload) < 1 {
		return false
	}
	pointer := int(payload[0])
	secStart := 1 + pointer
	if secStart+12 > len(payload) {
		return false
	}
	sec := payload[secStart:]
	if sec[0] != 0x02 { // table_id == 0x02 (PMT)
		return false
	}
	sectionLen := int(binary.BigEndian.Uint16(sec[1:3]) & 0x0FFF)
	secEnd := 3 + sectionLen - 4 // exclude 4-byte CRC32
	if secEnd > len(sec) {
		secEnd = len(sec)
	}
	if secEnd < 12 {
		return false
	}

	programInfoLen := int(binary.BigEndian.Uint16(sec[10:12]) & 0x0FFF)
	p := 12 + programInfoLen
	if p > secEnd {
		return false
	}

	for p+5 <= secEnd {
		streamType := sec[p]
		esInfoLen := int(binary.BigEndian.Uint16(sec[p+3:p+5]) & 0x0FFF)
		descStart := p + 5
		descEnd := descStart + esInfoLen
		if descEnd > secEnd {
			descEnd = secEnd
		}
		descriptors := sec[descStart:descEnd]

		classifyTSStream(streamType, descriptors, res)

		p = descEnd
	}

	return true
}

func classifyTSStream(streamType byte, descriptors []byte, res *ProbeResult) {
	switch streamType {
	// Dedicated video stream types
	case 0x1B: // H.264 / AVC
		res.updateVideoTrack("x264", 0, 0)
	case 0x24: // H.265 / HEVC
		res.updateVideoTrack("x265", 0, 0)
	case 0x02: // MPEG-2 Video
		res.updateVideoTrack("MPEG2", 0, 0)
	case 0xEA: // SMPTE RP 227 (Blu-ray) VC-1
		res.updateVideoTrack("VC-1", 0, 0)

	// Dedicated audio stream types (0x86 intentionally excluded: SCTE-35 splice info)
	case 0x0F, 0x11: // ADTS / LATM AAC
		res.updateAudioTrack("AAC", 0)
	case 0x03, 0x04: // MPEG-1 / MPEG-2 Audio
		res.updateAudioTrack("MPEG Audio", 0)
	case 0x81: // ATSC / Blu-ray AC-3
		res.updateAudioTrack("AC3", 0)
	case 0x82, 0x85: // Blu-ray DTS / DTS-HD
		res.updateAudioTrack("DTS", 0)
	case 0x83: // Blu-ray TrueHD / MLP
		res.updateAudioTrack("TrueHD", 0)
	case 0x84, 0x87: // ATSC / Blu-ray E-AC-3
		res.updateAudioTrack("E-AC3", 0)

	// Private PES data (DVB / broadcast / FFmpeg TS): inspect ES descriptors
	case 0x06:
		parseTSPrivateDescriptors(descriptors, res)
	}
}

func parseTSPrivateDescriptors(desc []byte, res *ProbeResult) {
	for p := 0; p+2 <= len(desc); {
		tag := desc[p]
		length := int(desc[p+1])
		bodyStart := p + 2
		bodyEnd := bodyStart + length
		if bodyEnd > len(desc) {
			break
		}
		body := desc[bodyStart:bodyEnd]

		switch tag {
		case 0x05: // registration_descriptor
			if len(body) >= 4 {
				id := body[:4]
				switch {
				case bytes.EqualFold(id, []byte("AC-3")):
					res.updateAudioTrack("AC3", 0)
				case bytes.EqualFold(id, []byte("EAC3")):
					res.updateAudioTrack("E-AC3", 0)
				case bytes.EqualFold(id, []byte("DTS1")) ||
					bytes.EqualFold(id, []byte("DTS2")) ||
					bytes.EqualFold(id, []byte("DTS3")) ||
					bytes.EqualFold(id, []byte("DTSH")) ||
					bytes.EqualFold(id, []byte("DTSE")):
					res.updateAudioTrack("DTS", 0)
				case bytes.EqualFold(id, []byte("MLP ")):
					res.updateAudioTrack("TrueHD", 0)
				case bytes.EqualFold(id, []byte("VC-1")):
					res.updateVideoTrack("VC-1", 0, 0)
				}
			}
		case 0x6A: // DVB AC-3 descriptor
			res.updateAudioTrack("AC3", 0)
		case 0x7A: // DVB Enhanced AC-3 descriptor
			res.updateAudioTrack("E-AC3", 0)
		case 0x7B: // DVB DTS descriptor
			res.updateAudioTrack("DTS", 0)
		}

		p = bodyEnd
	}
}
