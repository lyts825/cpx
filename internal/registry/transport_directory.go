// transport_directory.go 实现基于本地目录（含已导入 ZIP 解包目录）的仓库对象传输实现与可取消读取包装器。
// transport_directory.go implements directory-backed repository object transport (including extracted ZIP mirrors) and a cancellable reader wrapper.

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

// ObjectTransport 将有大小上限的仓库对象写入调用方的暂存区。调用方持有对象发布租约，
// 并在对其他进程可见前验证逻辑身份。
// ObjectTransport writes a size-bounded repository object into the caller's staging area.
// The caller holds the object publication lease and verifies logical identity before making it visible to other processes.
type ObjectTransport interface {
	// Fetch 获取请求指定的对象并写入 destination 暂存文件。
	// Fetch retrieves the requested object and writes it to the destination staging file.
	Fetch(context.Context, FetchRequest, string) (FetchResult, error)
}

// directoryTransport 用相对路径访问选定的离线镜像。ZIP 导入完成成员清单核验后，
// 也通过相同的目录接口读取。
// directoryTransport accesses a selected offline mirror using relative paths.
// After ZIP import verifies the member manifest, it is also read through this same directory interface.
type directoryTransport struct {
	// root 为离线镜像或已验证 ZIP 解包目录的本地根路径。
	// root is the local root path of the offline mirror or verified extracted ZIP directory.
	root string
}

// Fetch 按顺序尝试相对路径，仅文件缺失时继续尝试下一项。
// 非法路径、读取错误或摘要不符均立即返回。
// Fetch tries relative paths in order and continues to the next candidate only when a file does not exist.
// Invalid paths, read errors, or digest mismatches return immediately.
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

// copyDirectoryObject 独占创建暂存文件，边复制边计算摘要并检查长度变化。
// 以内容摘要构造 ETag，复制失败或内容未变时移除新文件。
// copyDirectoryObject exclusively creates the staging file, hashes bytes while copying, and checks for size changes.
// It constructs the ETag from the content digest and removes the new file on copy failure or when content is unchanged.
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
	// 失败或命中 304 时关闭后删除独占创建的暂存文件，确保不留下半成品。
	// On failure or a 304 match, close and delete the exclusively created staging file so no partial artifact remains.
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil || result.NotModified {
			err = errors.Join(err, os.Remove(destination))
		}
	}()
	// 限制读取 info.Size()+1 字节并核对最终复制字节数，以检测复制期间源文件被并发改动。
	// Limit reading to info.Size()+1 bytes and compare the copied byte count to detect concurrent modifications to the source file.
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
	// 用强引号包裹内容摘要作为本地 ETag，以便与条件请求头一致。
	// Wrap the content digest in strong quotes as a local ETag so it aligns with conditional request headers.
	etag := `"` + actual + `"`
	return FetchResult{SHA256: actual, Size: size, ETag: etag, NotModified: req.IfNoneMatch == etag}, ctx.Err()
}

// contextReader 为普通读取器附加上下文，使逐块复制在两次底层读取之间可以被取消。
// contextReader attaches a context to a plain io.Reader so chunked copies can be cancelled between underlying reads.
type contextReader struct {
	ctx context.Context // 用于检查取消状态的上下文 / Context checked for cancellation before each read.
	r   io.Reader       // 被包装的底层读取器 / Underlying reader being wrapped.
}

// Read 先检查调用方是否已取消，再将本次读取交给源对象。
// Read checks whether the caller has cancelled the context before delegating the read to the underlying source.
func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
