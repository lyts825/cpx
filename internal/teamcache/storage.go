package teamcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	maxRecord = 128 << 10
	maxBlob   = 512 << 20
	maxTotal  = 1 << 30
)

func validSHA(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	for _, ch := range s {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

// Only validated, locally expected SHA-256 values can select a path.
func recordPath(key string) string  { return filepath.Join("v1", "actions", key[:2], key+".json") }
func blobPath(digest string) string { return filepath.Join("v1", "blobs", digest[:2], digest) }

var errInvalid = errors.New("unexpected shared cache content")

func (c *Client) openFile(name string, limit int64) (*os.File, error) {
	info, err := c.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errInvalid
	}
	f, err := c.root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) || opened.Size() != info.Size() {
		f.Close()
		return nil, errInvalid
	}
	return f, nil
}

func (c *Client) readRecord(key string) ([]byte, error) {
	f, err := c.openFile(recordPath(key), maxRecord)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if len(raw) > maxRecord {
		return nil, errInvalid
	}
	return raw, err
}

// Stage on the share, then publish by hard link. Readers see either a
// complete object or no object. Concurrent writers may never replace it.
func (c *Client) put(ctx context.Context, name string, write func(io.Writer) error) (bool, error) {
	if !c.Publishing() {
		return false, errors.New("CONFIG_INVALID: Team 账户只读")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	folder := filepath.Dir(name)
	if err := c.root.MkdirAll(folder, 0755); err != nil {
		return false, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false, err
	}
	temp := filepath.Join(folder, ".cpx-"+hex.EncodeToString(nonce[:]))
	f, err := c.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return false, err
	}
	defer c.root.Remove(temp)
	if err = write(f); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := c.root.Link(temp, name); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("Team 发布需要支持硬链接的共享目录: %w", err)
	}
	return true, nil
}

type cancelReader struct {
	context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// Authenticate the bytes being copied, including exact length, before the
// destination can be installed. A changed file after Stat cannot extend a read.
func copyBlob(ctx context.Context, out io.Writer, src io.Reader, object Object) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(cancelReader{ctx, src}, object.Size+1))
	if err != nil {
		return err
	}
	if n != object.Size || hex.EncodeToString(h.Sum(nil)) != object.Digest {
		return errInvalid
	}
	return ctx.Err()
}

func (c *Client) readBlob(ctx context.Context, object Object, dest io.Writer) error {
	f, err := c.openFile(blobPath(object.Digest), object.Size)
	if err != nil {
		return err
	}
	defer f.Close()
	return copyBlob(ctx, dest, f, object)
}
