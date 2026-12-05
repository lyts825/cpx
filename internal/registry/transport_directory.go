package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ObjectTransport stages a bounded registry object for its caller. The
// caller holds the publication lease and verifies the object's logical
// identity before publishing it to other processes.
type ObjectTransport interface {
	Fetch(context.Context, FetchRequest, string) (FetchResult, error)
}

// ZIP imports use the same adapter after importMirrorZIP verifies their
// member inventory. Locations are relative to the selected mirror root.
type directoryTransport struct{ root string }

func (d directoryTransport) Fetch(ctx context.Context, req FetchRequest, destination string) (FetchResult, error) {
	if err := validateFetchRequest(req, destination); err != nil {
		return FetchResult{}, err
	}
	for _, relative := range req.URLs {
		if err := ctx.Err(); err != nil {
			return FetchResult{}, err
		}
		if !portablePath(filepath.ToSlash(relative)) {
			return FetchResult{}, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid registry object path %q", relative)
		}
		source, err := openRegular(d.root, filepath.FromSlash(relative))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return FetchResult{}, fmt.Errorf("ARTIFACT_UNTRUSTED: read registry object %s: %w", relative, err)
		}
		defer source.Close()
		return copyDirectoryObject(ctx, source, req, destination)
	}
	return FetchResult{}, ErrDownloadNotFound
}

func copyDirectoryObject(ctx context.Context, source *os.File, req FetchRequest, destination string) (result FetchResult, err error) {
	info, err := source.Stat()
	if err != nil {
		return result, err
	}
	if info.Size() > req.MaxBytes || info.Size() == 0 && !req.AllowEmpty {
		return result, fmt.Errorf("ARTIFACT_UNTRUSTED: registry object length %d is outside the allowed range", info.Size())
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil || result.NotModified {
			err = errors.Join(err, os.Remove(destination))
		}
	}()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(contextReader{ctx, source}, info.Size()+1))
	if err != nil {
		return result, err
	}
	if size != info.Size() {
		return result, fmt.Errorf("ARTIFACT_UNTRUSTED: registry object size changed during copy")
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if req.SHA256 != "" && req.SHA256 != actual {
		return result, fmt.Errorf("ARTIFACT_UNTRUSTED: registry object SHA-256 mismatch: expected %s, got %s", req.SHA256, actual)
	}
	etag := `"` + actual + `"`
	return FetchResult{SHA256: actual, Size: size, ETag: etag, NotModified: req.IfNoneMatch == etag}, ctx.Err()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
