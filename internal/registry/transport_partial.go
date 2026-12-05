package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"cpx/internal/platform"
)

const (
	fetchCheckpointBytes = 4 << 20
	maxFetchPartialMeta  = 8 << 10
)

// The sidecar identifies the representation without storing signed URLs or
// header credentials. Size is the prefix synced before publishing the sidecar.
type fetchPartial struct {
	Candidate string `json:"candidate"`
	Resource  string `json:"resource"`
	ETag      string `json:"etag"`
	Size      int64  `json:"size"`
	Total     int64  `json:"total"`
}

func fetchResourceDigest(u *url.URL) string {
	return digestBytes([]byte(u.String()))
}

func loadFetchPartial(path, candidate string, limit int64) fetchPartial {
	if path == "" {
		return fetchPartial{}
	}
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return fetchPartial{}
	}
	meta, err := openRegular(dir, filepath.Base(path)+".json")
	if err != nil {
		return fetchPartial{}
	}
	defer meta.Close()
	data, err := readFetchLimit(meta, maxFetchPartialMeta)
	var part fetchPartial
	if err != nil || json.Unmarshal(data, &part) != nil ||
		part.Candidate != digestBytes([]byte(candidate)) || !validDigest(part.Resource) ||
		!part.resumable() || part.Size <= 0 || part.Size >= part.Total || part.Total > limit {
		return fetchPartial{}
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < part.Size || info.Size() > limit {
		return fetchPartial{}
	}
	return part
}

func (p fetchPartial) resumable() bool {
	return p.Total > 0 && validFetchETag(p.ETag) && !strings.HasPrefix(p.ETag, "W/")
}

func (p fetchPartial) setRange(req *http.Request) {
	if p.Size > 0 && fetchResourceDigest(req.URL) == p.Resource {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(p.Size, 10)+"-")
		req.Header.Set("If-Range", p.ETag)
	}
}

func removeFetchPartial(path string) error {
	if path == "" {
		return nil
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !dir.IsDir() {
		return fmt.Errorf("partial download requires a regular directory")
	}
	return errors.Join(removeFetchFile(path+".json"), removeFetchFile(path))
}

func removeFetchFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type fetchFile struct {
	file       *os.File
	hash       hash.Hash
	partial    fetchPartial
	persistent bool
	keep       bool
	saved      int64
	writeErr   error
}

func openFetchFile(ctx context.Context, destination, path string, record fetchPartial) (*fetchFile, error) {
	persistent := path != "" && record.resumable()
	output := &fetchFile{hash: sha256.New(), partial: record, persistent: persistent}
	var err error
	switch {
	case record.Size > 0:
		if !persistent {
			return nil, fmt.Errorf("missing saved partial download")
		}
		output.file, err = openFetchPrefix(ctx, path, record.Size, output.hash)
		output.saved = record.Size
	case persistent:
		err = prepareFetchPartialDirectory(filepath.Dir(path))
		if err == nil {
			err = removeFetchPartial(path)
		}
		if err == nil {
			output.file, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		}
	default:
		err = removeFetchPartial(path)
		if err == nil {
			output.file, err = os.CreateTemp(filepath.Dir(destination), ".download-*")
		}
	}
	if err != nil {
		return nil, err
	}
	return output, nil
}

func prepareFetchPartialDirectory(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("partial download requires a regular directory")
	}
	return nil
}

func openFetchPrefix(ctx context.Context, path string, size int64, digest io.Writer) (*os.File, error) {
	expected, err := os.Lstat(path)
	if err != nil || !expected.Mode().IsRegular() || expected.Size() < size {
		return nil, fmt.Errorf("saved download prefix is unavailable")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if actual, err := file.Stat(); err != nil || !os.SameFile(expected, actual) {
		file.Close()
		return nil, fmt.Errorf("saved download prefix changed before opening")
	}
	// The prefix may have unsynced bytes from a previous interrupted writer.
	// Rehash exactly the committed portion and overwrite the excess tail.
	_, err = io.CopyN(digest, contextReader{ctx: ctx, r: file}, size)
	if err == nil {
		err = file.Truncate(size)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

type fetchWriter struct {
	file     *fetchFile
	progress func(int64, bool)
}

func (f *fetchFile) writer(progress func(int64, bool)) io.Writer {
	return fetchWriter{file: f, progress: progress}
}

func (w fetchWriter) Write(data []byte) (int, error) {
	f := w.file
	written, err := f.file.Write(data)
	f.hash.Write(data[:written])
	f.partial.Size += int64(written)
	if err == nil && (f.saved == 0 || f.partial.Size-f.saved >= fetchCheckpointBytes) {
		err = f.checkpoint()
	}
	if err != nil {
		f.writeErr = err
	}
	w.progress(f.partial.Size, false)
	return written, err
}

func (f *fetchFile) checkpoint() error {
	if !f.persistent || f.partial.Size <= f.saved || f.partial.Size >= f.partial.Total {
		return nil
	}
	if err := f.file.Sync(); err != nil {
		return err
	}
	data, err := json.Marshal(f.partial)
	if err != nil {
		return err
	}
	if err := platform.WriteFile(f.file.Name()+".json", data, 0o600); err != nil {
		return err
	}
	f.saved = f.partial.Size
	return nil
}

func (f *fetchFile) keepPartial() error {
	if err := f.checkpoint(); err != nil {
		return err
	}
	f.keep = f.persistent && f.saved > 0 && f.partial.Size < f.partial.Total
	return nil
}

func (f *fetchFile) digest() string {
	return hex.EncodeToString(f.hash.Sum(nil))
}

func (f *fetchFile) finish(destination string) error {
	if err := f.file.Sync(); err != nil {
		return err
	}
	if err := f.file.Close(); err != nil {
		return err
	}
	if f.persistent {
		if err := removeFetchFile(f.file.Name() + ".json"); err != nil {
			return err
		}
	}
	published, err := platform.PublishNewFile(f.file.Name(), destination)
	if err != nil && published {
		err = errors.Join(err, removeFetchFile(destination))
	}
	return err
}

func (f *fetchFile) close() {
	f.file.Close()
	if !f.keep {
		if f.persistent {
			removeFetchPartial(f.file.Name())
		} else {
			removeFetchFile(f.file.Name())
		}
	}
}
