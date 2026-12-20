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

// decrypt decrypts data in place with AES-128-CBC and removes PKCS#7 padding.
func decrypt(data, key []byte, iv [16]byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("encrypted data length %d is not a multiple of %d", len(data), aes.BlockSize)
	}
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(data, data)
	pad := int(data[len(data)-1])
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(data[len(data)-pad:], bytes.Repeat(data[len(data)-1:], pad)) {
		return nil, errors.New("invalid PKCS#7 padding (wrong key?)")
	}
	return data[:len(data)-pad], nil
}

const defaultMaxCachedKeys = 64

// keyCache fetches each key URI once and bounds its map size for long-running live
// streams that rotate key URIs.
type keyCache struct {
	c     *httpx.Client
	mu    sync.Mutex
	m     map[string]*keyEntry
	order []string
	max   int
}

type keyEntry struct {
	once sync.Once
	key  []byte
	err  error
}

func newKeyCache(c *httpx.Client) *keyCache {
	return &keyCache{c: c, m: map[string]*keyEntry{}, max: defaultMaxCachedKeys}
}

func (kc *keyCache) get(ctx context.Context, url string) ([]byte, error) {
	kc.mu.Lock()
	e, ok := kc.m[url]
	if !ok {
		if kc.max > 0 && len(kc.order) >= kc.max {
			delete(kc.m, kc.order[0])
			copy(kc.order, kc.order[1:])
			kc.order[len(kc.order)-1] = ""
			kc.order = kc.order[:len(kc.order)-1]
		}
		e = &keyEntry{}
		kc.m[url] = e
		kc.order = append(kc.order, url)
	}
	kc.mu.Unlock()
	e.once.Do(func() {
		e.err = kc.c.Fetch(ctx, url, nil, func(resp *http.Response) error {
			b, err := io.ReadAll(io.LimitReader(resp.Body, aes.BlockSize+1))
			if err != nil {
				return err
			}
			if len(b) == 0 {
				return httpx.Retryable(errors.New("empty key response body"))
			}
			e.key = b
			return nil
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
