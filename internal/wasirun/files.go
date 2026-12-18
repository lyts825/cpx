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

// rootFS 将应用文件操作限制在已打开的目录根下，分别控制内容写入和条目管理。
// 未实现的操作（包括创建链接）沿用 ENOSYS。
type rootFS struct {
	sys.UnimplementedFS
	root     *os.Root
	writable bool
	managed  bool
}

// localPath 先拒绝父目录分量和宿主路径语法，
// 再清理 WASI 保留的尾斜杠及目录描述符拼出的 ./file，防止清理时抹去越界意图。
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

// entry 同时携带经过验证的本地相对路径和可选的文件信息。不存在的创建目标仍可有合法路径。
type entry struct {
	name string
	fs.FileInfo
}

// lookup 先检查路径和文件类型，拒绝设备、命名管道等非常规对象。
// 目标不存在时保留校验过的名称，供 O_CREAT 或重命名使用。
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

// stat 复用路径和类型检查，把宿主文件元数据转换为 WASI 的 Stat_t。
func (r *rootFS) stat(name string, follow bool) (wasi.Stat_t, sys.Errno) {
	st, errno := r.lookup(name, follow)
	if errno != 0 {
		return wasi.Stat_t{}, errno
	}
	return wasi.NewStat_t(st.FileInfo), 0
}

// Stat 在已打开的目录根内跟随链接，返回目标文件或目录的元数据。
func (r *rootFS) Stat(name string) (wasi.Stat_t, sys.Errno) { return r.stat(name, true) }

// Lstat 不跟随末级链接。链接本身不属于允许的常规文件或目录，检查时会被拒绝。
func (r *rootFS) Lstat(name string) (wasi.Stat_t, sys.Errno) { return r.stat(name, false) }

// Readlink 保留 libc 所需的导入接口，但不泄露宿主链接目标。
// 通过检查的常规文件和目录按非链接返回 EINVAL。
func (r *rootFS) Readlink(name string) (string, sys.Errno) {
	if _, errno := r.lookup(name, false); errno != 0 {
		return "", errno
	}
	return "", sys.EINVAL
}

// opener 把受目录根限制的打开操作适配为 fs.FS，供 WASI 的通用文件包装器使用。
type opener func(string) (fs.File, error)

// Open 将适配器的打开请求交给闭包，路径和标志的实际校验由闭包完成。
func (f opener) Open(name string) (fs.File, error) { return f(name) }

// OpenFile 将 WASI 打开标志转换为宿主标志。创建、截断和追加也会改变内容，均要求可写挂载。
// 新建文件向宿主请求 0600 权限。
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
	// AdaptFS 首次打开和重置目录读取位置时会调用 Open。每次都校验应用传入的原始名称，
	// 避免适配器的路径清理掩盖非法分量。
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

// writableFile 保留通用适配器的读写和定位行为，通过同一个已打开的句柄补齐截断和同步操作，
// 避免按路径重新打开时指向其他对象。
type writableFile struct {
	sys.File
	handle     *os.File
	appendMode bool
}

// Truncate 拒绝负长度，其余请求交由原始句柄执行，并转换为 WASI 错误码。
func (f *writableFile) Truncate(size int64) sys.Errno {
	if size < 0 {
		return sys.EINVAL
	}
	return sys.UnwrapOSError(f.handle.Truncate(size))
}

// IsAppend 返回打开时记录的追加模式，供 WASI 判断写入位置。
func (f *writableFile) IsAppend() bool { return f.appendMode }

// Sync 将文件数据和元数据一并同步到宿主存储。
func (f *writableFile) Sync() sys.Errno { return sys.UnwrapOSError(f.handle.Sync()) }

// Datasync 使用完整同步实现数据同步请求，沿用相同的错误转换。
func (f *writableFile) Datasync() sys.Errno { return f.Sync() }

// Mkdir 允许可写挂载创建子目录，校验相对路径后以 0700 申请权限。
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

// managedEntry 要求管理权限并禁止操作挂载根本身。末级路径不跟随链接，
// 供改名、删除和时间戳更新共用。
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

// Rename 分别验证源和目标。目标允许尚不存在，已有目标必须与源同为目录或同为文件。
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

// Unlink 仅移除受管理的非目录条目，目录必须经 Rmdir 删除。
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

// Rmdir 校验目录类型后交给宿主删除，不递归清空目录内容。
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

// Utimens 把纳秒时间转换为宿主时间。UTIME_OMIT 映射为零值，使 Chtimes 保留对应的原时间戳。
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
