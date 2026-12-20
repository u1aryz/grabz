// Package hls downloads HLS VOD streams: playlist parsing, variant selection and an ordered segment pipeline.
package hls

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Container is the segment container format of a media playlist.
type Container int

// Segment containers.
const (
	ContainerTS Container = iota
	ContainerFMP4
)

func (c Container) String() string {
	if c == ContainerFMP4 {
		return "fMP4"
	}
	return "TS"
}

// DefaultExt is the output extension used when the container is written as-is.
func (c Container) DefaultExt() string {
	if c == ContainerFMP4 {
		return ".mp4"
	}
	return ".ts"
}

var (
	tsExts        = []string{".ts", ".m2ts", ".mts"}
	fmp4Exts      = []string{".mp4", ".m4v", ".m4a", ".m4s", ".mov"}
	otherVideoExt = []string{".mkv", ".webm", ".avi", ".flv", ".mpg", ".mpeg", ".ogv", ".wmv", ".3gp"}
)

// CompatibleExt reports whether ext can hold the container's bytes without remuxing.
// Extensions that name no known media container are accepted.
func (c Container) CompatibleExt(ext string) bool {
	ext = strings.ToLower(ext)
	own := tsExts
	if c == ContainerFMP4 {
		own = fmp4Exts
	}
	if slices.Contains(own, ext) {
		return true
	}
	return !slices.Contains(tsExts, ext) && !slices.Contains(fmp4Exts, ext) && !slices.Contains(otherVideoExt, ext)
}

// ByteRange is a sub-range of a resource: Length bytes starting at Offset.
type ByteRange struct {
	Offset, Length int64
}

// Header returns the HTTP Range header value.
func (r ByteRange) Header() string {
	return fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1)
}

// Key is an AES-128 key reference. IV is nil when it derives from the media sequence number.
type Key struct {
	URL string
	IV  *[16]byte
}

// IVFor returns the explicit IV, or the big-endian media sequence number.
func (k *Key) IVFor(seq uint64) [16]byte {
	if k.IV != nil {
		return *k.IV
	}
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], seq)
	return iv
}

// Init is an fMP4 initialization section (EXT-X-MAP). Segments that share one map share the pointer.
type Init struct {
	URL   string
	Range *ByteRange
	// Key and Seq decrypt the section when the map is encrypted.
	Key *Key
	Seq uint64
}

// Segment is one downloadable media segment. GAP segments are dropped during parsing.
type Segment struct {
	URL   string
	Range *ByteRange
	Key   *Key
	Init  *Init
	Seq   uint64
}

// Media is a media playlist.
type Media struct {
	URL      string
	Segments []Segment
	// Gaps are the sequence numbers, in ascending order, of the EXT-X-GAP segments dropped
	// from Segments.
	Gaps           []uint64
	TargetDuration time.Duration
	// Live is true when the playlist has no EXT-X-ENDLIST.
	Live      bool
	Container Container
}

// Rendition is an EXT-X-MEDIA alternative rendition.
type Rendition struct {
	Type       string
	GroupID    string
	Name       string
	Language   string
	URL        string
	Default    bool
	Autoselect bool
}

// Variant is one EXT-X-STREAM-INF entry.
type Variant struct {
	URL           string
	Bandwidth     int
	Width, Height int
	Codecs        string
	FrameRate     float64
	AudioGroup    string
	// Audio holds the audio renditions of AudioGroup; an empty URL means the rendition is
	// muxed into the variant itself.
	Audio []Rendition
}

// Master is a multivariant playlist without I-frame variants.
type Master struct {
	Variants []Variant
}

// Parsed holds the result of parsing a playlist: exactly one field is set.
type Parsed struct {
	Master *Master
	Media  *Media
}

// UnsupportedError reports an input grabz cannot download, such as SAMPLE-AES.
type UnsupportedError struct{ Reason string }

func (e *UnsupportedError) Error() string { return "unsupported: " + e.Reason }
