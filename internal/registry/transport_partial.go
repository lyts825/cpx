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

	"kaede/internal/platform"
)

// 检查点按已写入的新增字节数触发，恢复记录有独立的读取上限。
const (
	fetchCheckpointBytes = 4 << 20
	maxFetchPartialMeta  = 8 << 10
)

// fetchPartial 用摘要标识候选地址和实际响应地址，避免在配套文件中保存签名 URL 或凭据。
// Size 表示发布恢复记录前已同步的前缀长度。
type fetchPartial struct {
	Candidate string `json:"candidate"`
	Resource  string `json:"resource"`
	ETag      string `json:"etag"`
	Size      int64  `json:"size"`
	Total     int64  `json:"total"`
}

// fetchResourceDigest 对实际请求 URL 的完整字符串取摘要，
// 供重定向后逐次判断是否仍是已保存前缀对应的资源。
func fetchResourceDigest(u *url.URL) string {
	return digestBytes([]byte(u.String()))
}

// loadFetchPartial 仅在候选地址、资源标识、强 ETag、预期总长和本地前缀均符合要求时启用续传。
// 无效记录按无可用前缀处理。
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

// resumable 续传必须已知总长度且持有强 ETag，弱标签无法证明两个响应的字节表示完全相同。
func (p fetchPartial) resumable() bool {
	return p.Total > 0 && validFetchETag(p.ETag) && !strings.HasPrefix(p.ETag, "W/")
}

// setRange 只向与上次实际响应相同的地址发送 Range 与 If-Range，
// 避免向重定向链中的其他站点透露旧验证器。
func (p fetchPartial) setRange(req *http.Request) {
	if p.Size > 0 && fetchResourceDigest(req.URL) == p.Resource {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(p.Size, 10)+"-")
		req.Header.Set("If-Range", p.ETag)
	}
}

// removeFetchPartial 检查续传父目录后依次清理元数据与数据文件。缺少路径或目录时无需处理。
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

// removeFetchFile 将文件已经不存在视为清理完成，保留其他文件系统错误。
func removeFetchFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// fetchFile 跟踪下载文件、累计哈希、最近一次已同步的偏移和写入错误。
// persistent 决定能否续传，keep 表示本次退出时是否保留前缀。
type fetchFile struct {
	file       *os.File
	hash       hash.Hash
	partial    fetchPartial
	persistent bool
	keep       bool
	saved      int64
	writeErr   error
}

// openFetchFile 按响应选择三条路径之一，继续已确认的前缀、从零创建可续传文件，
// 或在目标目录创建一次性临时文件。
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

// prepareFetchPartialDirectory 创建续传目录并通过 Lstat 确认末级路径本身是目录，
// 避免在目录链接下保存恢复状态。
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

// openFetchPrefix 打开已记录的前缀并核对文件身份，
// 重算摘要后将文件位置停在已提交前缀末尾，供后续追加。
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
	// 上次写入中断时，文件尾部可能还有未同步的数据。只对已提交部分计算哈希并截去多出的尾部。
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

// fetchWriter 将对文件的实际写入、增量摘要、检查点和进度通知绑定到一次复制操作。
type fetchWriter struct {
	file     *fetchFile
	progress func(int64, bool)
}

// writer 为当前下载关联进度回调，续传与完整下载共用同一套字节统计。
func (f *fetchFile) writer(progress func(int64, bool)) io.Writer {
	return fetchWriter{file: f, progress: progress}
}

// Write 只将成功写入的字节计入哈希和进度。单独保留本地写入错误，
// 使调用方能将其与网络中断区分开来。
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

// checkpoint 仅为仍未完成且确有新增内容的下载保存检查点。先同步文件，再原子写入记录，
// 避免记录指向尚未落盘的字节。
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

// keepPartial 传输中断时尝试追加最后一个检查点，
// 只有记录了有效且未完成的前缀才允许保留文件。
func (f *fetchFile) keepPartial() error {
	if err := f.checkpoint(); err != nil {
		return err
	}
	f.keep = f.persistent && f.saved > 0 && f.partial.Size < f.partial.Total
	return nil
}

// digest 返回已写入的全部字节的摘要，包括恢复时重新读过的前缀。
func (f *fetchFile) digest() string {
	return hex.EncodeToString(f.hash.Sum(nil))
}

// finish 同步并关闭完整文件，移除续传记录后以不覆盖方式发布到暂存路径。若发布后同步失败，
// 尝试撤回已经可见的目标。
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

// close 关闭句柄并回收未保留的临时内容。需要继续下载的前缀及配套记录留给下次尝试。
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
