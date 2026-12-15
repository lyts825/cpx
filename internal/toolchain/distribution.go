package toolchain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"cpx/internal/platform"
)

var crossBundleSHA256, crossIndexSHA256, crossTreeSHA256 string
var crossRelease distribution

// Distribution identities are linked into the executable, never supplied
// by a project, mirror, local sidecar or untrusted cache entry.
type distribution struct {
	archive, index, tree            string
	digest, indexDigest, treeDigest string
}

func distributionFor(target string) distribution {
	if IsCross(target) {
		return crossRelease
	}
	return distribution{embeddedBundle, embeddedIndex, embeddedTree, bundleSHA256, indexSHA256, treeSHA256}
}

// IsCross distinguishes the two foreign native targets from WASI and MSVC.
func IsCross(target string) bool {
	return target != HostTarget() && (target == platform.WindowsTarget || target == platform.LinuxTarget)
}

func SupportsCross(target string) bool {
	return IsCross(target) && validDigest(crossRelease.digest)
}

func archiveName(target string) string {
	name := "cpx-toolchain-" + runtime.GOOS + "-" + runtime.GOARCH
	if IsCross(target) {
		name += "-cross"
	}
	return name + ".tar.zst"
}

// Source selects where to obtain a missing, release-pinned archive.
// Network access always requires an explicit fetch. The destination is
// installed under the same lease and checks as the offline executable.
type Source struct {
	Location string
	Fetch    bool
}

func (s Source) open(ctx context.Context, target string, size int64) (io.ReadCloser, error) {
	name := archiveName(target)
	location := cmp.Or(s.Location, os.Getenv("CPX_TOOLCHAIN_SOURCE"))
	if location == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		location = filepath.Dir(exe)
	}
	if strings.Contains(location, "://") {
		if !s.Fetch {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires cpx compiler prepare --target %s --fetch", name, target)
		}
		base, err := url.Parse(location)
		if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
			return nil, errors.New("CONFIG_INVALID: use an HTTPS toolchain base URL without credentials, query or fragment")
		}
		endpoint := base.JoinPath(name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept-Encoding", "identity")
		client := http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" || r.URL.User != nil || len(via) >= 5 {
				return errors.New("invalid toolchain redirect")
			}
			return nil
		}}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("DOWNLOAD_FAILED: %w", err)
		}
		if resp.StatusCode != http.StatusOK || resp.ContentLength >= 0 && resp.ContentLength != size {
			resp.Body.Close()
			return nil, fmt.Errorf("DOWNLOAD_FAILED: %s returned %s (%d bytes, expected %d)", name, resp.Status, resp.ContentLength, size)
		}
		return resp.Body, nil
	}
	if info, err := os.Stat(location); err == nil && info.IsDir() {
		location = filepath.Join(location, name)
	}
	info, err := os.Stat(location)
	if err != nil {
		return nil, fmt.Errorf("TOOLCHAIN_MISSING: %s. Use cpx compiler prepare --target %s --source <directory> or --source <https-url> --fetch: %w", name, target, err)
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, fmt.Errorf("%w: expected a %d-byte toolchain archive at %s", ErrUntrusted, size, location)
	}
	return os.Open(location)
}

func (m *index) payload(ctx context.Context) (string, error) {
	if m.release.archive != "" && m.source.Location == "" {
		return m.release.archive, nil
	}
	if m.ArchiveSize <= 0 || m.ArchiveSize > maxBundleSize {
		return "", fmt.Errorf("%w: invalid expected archive size", ErrUntrusted)
	}
	source, err := m.source.open(ctx, m.Target, m.ArchiveSize)
	if err != nil {
		return "", err
	}
	defer source.Close()
	var data strings.Builder
	data.Grow(int(m.ArchiveSize))
	r := io.LimitReader(source, m.ArchiveSize+1)
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		data.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if int64(data.Len()) != m.ArchiveSize {
		return "", fmt.Errorf("%w: incorrect toolchain archive length", ErrUntrusted)
	}
	return data.String(), nil
}
