package hls

import "bytes"

const tsPacketSize, tsSyncByte = 188, 0x47

// imageSignatures are the magic numbers of images that hosts put in front of a TS segment
// to serve it as an image.
var imageSignatures = [][]byte{
	[]byte("\x89PNG\r\n\x1a\n"), []byte("\xff\xd8\xff"), // PNG, JPEG
	[]byte("GIF87a"), []byte("GIF89a"), []byte("BM"),
}

// stripImagePrefix drops an image that disguises a TS segment. When b starts with an image
// signature, it returns b from the first offset after the signature where TS packets start.
// Otherwise, or when no such offset exists, it returns b unchanged. Players such as hls.js
// play these segments by resyncing on the TS sync byte.
func stripImagePrefix(b []byte) []byte {
	for _, sig := range imageSignatures {
		if !bytes.HasPrefix(b, sig) {
			continue
		}
		for off := len(sig); off < len(b); off++ {
			if tsAt(b, off) {
				return b[off:]
			}
		}
		break
	}
	return b
}

// tsAt reports whether TS packets start at b[off]: at least one whole packet remains, and
// the sync byte begins each of the first min(3, whole packets remaining) packets.
func tsAt(b []byte, off int) bool {
	n := min(3, (len(b)-off)/tsPacketSize)
	for i := range n {
		if b[off+i*tsPacketSize] != tsSyncByte {
			return false
		}
	}
	return n > 0
}
