package wasigen

import (
	"io"
	"path"

	"github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// guestFile 表示一次打开的虚拟文件。多个句柄共享条目内容，
// 各自维护字节偏移、目录游标和访问模式。
type guestFile struct {
	sys.UnimplementedFile

	fs         *generatorFS
	entry      *fileEntry
	offset     int64
	dirOffset  int
	readable   bool
	writable   bool
	appendMode bool
	closed     bool
}

// seekOffset 对应 wazero 文件接口中的偏移量类型。这里的 Seek 返回 WASI 错误码，
// 区别于 io.Seeker 的 error。
type seekOffset = int64

// Dev 返回所属输入树或输出树的设备号，并报告句柄是否仍然有效。
func (f *guestFile) Dev() (uint64, sys.Errno) { return f.fs.device, f.status() }

// Ino 返回按路径顺序预分配的节点编号，同一文件的多个句柄共享该编号。
func (f *guestFile) Ino() (wazerosys.Inode, sys.Errno) { return f.entry.inode, f.status() }

// IsDir 查询当前句柄对应的节点类型，关闭后同时返回无效描述符错误。
func (f *guestFile) IsDir() (bool, sys.Errno) { return f.entry.isDir, f.status() }

// IsAppend 报告此句柄的追加模式，决定顺序写入是否要重新定位到文件末尾。
func (f *guestFile) IsAppend() bool { return f.appendMode }

// SetAppend 允许改变当前句柄的追加模式，已关闭或不可写的句柄不能启用追加。
func (f *guestFile) SetAppend(appendMode bool) sys.Errno {
	if f.closed || appendMode && !f.writable {
		return sys.EBADF
	}
	f.appendMode = appendMode
	return 0
}

// Stat 按共享节点的最新内容生成文件属性，同时报告句柄状态。
func (f *guestFile) Stat() (wazerosys.Stat_t, sys.Errno) { return f.fs.stat(f.entry), f.status() }

// Sync 只检查句柄有效性，内存文件的修改已立即可见，无需刷新宿主存储。
func (f *guestFile) Sync() sys.Errno { return f.status() }

// Datasync 对内存文件执行与 Sync 相同的有效性检查。
func (f *guestFile) Datasync() sys.Errno { return f.status() }

// status 将已关闭状态转换为 WASI 的无效描述符错误。
func (f *guestFile) status() sys.Errno {
	if f.closed {
		return sys.EBADF
	}
	return 0
}

// Close 只在第一次关闭时归还共享句柄额度，重复关闭不会重复扣减计数。
func (f *guestFile) Close() sys.Errno {
	if !f.closed {
		f.closed = true
		f.fs.quota.handles--
	}
	return 0
}

// Read 从当前偏移读取，并仅按实际返回的字节数推进顺序读写位置。
func (f *guestFile) Read(p []byte) (int, sys.Errno) {
	n, errno := f.Pread(p, f.offset)
	f.offset += int64(n)
	return n, errno
}

// Pread 按给定偏移读取而不移动游标。到达文件末尾时返回零字节，读取量按实际可用内容计费。
func (f *guestFile) Pread(p []byte, offset int64) (int, sys.Errno) {
	switch {
	case f.closed || !f.readable:
		return 0, sys.EBADF
	case f.entry.isDir:
		return 0, sys.EISDIR
	case offset < 0:
		return 0, sys.EINVAL
	case offset >= int64(len(f.entry.data)):
		return 0, 0
	}
	data := f.entry.data[offset:]
	n := min(len(p), len(data))
	if !f.fs.quota.consume(n) {
		return 0, sys.ERANGE
	}
	return copy(p, data[:n]), 0
}

// Write 普通写入从当前游标开始，追加时每次重新取共享文件长度，成功后再移动游标。
func (f *guestFile) Write(p []byte) (int, sys.Errno) {
	offset := f.offset
	if f.appendMode {
		offset = int64(len(f.entry.data))
	}
	n, errno := f.Pwrite(p, offset)
	if errno == 0 {
		f.offset = offset + int64(n)
	}
	return n, errno
}

// Pwrite 按指定偏移写入，先核对单文件范围与操作预算，
// 需要扩展时再通过 Truncate 检查整棵树的容量。
func (f *guestFile) Pwrite(p []byte, offset int64) (int, sys.Errno) {
	switch {
	case f.closed || !f.writable:
		return 0, sys.EBADF
	case offset < 0:
		return 0, sys.EINVAL
	case len(p) == 0:
		return 0, 0
	case offset > maxFileBytes || len(p) > maxFileBytes-int(offset):
		f.fs.quota.exceeded = true
		return 0, sys.ERANGE
	}
	if !f.fs.quota.consume(len(p)) {
		return 0, sys.ERANGE
	}
	end := int(offset) + len(p)
	if end > len(f.entry.data) {
		if errno := f.Truncate(int64(end)); errno != 0 {
			return 0, errno
		}
	}
	return copy(f.entry.data[offset:], p), 0
}

// Truncate 调整文件长度和文件树总量。扩展时另计清零成本，缩短时擦除截断部分，
// 避免再次扩展后暴露旧数据。
func (f *guestFile) Truncate(size int64) sys.Errno {
	if f.closed || !f.writable {
		return sys.EBADF
	}
	if size < 0 {
		return sys.EINVAL
	}
	delta := size - int64(len(f.entry.data))
	if size > maxFileBytes || delta > int64(maxTreeBytes-f.fs.size) ||
		delta > 0 && !f.fs.quota.consume(int(delta)) {
		f.fs.quota.exceeded = true
		return sys.ERANGE
	}
	if delta > 0 {
		f.entry.data = append(f.entry.data, make([]byte, int(delta))...)
	} else {
		clear(f.entry.data[size:])
		f.entry.data = f.entry.data[:size]
	}
	f.fs.size += int(delta)
	return 0
}

// Seek 在文件容量上限内按起点、当前位置或末尾定位。目录句柄只允许回到枚举起点。
func (f *guestFile) Seek(offset seekOffset, whence int) (int64, sys.Errno) {
	if f.closed {
		return 0, sys.EBADF
	}
	if f.entry.isDir {
		if offset == 0 && whence == io.SeekStart {
			f.dirOffset = 0
			return 0, 0
		}
		return 0, sys.EINVAL
	}
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		base = int64(len(f.entry.data))
	default:
		return 0, sys.EINVAL
	}
	if offset < -base || offset > maxFileBytes-base {
		return 0, sys.EINVAL
	}
	f.offset = base + offset
	return f.offset, 0
}

// Readdir 从当前目录游标继续读取，跳过已声明但尚未创建的输出，返回稳定顺序中的可见条目。
func (f *guestFile) Readdir(n int) ([]sys.Dirent, sys.Errno) {
	if f.closed {
		return nil, sys.EBADF
	}
	if !f.entry.isDir {
		return nil, sys.ENOTDIR
	}
	var items []sys.Dirent
	for f.dirOffset < len(f.entry.children) && (n <= 0 || len(items) < n) {
		name := f.entry.children[f.dirOffset]
		f.dirOffset++
		entry := f.fs.entries[name]
		if entry.exists {
			items = append(items, sys.Dirent{Name: path.Base(name), Ino: entry.inode,
				Type: f.fs.stat(entry).Mode.Type()})
		}
	}
	return items, 0
}
