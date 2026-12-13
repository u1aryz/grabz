package hls

import (
	"fmt"
	"io"
	"net/http"
)

// maxPlaylistSize bounds a playlist body.
const maxPlaylistSize = 64 << 20

func readAll(resp *http.Response) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistSize+1))
	if err == nil && len(b) > maxPlaylistSize {
		err = fmt.Errorf("playlist larger than %d bytes", maxPlaylistSize)
	}
	return b, err
}
