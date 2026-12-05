package wasigen

import (
	"io"
	"path"

	"github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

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

// seekOffset is the offset in wazero's WASI File ABI. Its Seek method
// returns a WASI errno, while Go's io.Seeker returns an error interface.
type seekOffset = int64

func (f *guestFile) Dev() (uint64, sys.Errno) { return f.fs.device, f.status() }

func (f *guestFile) Ino() (wazerosys.Inode, sys.Errno) { return f.entry.inode, f.status() }

func (f *guestFile) IsDir() (bool, sys.Errno) { return f.entry.isDir, f.status() }

func (f *guestFile) IsAppend() bool { return f.appendMode }

func (f *guestFile) SetAppend(appendMode bool) sys.Errno {
	if f.closed || appendMode && !f.writable {
		return sys.EBADF
	}
	f.appendMode = appendMode
	return 0
}

func (f *guestFile) Stat() (wazerosys.Stat_t, sys.Errno) { return f.fs.stat(f.entry), f.status() }

func (f *guestFile) Sync() sys.Errno { return f.status() }

func (f *guestFile) Datasync() sys.Errno { return f.status() }

func (f *guestFile) status() sys.Errno {
	if f.closed {
		return sys.EBADF
	}
	return 0
}

func (f *guestFile) Close() sys.Errno {
	if !f.closed {
		f.closed = true
		f.fs.quota.handles--
	}
	return 0
}

func (f *guestFile) Read(p []byte) (int, sys.Errno) {
	n, errno := f.Pread(p, f.offset)
	f.offset += int64(n)
	return n, errno
}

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
