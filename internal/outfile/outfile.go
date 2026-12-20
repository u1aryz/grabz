// Package outfile manages the final output path and its .part temp file.
package outfile

import (
	"fmt"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// ExistsError reports an existing output file without --force.
type ExistsError struct{ Path string }

func (e *ExistsError) Error() string {
	return fmt.Sprintf("output file %q already exists (use --force to overwrite)", e.Path)
}

// DirError reports an output path that names an existing directory.
type DirError struct{ Path string }

func (e *DirError) Error() string {
	return fmt.Sprintf("output path %q is a directory", e.Path)
}

// Target is an output file written through a temp file and renamed on success.
type Target struct {
	Final string
	Part  string
	kept  bool
}

// Check returns a *DirError when final is an existing directory, or an *ExistsError
// when final exists and force is false.
func Check(final string, force bool) error {
	fi, err := os.Lstat(final)
	if err != nil {
		return nil
	}
	if fi.IsDir() {
		return &DirError{Path: final}
	}
	if !force {
		return &ExistsError{Path: final}
	}
	return nil
}

// New validates final, creates its parent directories and returns its Target.
func New(final string, force bool) (*Target, error) {
	if err := Check(final, force); err != nil {
		return nil, err
	}
	// Download directories are user-visible, so 0755 with umask applies.
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil { //nolint:gosec
		return nil, err
	}
	return &Target{Final: final, Part: final + ".part"}, nil
}

// Scratch returns a Target for an intermediate file that is never committed, such as
// the raw audio track that --remux merges into the final file. Cleanup removes it.
func Scratch(part string) *Target { return &Target{Part: part} }

// Create creates the temp file for writing. It first removes whatever is at the temp
// path, so a symlink placed there is replaced instead of followed.
func (t *Target) Create() (*os.File, error) {
	if err := os.Remove(t.Part); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return os.OpenFile(t.Part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // output path is chosen by the user
}

// Commit renames the temp file over the final path.
func (t *Target) Commit() error { return os.Rename(t.Part, t.Final) }

// Keep makes Cleanup leave the temp file in place.
func (t *Target) Keep() { t.kept = true }

// Cleanup removes the temp file unless Keep was called. It is safe to call after Commit.
func (t *Target) Cleanup() {
	if !t.kept {
		_ = os.Remove(t.Part)
	}
}

// DefaultStem returns the URL path basename without extension, or grabz-YYYYMMDD-HHMMSS
// when that is not a file name valid on every OS grabz runs on.
func DefaultStem(rawURL string, now time.Time) string {
	if u, err := url.Parse(rawURL); err == nil {
		base := path.Base(u.Path)
		stem := strings.TrimSuffix(base, path.Ext(base))
		if validNamePart(stem) && !reservedOnWindows(stem) {
			return stem
		}
	}
	return "grabz-" + now.Format("20060102-150405")
}

func validNamePart(s string) bool {
	return s != "" && s != "." && s != ".." &&
		!strings.ContainsFunc(s, invalidNameRune) &&
		!strings.HasSuffix(s, " ") && !strings.HasSuffix(s, ".")
}

func invalidNameRune(r rune) bool {
	return r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"/\|?*`, r)
}

// reservedOnWindows reports whether stem names a Windows device, such as NUL or COM1,
// which Windows reserves whatever extension or trailing spaces follow.
func reservedOnWindows(stem string) bool {
	device, _, _ := strings.Cut(strings.ToUpper(stem), ".")
	device = strings.TrimRight(device, " ")
	switch device {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(device) == 4 && (strings.HasPrefix(device, "COM") || strings.HasPrefix(device, "LPT")) &&
		device[3] >= '1' && device[3] <= '9'
}

var contentTypeExt = map[string]string{
	"video/mp4":        ".mp4",
	"video/webm":       ".webm",
	"video/x-matroska": ".mkv",
	"video/quicktime":  ".mov",
	"video/mp2t":       ".ts",
	"video/x-flv":      ".flv",
	"video/x-msvideo":  ".avi",
	"video/mpeg":       ".mpg",
	"video/ogg":        ".ogv",
	"audio/mpeg":       ".mp3",
	"audio/mp4":        ".m4a",
	"audio/aac":        ".aac",
	"audio/ogg":        ".ogg",
	"audio/webm":       ".weba",
	"audio/flac":       ".flac",
	"audio/wav":        ".wav",
}

// DirectExt returns the extension for a direct download: URL extension, then Content-Type mapping, else "".
func DirectExt(rawURL, contentType string) string {
	if u, err := url.Parse(rawURL); err == nil {
		if ext := path.Ext(u.Path); validNamePart(ext) {
			return ext
		}
	}
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return contentTypeExt[mt]
}
