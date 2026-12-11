package wasigen

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

const (
	fixedEpoch   = int64(1_640_995_200)
	maxFileBytes = 16 << 20
	maxTreeBytes = 32 << 20
	maxIOBytes   = 128 << 20
	maxIOActions = 1 << 18
	maxFileCount = 256
	maxFileDepth = 32
	maxFilePath  = 1024
	maxHandles   = 128
)

// runQuota is shared by the two virtual filesystems, stdout, stderr and rand.
// It is only touched by one WASI command running without Wasm threads.
type runQuota struct {
	bytes, operations, handles int
	hostWork                   uint64
	exceeded                   bool
}

func (q *runQuota) consume(size int) bool {
	if q.exceeded || size > maxIOBytes-q.bytes || q.operations >= maxIOActions {
		q.exceeded = true
		return false
	}
	q.bytes += size
	q.operations++
	return true
}

type quotaReader struct {
	reader io.Reader
	quota  *runQuota
}

func (r quotaReader) Read(p []byte) (int, error) {
	if !r.quota.consume(len(p)) {
		return 0, sys.ERANGE
	}
	return r.reader.Read(p)
}

type boundedLog struct {
	quota *runQuota
	count int
}

func (w *boundedLog) Write(p []byte) (int, error) {
	if len(p) > maxLogBytes-w.count || !w.quota.consume(len(p)) {
		w.quota.exceeded = true
		return 0, sys.ERANGE
	}
	w.count += len(p)
	return len(p), nil
}

type generatorFS struct {
	sys.UnimplementedFS

	entries  map[string]*fileEntry
	readOnly bool
	size     int
	device   uint64
	quota    *runQuota
}

type fileEntry struct {
	data     []byte
	children []string
	inode    wazerosys.Inode
	isDir    bool
	exists   bool
}

func newGeneratorFS(inputs map[string][]byte, outputs []string, quota *runQuota) (*generatorFS, *generatorFS, error) {
	if len(inputs) > maxFileCount || len(outputs) == 0 || len(outputs) > maxFileCount {
		return nil, nil, fmt.Errorf("WASI_RESOURCE_LIMIT: invalid declared file count")
	}
	newFS := func(readOnly bool, device uint64) *generatorFS {
		return &generatorFS{readOnly: readOnly, device: device, quota: quota,
			entries: map[string]*fileEntry{".": {isDir: true, exists: true}}}
	}
	in := newFS(true, 1)
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		data := inputs[name]
		if len(data) > maxFileBytes || len(data) > maxTreeBytes-in.size {
			return nil, nil, fmt.Errorf("WASI_RESOURCE_LIMIT: declared input files exceed their byte budget")
		}
		if err := in.add(name, slices.Clone(data)); err != nil {
			return nil, nil, err
		}
		in.size += len(data)
	}
	out := newFS(false, 2)
	for _, name := range outputs {
		if err := out.add(name, nil); err != nil {
			return nil, nil, err
		}
	}
	in.prepare()
	out.prepare()
	return in, out, nil
}

func filePathValid(name string) bool {
	return len(name) <= maxFilePath && fs.ValidPath(name) && strings.Count(name, "/") < maxFileDepth &&
		!strings.ContainsAny(name, "\\\x00:")
}

func (f *generatorFS) add(name string, data []byte) error {
	if name == "." || !filePathValid(name) {
		return fmt.Errorf("WASI_PATH_INVALID: invalid declared file %q", name)
	}
	if f.entries[name] != nil {
		return fmt.Errorf("WASI_PATH_INVALID: conflicting declared file %q", name)
	}
	f.entries[name] = &fileEntry{data: data, exists: f.readOnly}
	for current := path.Dir(name); current != "."; current = path.Dir(current) {
		if entry := f.entries[current]; entry != nil {
			if entry.isDir {
				break
			}
			return fmt.Errorf("WASI_PATH_INVALID: file %q conflicts with a directory", current)
		}
		f.entries[current] = &fileEntry{isDir: true, exists: true}
	}
	return nil
}

func (f *generatorFS) prepare() {
	names := slices.Sorted(maps.Keys(f.entries))
	for i, name := range names {
		f.entries[name].inode = wazerosys.Inode(i + 1)
		if name != "." {
			dir := f.entries[path.Dir(name)]
			dir.children = append(dir.children, name)
		}
	}
}

func (f *generatorFS) collect(names []string) (map[string][]byte, error) {
	result := make(map[string][]byte, len(names))
	for _, name := range names {
		entry := f.entries[name]
		if !entry.exists {
			return nil, fmt.Errorf("WASI_OUTPUT_MISSING: generator did not create %q", name)
		}
		result[name] = entry.data
	}
	return result, nil
}

func (f *generatorFS) lookup(name string) (*fileEntry, sys.Errno) {
	// The WASI preopen may pass an empty path for the root descriptor.
	if name == "" {
		name = "."
	}
	if !filePathValid(name) {
		return nil, sys.EACCES
	}
	entry := f.entries[name]
	if entry == nil {
		return nil, sys.ENOENT
	}
	return entry, 0
}

func (f *generatorFS) OpenFile(name string, flag sys.Oflag, _ fs.FileMode) (sys.File, sys.Errno) {
	entry, errno := f.lookup(name)
	if errno != 0 {
		return nil, errno
	}
	writing := flag&(sys.O_WRONLY|sys.O_RDWR) != 0
	switch {
	case f.readOnly && (writing || flag&(sys.O_CREAT|sys.O_TRUNC) != 0):
		return nil, sys.EROFS
	case !entry.exists && flag&sys.O_CREAT == 0:
		return nil, sys.ENOENT
	case entry.exists && flag&(sys.O_CREAT|sys.O_EXCL) == sys.O_CREAT|sys.O_EXCL:
		return nil, sys.EEXIST
	case entry.isDir && (writing || flag&sys.O_TRUNC != 0):
		return nil, sys.EISDIR
	case !entry.isDir && flag&sys.O_DIRECTORY != 0:
		return nil, sys.ENOTDIR
	case f.quota.handles >= maxHandles:
		f.quota.exceeded = true
		return nil, sys.EAGAIN
	}
	if flag&sys.O_TRUNC != 0 {
		f.size -= len(entry.data)
		entry.data = nil
	}
	f.quota.handles++
	entry.exists = true
	return &guestFile{fs: f, entry: entry, readable: flag&sys.O_WRONLY == 0,
		writable: writing, appendMode: flag&sys.O_APPEND != 0}, 0
}

func (f *generatorFS) Stat(name string) (wazerosys.Stat_t, sys.Errno) {
	entry, errno := f.lookup(name)
	if errno != 0 {
		return wazerosys.Stat_t{}, errno
	}
	if !entry.exists {
		return wazerosys.Stat_t{}, sys.ENOENT
	}
	return f.stat(entry), 0
}

func (f *generatorFS) Lstat(name string) (wazerosys.Stat_t, sys.Errno) { return f.Stat(name) }

func (f *generatorFS) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if f.readOnly {
		return sys.EROFS
	}
	entry, errno := f.lookup(name)
	if errno != 0 {
		return errno
	}
	if entry.exists {
		return sys.EEXIST
	}
	return sys.EACCES
}

func (f *generatorFS) stat(entry *fileEntry) wazerosys.Stat_t {
	mode := fs.FileMode(0o444)
	if entry.isDir {
		mode = fs.ModeDir | 0o555
	} else if !f.readOnly {
		mode = 0o644
	}
	const epochNanos = fixedEpoch * 1_000_000_000
	return wazerosys.Stat_t{Dev: f.device, Ino: entry.inode, Mode: mode, Nlink: 1,
		Size: int64(len(entry.data)), Atim: epochNanos, Mtim: epochNanos, Ctim: epochNanos}
}
