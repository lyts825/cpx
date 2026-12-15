package toolchain

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"cpx/internal/platform"
)

//go:embed wasi.json
var wasiSpec []byte

//go:embed wasi-licenses
var wasiLicenses embed.FS

type wasiArchive struct {
	Tools        map[string]string
	Filename     string
	Size         int64
	SHA256       string
	Index        string `json:"index_sha256"`
	Count        int
	ThreadsIndex string `json:"threads_index_sha256"`
	ThreadsCount int    `json:"threads_count"`
}
type wasiRelease struct {
	Version, Target string
	Compiler        string `json:"compiler_target"`
	Include         []string
	ThreadsInclude  []string `json:"threads_include"`
	Licenses        map[string]struct{ SHA256, URL string }
	Hosts           map[string]wasiArchive
}

func wasiPackage(target string) (wasiRelease, wasiArchive) {
	var spec wasiRelease
	if err := json.Unmarshal(wasiSpec, &spec); err != nil {
		return spec, wasiArchive{}
	}
	pin := spec.Hosts[runtime.GOOS+"-"+runtime.GOARCH]
	// Never mix the thread-enabled sysroot and the original libraries. Keeping
	// the original index also preserves already installed single-thread SDKs.
	if target == platform.WASIThreadsTarget {
		spec.Target, spec.Compiler = target, target
		spec.Include = spec.ThreadsInclude
		pin.Index, pin.Count = pin.ThreadsIndex, pin.ThreadsCount
	}
	return spec, pin
}

func DigestForTarget(target string) string {
	if platform.IsWASI(target) {
		_, pin := wasiPackage(target)
		return pin.Index
	}
	if target == platform.MSVCTarget {
		return ""
	}
	return distributionFor(target).digest
}

func (pin wasiArchive) read(ctx context.Context, version, target string, download bool) (*os.File, bool, error) {
	source := os.Getenv("CPX_WASI_SDK")
	explicit := source != ""
	if !explicit {
		exe, err := os.Executable()
		if err != nil {
			return nil, false, err
		}
		source = filepath.Join(filepath.Dir(exe), pin.Filename)
	}
	var in io.ReadCloser
	file, err := os.Open(source)
	switch {
	case err == nil:
		in = file
	case explicit || !download || !errors.Is(err, os.ErrNotExist):
		return nil, false, fmt.Errorf("TOOLCHAIN_MISSING: set CPX_WASI_SDK to %s or run cpx fetch --target %s: %w", pin.Filename, target, err)
	default:
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-"+version+"/"+pin.Filename, nil)
		if err != nil {
			return nil, false, err
		}
		resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, false, fmt.Errorf("TOOLCHAIN_MISSING: %s: %s", pin.Filename, resp.Status)
		}
		in = resp.Body
	}
	// Keep peak memory independent of the SDK archive size.
	var data *os.File
	if file != nil {
		data = file
	} else {
		defer in.Close()
		data, err = os.CreateTemp("", "cpx-sdk-*.tar.gz")
		if err != nil {
			return nil, false, err
		}
	}
	defer func() {
		if err != nil {
			_ = data.Close()
			if file == nil {
				_ = os.Remove(data.Name())
			}
		}
	}()
	h := sha256.New()
	var dest io.Writer = h
	if file == nil {
		dest = io.MultiWriter(data, h)
	}
	n, err := io.Copy(dest, io.LimitReader(in, pin.Size+1))
	if err != nil {
		return nil, false, err
	}
	if n != pin.Size || fmt.Sprintf("%x", h.Sum(nil)) != pin.SHA256 {
		err = fmt.Errorf("%w: archive %s differs from the pinned release", ErrUntrusted, pin.Filename)
		return nil, false, err
	}
	_, err = data.Seek(0, io.SeekStart)
	return data, file == nil, err
}

func (spec wasiRelease) selected(name string) bool {
	for _, rule := range spec.Include {
		if name == rule || strings.HasSuffix(rule, "/") && strings.HasPrefix(name, rule) {
			return true
		}
	}
	return false
}

func (spec wasiRelease) unpack(ctx context.Context, stage string, data io.Reader, pin wasiArchive) error {
	write := func(name string, r io.Reader) error {
		if !validPath(name) {
			return fmt.Errorf("%w: invalid WASI SDK path %s", ErrUntrusted, name)
		}
		dest := filepath.Join(stage, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		mode := fs.FileMode(0644)
		if strings.HasPrefix(name, "bin/") {
			mode = 0755
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, r)
		return errors.Join(err, out.Close())
	}
	for name, info := range spec.Licenses {
		body, err := wasiLicenses.ReadFile("wasi-licenses/" + name)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != info.SHA256 {
			return fmt.Errorf("%w: missing or modified WASI notice %q", ErrUntrusted, name)
		}
		if err := write("licenses/"+name, bytes.NewReader(body)); err != nil {
			return err
		}
	}
	decoded, err := gzip.NewReader(data)
	if err != nil {
		return err
	}
	defer decoded.Close()
	archive := tar.NewReader(decoded)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, name, _ := strings.Cut(item.Name, "/")
		dest, tool := pin.Tools[name]
		if item.Typeflag == tar.TypeReg && (tool || spec.selected(name)) {
			if tool {
				name = dest
			}
			if err := write(name, archive); err != nil {
				return err
			}
		}
	}
}

// The index is pinned separately from the compressed archive. Enumerate all
// files to reject additional search-path inputs as well as modified headers.
func (pin wasiArchive) verify(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Hash independent files concurrently, but preserve the SDK's canonical
	// path order. The trusted file count bounds storage and keeps row
	// addresses stable while the walker dispatches work.
	type entry struct {
		name string
		info fs.FileInfo
		sum  [sha256.Size]byte
	}
	rows := make([]entry, 0, pin.Count)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := min(8, runtime.GOMAXPROCS(0), pin.Count)
	tasks := make(chan *entry, 2*workers)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			h := sha256.New()
			buffer := make([]byte, 128<<10)
			for row := range tasks {
				if ctx.Err() != nil {
					return
				}
				f, err := openRegular(root, filepath.FromSlash(row.name), row.info)
				if err != nil {
					cancel(err)
					return
				}
				h.Reset()
				stream := &boundedStream{ctx: ctx, source: f, limit: row.info.Size()}
				n, err := io.CopyBuffer(h, stream, buffer)
				if err = errors.Join(err, f.Close()); err != nil {
					cancel(err)
					return
				}
				if n != row.info.Size() {
					cancel(fmt.Errorf("%w: changed SDK file %s", ErrUntrusted, row.name))
					return
				}
				h.Sum(row.sum[:0])
			}
		})
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == readyName || name == leaseName {
			return nil
		}
		if !d.Type().IsRegular() || !validPath(name) || len(rows) >= pin.Count {
			return fmt.Errorf("%w: unrecognized SDK file %s", ErrUntrusted, name)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rows = append(rows, entry{name: name, info: info})
		select {
		case tasks <- &rows[len(rows)-1]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		cancel(err)
	}
	close(tasks)
	group.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	slices.SortFunc(rows, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	hash := sha256.New()
	for _, row := range rows {
		fmt.Fprintf(hash, "%x  %s\n", row.sum, row.name)
	}
	if actual := fmt.Sprintf("%x", hash.Sum(nil)); len(rows) != pin.Count || actual != pin.Index {
		return fmt.Errorf("%w: WASI SDK %s (%d files) does not match %s", ErrUntrusted, actual, len(rows), pin.Index)
	}
	return nil
}

func installWASI(ctx context.Context, root string, spec wasiRelease, pin wasiArchive, download bool, progress func(InstallEvent)) error {
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: incomplete WASI SDK %s", ErrUntrusted, root)
	}
	return replaceWASI(ctx, root, spec, pin, download, false, progress)
}

func replaceWASI(ctx context.Context, root string, spec wasiRelease, pin wasiArchive, download, hasDest bool, progress func(InstallEvent)) error {
	start := time.Now()
	if progress != nil {
		progress(InstallEvent{Target: spec.Target, Flavor: "wasi-sdk", External: true, Total: pin.Count})
	}
	data, temporary, err := pin.read(ctx, spec.Version, spec.Target, download)
	if err != nil {
		return err
	}
	defer func() {
		_ = data.Close()
		if temporary {
			_ = os.Remove(data.Name())
		}
	}()
	stage, err := os.MkdirTemp(filepath.Dir(root), ".wasi-")
	if err != nil {
		return err
	}
	defer platform.RemoveAll(stage)
	if err := spec.unpack(ctx, stage, data, pin); err != nil {
		return err
	}
	if err := pin.verify(ctx, stage); err != nil {
		return err
	}
	for _, name := range []string{leaseName, readyName} {
		if err := platform.WriteFile(filepath.Join(stage, name), []byte(pin.Index+"\n"), 0600); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := platform.PublishDirectory(stage, root, root+".previous", hasDest); err != nil {
		return err
	}
	if progress != nil {
		progress(InstallEvent{Target: spec.Target, Flavor: "wasi-sdk", External: true, Files: pin.Count, Total: pin.Count, Done: true, Duration: time.Since(start)})
	}
	return nil
}

// OpenWASI permits network access only during an explicit online fetch.
func OpenWASI(ctx context.Context, cache, target string, download bool, progress func(InstallEvent)) (*Tools, error) {
	spec, pin := wasiPackage(target)
	if !validDigest(pin.Index) || !platform.IsWASI(target) || spec.Target != target || cache == "" || len(spec.Licenses) == 0 {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: WASI SDK on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	root, err := filepath.Abs(filepath.Join(cache, "toolchains", pin.Index))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return nil, err
	}
	for {
		release, err := platform.LeaseFile(ctx, root+".lock", platform.SharedLease)
		if err != nil {
			return nil, err
		}
		if published(root, pin.Index) {
			if err := pin.verify(ctx, root); err != nil {
				return nil, errors.Join(err, release())
			}
			now := time.Now()
			_ = os.Chtimes(filepath.Join(root, readyName), now, now)
			suffix := ""
			if runtime.GOOS == "windows" {
				suffix = ".exe"
			}
			bin := func(name string) string { return filepath.Join(root, "bin", name+suffix) }
			var licenses []string
			for _, name := range slices.Sorted(maps.Keys(spec.Licenses)) {
				licenses = append(licenses, filepath.Join(root, "licenses", filepath.FromSlash(name)))
			}
			driver := []string{"--target=" + spec.Compiler, "--sysroot=" + filepath.Join(root, "share", "wasi-sysroot"), "-resource-dir=" + filepath.Join(root, "lib", "clang", "23"), "-no-canonical-prefixes", "-fintegrated-cc1"}
			if target == platform.WASIThreadsTarget {
				driver = append(driver, "-pthread")
			}
			return &Tools{Root: root, ID: pin.Index, Target: spec.Target, Flavor: "wasi-sdk", Version: spec.Version, CompilerTarget: spec.Compiler,
				CC: bin("clang"), CXX: bin("clang"), AR: bin("llvm-ar"), Linker: bin("wasm-ld"), CCArgs: driver, LicenseFiles: licenses,
				CXXArgs: append([]string{"--driver-mode=g++", "-fno-exceptions", "-fno-rtti"}, driver...), release: release}, nil
		}
		if err := release(); err != nil {
			return nil, err
		}
		write, ok, err := platform.TryLeaseFile(root+".lock", platform.ExclusiveLease)
		if err != nil {
			return nil, err
		}
		if !ok {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(30 * time.Millisecond):
			}
			continue
		}
		if !published(root, pin.Index) {
			err = installWASI(ctx, root, spec, pin, download, progress)
		}
		if err := errors.Join(err, write()); err != nil {
			return nil, err
		}
	}
}
