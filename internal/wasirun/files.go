package wasirun

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	sys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	wasi "github.com/tetratelabs/wazero/sys"
)

// Paths stay relative to the opened root. Operations outside the guest
// interface, including creating links, default to ENOSYS.
type rootFS struct {
	sys.UnimplementedFS
	root     *os.Root
	writable bool
	managed  bool
}

// WASI preserves trailing slashes and can join a directory descriptor's
// name with "./file". Reject parent components before normalizing either.
func localPath(name string) (string, sys.Errno) {
	if name == "" || name[0] == '/' || strings.ContainsAny(name, "\\:\x00") {
		return "", sys.EPERM
	}
	for elem := range strings.SplitSeq(name, "/") {
		if elem == ".." {
			return "", sys.EPERM
		}
	}
	clean := path.Clean(name)
	if !fs.ValidPath(clean) || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", sys.EPERM
	}
	return filepath.FromSlash(clean), 0
}

type entry struct {
	name string
	fs.FileInfo
}

// Stat before opening to reject devices and FIFOs. A missing entry still
// has a validated name for O_CREAT or a rename destination.
func (r *rootFS) lookup(name string, follow bool) (entry, sys.Errno) {
	file, errno := localPath(name)
	if errno != 0 {
		return entry{}, errno
	}
	stat := r.root.Lstat
	if follow {
		stat = r.root.Stat
	}
	st, err := stat(file)
	if err != nil {
		return entry{name: file}, sys.UnwrapOSError(err)
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		return entry{}, sys.EPERM
	}
	if !st.IsDir() && strings.HasSuffix(name, "/") {
		return entry{}, sys.ENOTDIR
	}
	return entry{file, st}, 0
}

func (r *rootFS) stat(name string, follow bool) (wasi.Stat_t, sys.Errno) {
	st, errno := r.lookup(name, follow)
	if errno != 0 {
		return wasi.Stat_t{}, errno
	}
	return wasi.NewStat_t(st.FileInfo), 0
}

func (r *rootFS) Stat(name string) (wasi.Stat_t, sys.Errno)  { return r.stat(name, true) }
func (r *rootFS) Lstat(name string) (wasi.Stat_t, sys.Errno) { return r.stat(name, false) }

// Accept the import used by libc without exposing host link destinations.
func (r *rootFS) Readlink(name string) (string, sys.Errno) {
	if _, errno := r.lookup(name, false); errno != 0 {
		return "", errno
	}
	return "", sys.EINVAL
}

type opener func(string) (fs.File, error)

func (f opener) Open(name string) (fs.File, error) { return f(name) }

func (r *rootFS) OpenFile(name string, flag sys.Oflag, perm fs.FileMode) (sys.File, sys.Errno) {
	write := flag&(sys.O_TRUNC|sys.O_CREAT|sys.O_WRONLY|sys.O_RDWR|sys.O_APPEND) != 0
	if write && !r.writable {
		return nil, sys.EROFS
	}
	flags := os.O_RDONLY
	if flag&sys.O_RDWR != 0 {
		flags = os.O_RDWR
	} else if flag&sys.O_WRONLY != 0 {
		flags = os.O_WRONLY
	}
	if flag&sys.O_TRUNC != 0 {
		flags |= os.O_TRUNC
	}
	if flag&sys.O_CREAT != 0 {
		flags |= os.O_CREATE
	}
	if flag&sys.O_EXCL != 0 {
		flags |= os.O_EXCL
	}
	if flag&sys.O_APPEND != 0 {
		flags |= os.O_APPEND
	}
	if flag&(sys.O_SYNC|sys.O_DSYNC) != 0 {
		flags |= os.O_SYNC
	}
	directory := flag&sys.O_DIRECTORY != 0 || strings.HasSuffix(name, "/")
	var opened *os.File
	// AdaptFS calls Open once and again only to rewind a directory. Always
	// validate the original guest name, before the adapter cleans it.
	adapter := sysfs.AdaptFS{FS: opener(func(string) (fs.File, error) {
		st, errno := r.lookup(name, flag&sys.O_NOFOLLOW == 0)
		if errno != 0 && !(errno == sys.ENOENT && flags&os.O_CREATE != 0 && !directory) {
			return nil, errno
		}
		if st.FileInfo != nil {
			if directory && !st.IsDir() {
				return nil, sys.ENOTDIR
			}
			if write && st.IsDir() {
				return nil, sys.EISDIR
			}
		}
		f, err := r.root.OpenFile(st.name, flags, 0600)
		if opened == nil {
			opened = f
		}
		return f, err
	})}
	f, errno := adapter.OpenFile(name, flag, perm)
	if errno != 0 {
		return nil, errno
	}
	if write {
		return &writableFile{File: f, handle: opened, appendMode: flags&os.O_APPEND != 0}, 0
	}
	return f, 0
}

// The generic fs.FS adapter provides reads, writes and seeks but cannot
// express truncate and sync. Use the already opened file, never reopen by path.
type writableFile struct {
	sys.File
	handle     *os.File
	appendMode bool
}

func (f *writableFile) Truncate(size int64) sys.Errno {
	if size < 0 {
		return sys.EINVAL
	}
	return sys.UnwrapOSError(f.handle.Truncate(size))
}

func (f *writableFile) IsAppend() bool      { return f.appendMode }
func (f *writableFile) Sync() sys.Errno     { return sys.UnwrapOSError(f.handle.Sync()) }
func (f *writableFile) Datasync() sys.Errno { return f.Sync() }

func (r *rootFS) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if !r.writable {
		return sys.EROFS
	}
	file, errno := localPath(name)
	if errno != 0 {
		return errno
	}
	return sys.UnwrapOSError(r.root.Mkdir(file, 0700))
}

func (r *rootFS) managedEntry(name string) (entry, sys.Errno) {
	if !r.managed {
		return entry{}, sys.EROFS
	}
	st, errno := r.lookup(name, false)
	if st.name == "." {
		return entry{}, sys.EPERM
	}
	return st, errno
}

func (r *rootFS) Rename(from, to string) sys.Errno {
	src, errno := r.managedEntry(from)
	if errno != 0 {
		return errno
	}
	dst, errno := r.managedEntry(to)
	if errno != 0 && errno != sys.ENOENT {
		return errno
	}
	if !src.IsDir() && strings.HasSuffix(to, "/") {
		return sys.ENOTDIR
	}
	if errno == 0 && dst.IsDir() != src.IsDir() {
		if dst.IsDir() {
			return sys.EISDIR
		}
		return sys.ENOTDIR
	}
	return sys.UnwrapOSError(r.root.Rename(src.name, dst.name))
}

func (r *rootFS) Unlink(name string) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	if st.IsDir() {
		return sys.EISDIR
	}
	return sys.UnwrapOSError(r.root.Remove(st.name))
}

func (r *rootFS) Rmdir(name string) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	if !st.IsDir() {
		return sys.ENOTDIR
	}
	return sys.UnwrapOSError(r.root.Remove(st.name))
}

func (r *rootFS) Utimens(name string, atime, mtime int64) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	instant := func(ns int64) time.Time {
		if ns == sys.UTIME_OMIT {
			return time.Time{}
		}
		return time.Unix(0, ns)
	}
	return sys.UnwrapOSError(r.root.Chtimes(st.name, instant(atime), instant(mtime)))
}
