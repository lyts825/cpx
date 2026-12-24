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
	"strings"

	"kaede/internal/platform"
)

// digestBytes 返回仓库索引和内容寻址路径统一使用的小写十六进制 SHA-256。
func digestBytes(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// validDigest 同时检查摘要长度、大小写与可解码性，避免同一摘要存在多种路径表示。
func validDigest(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// hashFile 从当前位置读取到流末尾并计算摘要，读取错误时不返回部分结果。
func hashFile(file io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// readRegular 读取通过常规文件检查的完整对象，文件句柄在返回前关闭。
func readRegular(dir, relative string) ([]byte, error) {
	file, err := openRegular(dir, relative)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// openRegular 从指定目录根逐级检查路径，要求中间项为目录、末项为常规文件。
// 打开后再次检查句柄类型，成功由调用方关闭。
func openRegular(dir, relative string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	current := ""
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if err != nil {
			return nil, err
		}
		if i < len(parts)-1 && !info.IsDir() || i == len(parts)-1 && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid object path %s", filepath.Join(dir, current))
		}
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("not a regular object: %s", filepath.Join(dir, relative))
	}
	return file, nil
}

// copyRegular 以排他创建方式写入新文件，禁止覆盖已存在的条目。
// 失败后由外层暂存流程清理未完成的文件。
func copyRegular(r io.Reader, destination string, mode fs.FileMode) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, r); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// publishObject 在单个对象的独占租约内发布完整、已验证的目录。写入方在发布前退出时，
// 系统会随进程终止释放锁。
func publishObject(destination string, verify func(string) error, create func(string) error) error {
	return publishWithCleanup(destination, verify, create, platform.RemoveAll)
}

// publishWithCleanup 允许调用方提供专门的暂存区清理方式，例如移除已经封存的只读源码。
func publishWithCleanup(destination string, verify, create func(string) error, cleanup func(string) error) error {
	return publishWithCleanupContext(context.Background(), destination, verify, create, cleanup)
}

// publishWithCleanupContext 持锁后先复查目标，避免重复创建。新对象只在同级暂存区中写入，
// 校验和取消检查均通过后才以最终名称发布。
func publishWithCleanupContext(ctx context.Context, destination string, verify, create func(string) error, cleanup func(string) error) (err error) {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	release, err := platform.LeaseFile(ctx, destination+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	if exists, err := verifyObject(destination, verify); exists || err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".import-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cleanup(stage)) }()
	if err := create(stage); err != nil {
		return err
	}
	if err := verify(stage); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: staged object %s: %w", destination, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return platform.PublishNewDirectory(stage, destination)
}

// verifyObject 将对象缺失与对象存在但损坏分开报告。后者返回 true 和错误，
// 调用方不能按缓存未命中处理。
func verifyObject(dir string, verify func(string) error) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return true, fmt.Errorf("ARTIFACT_UNTRUSTED: %s is not a directory", dir)
	}
	if err := verify(dir); err != nil {
		return true, fmt.Errorf("ARTIFACT_UNTRUSTED: cached object %s: %w", dir, err)
	}
	return true, nil
}

// writeReference 在引用专用锁内更新可变指针。内容相同时跳过重写，
// 否则用原子替换避免读者看到部分摘要。
func writeReference(destination string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	release, err := platform.LeaseFile(context.Background(), destination+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	if old, err := readRegular(filepath.Dir(destination), filepath.Base(destination)); err == nil && string(old) == string(content) {
		return nil
	}
	return platform.WriteFile(destination, content, 0o600)
}
