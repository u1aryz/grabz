package hls

import (
	"bytes"
	"encoding/binary"
	"math"
)

const (
	tsPacketSize = 188
	tsSyncByte   = 0x47
	minTSPackets = 3
)

var (
	pngSig   = []byte("\x89PNG\r\n\x1a\n")
	gif87Sig = []byte("GIF87a")
	gif89Sig = []byte("GIF89a")
)

// stripImagePrefix drops an image that disguises a TS segment. When b starts with a
// PNG, JPEG, GIF, or BMP image, it returns b from the first offset at or after the image
// where at least minTSPackets contiguous MPEG-TS packets run to the end of b.
// Otherwise, or when no such offset exists, it returns b unchanged.
func stripImagePrefix(b []byte) []byte {
	start, ok := imagePrefixStart(b)
	if !ok {
		return b
	}
	if off := findTS(b, start); off >= 0 {
		return b[off:]
	}
	return b
}

// imagePrefixStart reports whether b begins with a supported image header and returns
// the offset where a trailing TS segment may begin: the parsed end of the image when
// complete, or the end of the image header when the prefix is truncated.
func imagePrefixStart(b []byte) (int, bool) {
	switch {
	case bytes.HasPrefix(b, pngSig):
		if end, ok := pngEnd(b); ok {
			return end, true
		}
		return len(pngSig), true
	case bytes.HasPrefix(b, gif87Sig) || bytes.HasPrefix(b, gif89Sig):
		if end, ok := gifEnd(b); ok {
			return end, true
		}
		return len(gif89Sig), true
	case isJPEG(b):
		if end, ok := jpegEnd(b); ok {
			return end, true
		}
		return 4, true
	default:
		return bmpPrefixStart(b)
	}
}

func i64ToInt(v int64) (int, bool) {
	if v < 0 || v > math.MaxInt {
		return 0, false
	}
	return int(v), true
}

func pngEnd(b []byte) (int, bool) {
	pos := len(pngSig)
	for first := true; pos+12 <= len(b); first = false {
		n, ok := i64ToInt(int64(binary.BigEndian.Uint32(b[pos : pos+4])))
		if !ok || n > len(b)-pos-12 {
			return 0, false
		}
		typ := b[pos+4 : pos+8]
		for _, c := range typ {
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return 0, false
			}
		}
		if first && (string(typ) != "IHDR" || n != 13) {
			return 0, false
		}
		pos += 12 + n
		if string(typ) == "IEND" {
			return pos, n == 0
		}
	}
	return 0, false
}

func gifEnd(b []byte) (int, bool) {
	if len(b) < 13 {
		return 0, false
	}
	if binary.LittleEndian.Uint16(b[6:8]) == 0 || binary.LittleEndian.Uint16(b[8:10]) == 0 {
		return 0, false
	}
	pos := 13
	if b[10]&0x80 != 0 {
		pos += 3 << ((b[10] & 0x07) + 1)
	}
	hasImage := false
	for pos < len(b) {
		switch b[pos] {
		case 0x3b:
			return pos + 1, hasImage
		case 0x21:
			if pos+2 > len(b) {
				return 0, false
			}
			var ok bool
			if pos, ok = skipGIFSubBlocks(b, pos+2); !ok {
				return 0, false
			}
		case 0x2c:
			if pos+10 > len(b) {
				return 0, false
			}
			packed := b[pos+9]
			pos += 10
			if packed&0x80 != 0 {
				pos += 3 << ((packed & 0x07) + 1)
			}
			if pos >= len(b) {
				return 0, false
			}
			var ok bool
			if pos, ok = skipGIFSubBlocks(b, pos+1); !ok {
				return 0, false
			}
			hasImage = true
		default:
			return 0, false
		}
	}
	return 0, false
}

func skipGIFSubBlocks(b []byte, pos int) (int, bool) {
	for pos < len(b) {
		n := int(b[pos])
		pos++
		if n == 0 {
			return pos, true
		}
		if n > len(b)-pos {
			return 0, false
		}
		pos += n
	}
	return 0, false
}

func isJPEG(b []byte) bool {
	return len(b) >= 4 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff && b[3] >= 0xc0
}

func jpegEnd(b []byte) (int, bool) {
	pos := 2
	hasSOS := false
	for pos < len(b) {
		if b[pos] != 0xff {
			return 0, false
		}
		for pos < len(b) && b[pos] == 0xff {
			pos++
		}
		if pos >= len(b) {
			return 0, false
		}
		m := b[pos]
		pos++
		switch {
		case m == 0xd9:
			return pos, hasSOS
		case m == 0x00 || m == 0xd8:
			return 0, false
		case m == 0x01 || (0xd0 <= m && m <= 0xd7):
			continue
		}
		if pos+2 > len(b) {
			return 0, false
		}
		segLen := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		if segLen < 2 || segLen > len(b)-pos {
			return 0, false
		}
		pos += segLen
		if m == 0xda {
			hasSOS = true
			var ok bool
			if pos, ok = skipJPEGScan(b, pos); !ok {
				return 0, false
			}
		}
	}
	return 0, false
}

func skipJPEGScan(b []byte, pos int) (int, bool) {
	for pos < len(b) {
		i := bytes.IndexByte(b[pos:], 0xff)
		if i < 0 {
			return 0, false
		}
		pos += i
		j := pos
		for j < len(b) && b[j] == 0xff {
			j++
		}
		if j >= len(b) {
			return 0, false
		}
		if next := b[j]; next == 0x00 || (0xd0 <= next && next <= 0xd7) {
			pos = j + 1
			continue
		}
		return pos, true
	}
	return 0, false
}

func bmpPrefixStart(b []byte) (int, bool) {
	if len(b) < 26 || b[0] != 'B' || b[1] != 'M' {
		return 0, false
	}
	if b[6] != 0 || b[7] != 0 || b[8] != 0 || b[9] != 0 {
		return 0, false
	}
	dibSize := binary.LittleEndian.Uint32(b[14:18])
	switch dibSize {
	case 12, 40, 52, 56, 64, 108, 124:
	default:
		return 0, false
	}
	offBits, ok := i64ToInt(int64(binary.LittleEndian.Uint32(b[10:14])))
	if !ok || offBits < 14+int(dibSize) || offBits > len(b) {
		return 0, false
	}
	planesOff := 26
	if dibSize == 12 {
		planesOff = 22
	}
	if binary.LittleEndian.Uint16(b[planesOff:planesOff+2]) != 1 {
		return 0, false
	}
	if fileSize, ok := i64ToInt(int64(binary.LittleEndian.Uint32(b[2:6]))); ok && fileSize >= offBits && fileSize < len(b) {
		return fileSize, true
	}
	if end, ok := bmpPixelEnd(b, dibSize, offBits); ok && end <= len(b) {
		return end, true
	}
	return offBits, true
}

func bmpPixelEnd(b []byte, dibSize uint32, offBits int) (int, bool) {
	var w, h, bpp, comp, sizeImage int64
	if dibSize == 12 {
		w = int64(binary.LittleEndian.Uint16(b[18:20]))
		h = int64(binary.LittleEndian.Uint16(b[20:22]))
		bpp = int64(binary.LittleEndian.Uint16(b[24:26]))
	} else {
		ws := binary.LittleEndian.Uint32(b[18:22])
		hs := binary.LittleEndian.Uint32(b[22:26])
		if ws == 0 || ws >= 0x80000000 || hs == 0 {
			return 0, false
		}
		w = int64(ws)
		if hs >= 0x80000000 {
			h = int64(^hs) + 1
		} else {
			h = int64(hs)
		}
		bpp = int64(binary.LittleEndian.Uint16(b[28:30]))
		comp = int64(binary.LittleEndian.Uint32(b[30:34]))
		sizeImage = int64(binary.LittleEndian.Uint32(b[34:38]))
	}
	maxRem := int64(len(b) - offBits)
	if comp == 0 || comp == 3 {
		if w == 0 || h == 0 || bpp == 0 || bpp > 64 {
			return 0, false
		}
		rowStride := ((w*bpp + 31) / 32) * 4
		if rowStride > maxRem/h {
			return 0, false
		}
		return i64ToInt(int64(offBits) + rowStride*h)
	}
	if sizeImage > 0 && sizeImage <= maxRem {
		return i64ToInt(int64(offBits) + sizeImage)
	}
	return 0, false
}

// findTS returns the smallest offset >= start from which at least minTSPackets whole
// MPEG-TS packets run without a break to the end of b, or -1 if none exists.
func findTS(b []byte, start int) int {
	if start > len(b)-minTSPackets*tsPacketSize {
		return -1
	}
	best := -1
	for last := len(b) - tsPacketSize; last > len(b)-2*tsPacketSize; last-- {
		if !isTSPacket(b[last:]) {
			continue
		}
		p := last
		for p-tsPacketSize >= start && isTSPacket(b[p-tsPacketSize:]) {
			p -= tsPacketSize
		}
		if (last-p)/tsPacketSize+1 < minTSPackets {
			continue
		}
		if p == start {
			return start
		}
		if best == -1 || p < best {
			best = p
		}
	}
	return best
}

// isTSPacket reports whether p starts a valid MPEG-TS packet header (ISO/IEC 13818-1):
// sync byte 0x47, transport_error_indicator clear, and non-reserved adaptation_field_control.
func isTSPacket(p []byte) bool {
	return p[0] == tsSyncByte && p[1]&0x80 == 0 && p[3]&0x30 != 0
}
