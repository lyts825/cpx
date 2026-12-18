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

// 固定虚拟文件时间，限制单个文件、目录树和句柄数量。累计读写量与操作次数还需独立计数，
// 避免反复读写小文件绕过总量限制。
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

// runQuota 两个虚拟文件系统、标准输出、标准错误和随机源共享同一次生成的配额，
// 只由一个未启用 Wasm 线程的命令访问。
type runQuota struct {
	bytes, operations, handles int
	hostWork                   uint64
	exceeded                   bool
}

// consume 同时扣减字节和操作次数，一旦超限就保持失败状态，后续小请求不能恢复本次运行。
func (q *runQuota) consume(size int) bool {
	if q.exceeded || size > maxIOBytes-q.bytes || q.operations >= maxIOActions {
		q.exceeded = true
		return false
	}
	q.bytes += size
	q.operations++
	return true
}

// quotaReader 为确定性随机源附加与文件读写相同的 I/O 预算。
type quotaReader struct {
	reader io.Reader
	quota  *runQuota
}

// Read 先按请求长度检查预算，通过后才消费底层数据，避免超限调用推进随机流。
func (r quotaReader) Read(p []byte) (int, error) {
	if !r.quota.consume(len(p)) {
		return 0, sys.ERANGE
	}
	return r.reader.Read(p)
}

// boundedLog 为每路标准输出设置独立的日志上限，同时将其计入任务的共享配额。
type boundedLog struct {
	quota *runQuota
	count int
}

// Write 对写入的字节计量但不保存内容，单路或总量超限都会使整次生成失败。
func (w *boundedLog) Write(p []byte) (int, error) {
	if len(p) > maxLogBytes-w.count || !w.quota.consume(len(p)) {
		w.quota.exceeded = true
		return 0, sys.ERANGE
	}
	w.count += len(p)
	return len(p), nil
}

// generatorFS 以预先声明的路径集合模拟输入或输出目录。每棵树单独统计容量，
// 共用句柄和操作预算。
type generatorFS struct {
	sys.UnimplementedFS

	entries  map[string]*fileEntry
	readOnly bool
	size     int
	device   uint64
	quota    *runQuota
}

// fileEntry 保存虚拟文件或目录的内容及稳定编号。输出可预先登记路径，
// 只有真正创建后 exists 才为真。
type fileEntry struct {
	data     []byte
	children []string
	inode    wazerosys.Inode
	isDir    bool
	exists   bool
}

// newGeneratorFS 构造相互隔离的只读输入树和可写输出树，复制输入内容并预先登记输出名称，
// 避免访问宿主文件系统。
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

// filePathValid 限制虚拟路径的长度和深度，拒绝无效的相对路径、反斜杠、冒号及空字节。
func filePathValid(name string) bool {
	return len(name) <= maxFilePath && fs.ValidPath(name) && strings.Count(name, "/") < maxFileDepth &&
		!strings.ContainsAny(name, "\\\x00:")
}

// add 为声明的文件建立节点并补齐父目录，提前拒绝重复名称或同时作为文件和目录的路径。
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

// prepare 按路径排序后分配 inode 并填充子项列表，使目录枚举不依赖 Go 映射的迭代顺序。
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

// collect 按声明清单提取实际创建的文件，区分内容为空的文件与从未创建的输出。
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

// lookup 规范根路径并查找已登记的节点。即使输出尚未创建也可返回节点，
// 存在性由具体操作判断。
func (f *generatorFS) lookup(name string) (*fileEntry, sys.Errno) {
	// WASI 预打开根描述符时可能传入空路径。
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

// OpenFile 先核对访问模式、节点状态和句柄预算，再更新内容与存在标记。
// 创建标志只对预先声明的输出有效。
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

// Stat 查询已存在的文件元数据，尚未创建的声明输出按不存在处理。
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

// Lstat 复用普通查询逻辑，生成器的虚拟文件树中没有符号链接。
func (f *generatorFS) Lstat(name string) (wazerosys.Stat_t, sys.Errno) { return f.Stat(name) }

// Mkdir 目录已由声明路径推导生成。只读树禁止修改，输出树也不允许在运行中任意增加目录。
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

// stat 根据虚拟设备、稳定编号和固定时间生成属性，屏蔽宿主的文件权限与时间变化。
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
