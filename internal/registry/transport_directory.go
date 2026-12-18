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
type ObjectTransport interface {
	Fetch(context.Context, FetchRequest, string) (FetchResult, error)
}

// directoryTransport 用相对路径访问选定的离线镜像。ZIP 导入完成成员清单核验后，
// 也通过相同的目录接口读取。
type directoryTransport struct{ root string }

// Fetch 按顺序尝试相对路径，仅文件缺失时继续尝试下一项。
// 非法路径、读取错误或摘要不符均立即返回。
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
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil || result.NotModified {
			err = errors.Join(err, os.Remove(destination))
		}
	}()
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
	etag := `"` + actual + `"`
	return FetchResult{SHA256: actual, Size: size, ETag: etag, NotModified: req.IfNoneMatch == etag}, ctx.Err()
}

// contextReader 为普通读取器附加上下文，使逐块复制在两次底层读取之间可以被取消。
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

// Read 先检查调用方是否已取消，再将本次读取交给源对象。
func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
