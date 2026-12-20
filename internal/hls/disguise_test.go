package hls

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"math/rand/v2"
	"slices"
	"testing"
)

func tsPackets(n int, fill byte) []byte {
	var b []byte
	for range n {
		b = append(b, 0x47, 0x00, 0x00, 0x10)
		b = append(b, bytes.Repeat([]byte{fill}, tsPacketSize-4)...)
	}
	return b
}

func pngChunk(typ string, data []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.WriteString(typ)
	b.Write(data)
	b.Write([]byte{0, 0, 0, 0})
	return b.Bytes()
}

func TestStripImagePrefixMinPacketsAndRemainder(t *testing.T) {
	img := bmp1x1()

	for _, n := range []int{1, 2} {
		in := slices.Concat(img, tsPackets(n, 0x11))
		if got := stripImagePrefix(in); !bytes.Equal(got, in) {
			t.Errorf("%d packets: got %d bytes, want %d bytes unchanged", n, len(got), len(in))
		}
	}

	ts3 := tsPackets(3, 0x22)
	if got := stripImagePrefix(slices.Concat(img, ts3)); !bytes.Equal(got, ts3) {
		t.Errorf("3 packets: got %d bytes, want %d TS bytes", len(got), len(ts3))
	}

	tsWithTail := slices.Concat(ts3, []byte("trailing1234"))
	if got := stripImagePrefix(slices.Concat(img, tsWithTail)); !bytes.Equal(got, tsWithTail) {
		t.Errorf("3 packets + remainder: got %d bytes, want %d bytes", len(got), len(tsWithTail))
	}
}

func TestStripImagePrefixBMPVariants(t *testing.T) {
	ts := tsPackets(4, 0x33)

	// BITMAPCOREHEADER (dibSize=12), 1x1 24-bit (row stride 4 bytes).
	core := make([]byte, 30)
	copy(core, "BM")
	binary.LittleEndian.PutUint32(core[2:], 30)
	binary.LittleEndian.PutUint32(core[10:], 26)
	binary.LittleEndian.PutUint32(core[14:], 12)
	binary.LittleEndian.PutUint16(core[18:], 1)
	binary.LittleEndian.PutUint16(core[20:], 1)
	binary.LittleEndian.PutUint16(core[22:], 1)
	binary.LittleEndian.PutUint16(core[24:], 24)

	// Top-down BMP (negative height) whose bfSize covers image + TS.
	topDown := bmp24(16, 16, 0x47)
	negH := int32(-16)
	binary.LittleEndian.PutUint32(topDown[22:], uint32(negH))
	topDownWithTS := slices.Concat(topDown, ts)
	binary.LittleEndian.PutUint32(topDownWithTS[2:], uint32(len(topDownWithTS)))

	// Valid header with zero bfSize and zero dimensions falls back to offBits scan.
	minimalBMP := make([]byte, 54)
	copy(minimalBMP, "BM")
	binary.LittleEndian.PutUint32(minimalBMP[10:], 54)
	binary.LittleEndian.PutUint32(minimalBMP[14:], 40)
	binary.LittleEndian.PutUint16(minimalBMP[26:], 1)

	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"core header", slices.Concat(core, ts)},
		{"top-down with total bfSize", topDownWithTS},
		{"minimal header fallback", slices.Concat(minimalBMP, ts)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripImagePrefix(tc.in); !bytes.Equal(got, ts) {
				t.Fatalf("got %d bytes, want %d TS bytes", len(got), len(ts))
			}
		})
	}

	// Non-BMP headers starting with "BM" must never be stripped.
	badReserved := slices.Clone(bmp1x1())
	badReserved[6] = 1
	badDIB := slices.Clone(bmp1x1())
	binary.LittleEndian.PutUint32(badDIB[14:], 99)
	badPlanes := slices.Clone(bmp1x1())
	binary.LittleEndian.PutUint16(badPlanes[26:], 2)
	badOffBitsSmall := slices.Clone(bmp1x1())
	binary.LittleEndian.PutUint32(badOffBitsSmall[10:], 20)
	badOffBitsHuge := slices.Clone(bmp1x1())
	binary.LittleEndian.PutUint32(badOffBitsHuge[10:], 0x100000)

	for _, tc := range []struct {
		name   string
		prefix []byte
	}{
		{"bare BM", []byte("BM")},
		{"non-zero reserved", badReserved},
		{"unknown DIB size", badDIB},
		{"planes != 1", badPlanes},
		{"offBits inside header", badOffBitsSmall},
		{"offBits past EOF", badOffBitsHuge},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			in := slices.Concat(tc.prefix, ts)
			if got := stripImagePrefix(in); !bytes.Equal(got, in) {
				t.Fatalf("got %d bytes, want %d bytes unchanged", len(got), len(in))
			}
		})
	}
}

func TestStripImagePrefixPNGJPEGAndGIFEdgeCases(t *testing.T) {
	ts := tsPackets(4, 0x44)

	// PNG containing a decoy IEND and decoy TS packets inside a tEXt chunk.
	decoyPNG := slices.Concat(
		pngSig,
		pngChunk("IHDR", make([]byte, 13)),
		pngChunk("tEXt", slices.Concat([]byte("IEND\xae\x42\x60\x82"), ts)),
		pngChunk("IEND", nil),
	)

	// JPEG with APP1 embedding a decoy thumbnail (FF D8 ... FF D9) and decoy TS,
	// plus a restart marker, byte stuffing (FF 00), and padded EOI (FF FF D9).
	app1Payload := slices.Concat([]byte{0xff, 0xd8, 0xff, 0xd9}, ts)
	app1 := make([]byte, 4+len(app1Payload))
	app1[0], app1[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(app1[2:], uint16(len(app1Payload)+2))
	copy(app1[4:], app1Payload)
	decoyJPEG := slices.Concat(
		[]byte{0xff, 0xd8},
		app1,
		[]byte{0xff, 0xda, 0x00, 0x04, 0x00, 0x00}, // SOS header (len=4)
		[]byte{0x12, 0xff, 0x00, 0x34, 0xff, 0xd0, 0x56, 0xff, 0xff, 0xd9},
	)

	// Multi-frame GIF89a with graphic control extension and local color table.
	var animGIF bytes.Buffer
	pal := color.Palette{color.Black, color.White}
	f0 := image.NewPaletted(image.Rect(0, 0, 2, 2), pal)
	f1 := image.NewPaletted(image.Rect(0, 0, 2, 2), pal)
	if err := gif.EncodeAll(&animGIF, &gif.GIF{
		Image: []*image.Paletted{f0, f1},
		Delay: []int{10, 10},
	}); err != nil {
		t.Fatal(err)
	}

	// Truncated GIF header followed directly by TS that contains 0x3b near the start.
	tsWithTrailerByte := slices.Clone(ts)
	tsWithTrailerByte[7] = 0x3b

	for _, tc := range []struct {
		name string
		in   []byte
		want []byte
	}{
		{"png with decoy chunks", slices.Concat(decoyPNG, ts), ts},
		{"jpeg with exif thumbnail and stuffed scan", slices.Concat(decoyJPEG, ts), ts},
		{"animated gif89a", slices.Concat(animGIF.Bytes(), ts), ts},
		{"truncated gif with 0x3b in ts", slices.Concat([]byte("GIF89a"), tsWithTrailerByte), tsWithTrailerByte},
		{"truncated jpeg header", slices.Concat([]byte{0xff, 0xd8, 0xff, 0xe0}, ts), ts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripImagePrefix(tc.in); !bytes.Equal(got, tc.want) {
				t.Fatalf("got %d bytes, want %d bytes", len(got), len(tc.want))
			}
		})
	}

	// Complete decoy images alone must stay untouched.
	for name, img := range map[string][]byte{
		"decoy png alone":   decoyPNG,
		"decoy jpeg alone":  decoyJPEG,
		"anim gif alone":    animGIF.Bytes(),
		"bad jpeg 4th byte": slices.Concat([]byte{0xff, 0xd8, 0xff, 0x00}, ts),
		"tei set in ts":     slices.Concat(bmp1x1(), bytes.Repeat(append([]byte{0x47, 0x80, 0x00, 0x10}, make([]byte, tsPacketSize-4)...), 4)),
		"afc zero in ts":    slices.Concat(bmp1x1(), bytes.Repeat(append([]byte{0x47, 0x00, 0x00, 0x00}, make([]byte, tsPacketSize-4)...), 4)),
	} {
		t.Run(name, func(t *testing.T) {
			if got := stripImagePrefix(img); !bytes.Equal(got, img) {
				t.Fatalf("got %d bytes, want %d bytes unchanged", len(got), len(img))
			}
		})
	}
}

func TestStripImagePrefixNoFalsePositivesOnRandomNonTSAndLargeBMP(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	images := tinyImages(t)
	fmts := [][]byte{images["bmp"], images["png"], images["jpeg"], images["gif"]}

	// 1000 segments of image + 4KB random non-TS data must all stay untouched.
	payload := make([]byte, 4096)
	for i := range 1000 {
		for j := range payload {
			payload[j] = byte(rng.Uint32())
		}
		in := slices.Concat(fmts[i%len(fmts)], payload)
		if got := stripImagePrefix(in); !bytes.Equal(got, in) {
			t.Fatalf("trial %d: non-TS segment truncated from %d to %d bytes", i, len(in), len(got))
		}
	}

	// Large (~120KB) BMP with random pixels + TS must strip exactly the BMP.
	largeBMP := bmp24(200, 200, 0)
	for j := 54; j < len(largeBMP); j++ {
		largeBMP[j] = byte(rng.Uint32())
	}
	// Plant an explicit 3-packet valid TS sequence inside the BMP pixel data.
	copy(largeBMP[1000:], tsPackets(3, 0x77))
	ts := tsPackets(4, 0x55)
	if got := stripImagePrefix(slices.Concat(largeBMP, ts)); !bytes.Equal(got, ts) {
		t.Fatalf("large BMP + TS: got %d bytes, want %d TS bytes", len(got), len(ts))
	}
	if got := stripImagePrefix(largeBMP); !bytes.Equal(got, largeBMP) {
		t.Fatalf("large BMP alone: got %d bytes, want %d bytes unchanged", len(got), len(largeBMP))
	}
}

func TestStripImagePrefixAdversarialNearTSIsLinear(t *testing.T) {
	// 256KB of valid TS packets with only the final packet corrupted: must not go quadratic.
	body := tsPackets(1400, 0x11)
	body[len(body)-tsPacketSize] = 0x00
	in := slices.Concat(pngSig, body)
	if got := stripImagePrefix(in); !bytes.Equal(got, in) {
		t.Fatalf("got %d bytes, want %d bytes unchanged", len(got), len(in))
	}
}

func FuzzStripImagePrefix(f *testing.F) {
	ts := tsPackets(3, 0x11)
	f.Add(slices.Concat(bmp1x1(), ts))
	f.Add(slices.Concat(pngSig, ts))
	f.Add(slices.Concat([]byte("GIF89a"), ts))
	f.Add(slices.Concat([]byte{0xff, 0xd8, 0xff, 0xe0}, ts))
	f.Add([]byte("BM"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		got := stripImagePrefix(data)
		if len(got) > len(data) || !bytes.HasSuffix(data, got) {
			t.Fatalf("output (%d bytes) is not a suffix of input (%d bytes)", len(got), len(data))
		}
		if len(got) < len(data) && len(got) < minTSPackets*tsPacketSize {
			t.Fatalf("stripped output has only %d bytes (< %d)", len(got), minTSPackets*tsPacketSize)
		}
	})
}
