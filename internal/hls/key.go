package hls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/u1aryz/grabz/internal/httpx"
)

// decrypt returns the AES-128-CBC plaintext of data with PKCS#7 padding removed.
func decrypt(data, key []byte, iv [16]byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("encrypted data length %d is not a multiple of %d", len(data), aes.BlockSize)
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(out, data)
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(out[len(out)-pad:], bytes.Repeat(out[len(out)-1:], pad)) {
		return nil, errors.New("invalid PKCS#7 padding (wrong key?)")
	}
	return out[:len(out)-pad], nil
}

// keyCache fetches each key URI once.
type keyCache struct {
	c  *httpx.Client
	mu sync.Mutex
	m  map[string]*keyEntry
}

type keyEntry struct {
	once sync.Once
	key  []byte
	err  error
}

func newKeyCache(c *httpx.Client) *keyCache {
	return &keyCache{c: c, m: map[string]*keyEntry{}}
}

func (kc *keyCache) get(ctx context.Context, url string) ([]byte, error) {
	kc.mu.Lock()
	e, ok := kc.m[url]
	if !ok {
		e = &keyEntry{}
		kc.m[url] = e
	}
	kc.mu.Unlock()
	e.once.Do(func() {
		e.err = kc.c.Fetch(ctx, url, nil, func(resp *http.Response) error {
			b, err := io.ReadAll(io.LimitReader(resp.Body, aes.BlockSize+1))
			e.key = b
			return err
		})
		switch {
		case e.err != nil:
		case len(e.key) > aes.BlockSize:
			e.err = fmt.Errorf("key %s is longer than %d bytes", url, aes.BlockSize)
		case len(e.key) < aes.BlockSize:
			e.err = fmt.Errorf("key %s is %d bytes, want %d", url, len(e.key), aes.BlockSize)
		}
	})
	return e.key, e.err
}
