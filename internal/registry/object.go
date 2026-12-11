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

	"cpx/internal/platform"
)

func digestBytes(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func validDigest(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func hashFile(file io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func readRegular(dir, relative string) ([]byte, error) {
	file, err := openRegular(dir, relative)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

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

// publishObject exposes only complete, verified objects. The OS releases the
// per-object lock if a writer exits before publishing its staging directory.
func publishObject(destination string, verify func(string) error, create func(string) error) error {
	return publishWithCleanup(destination, verify, create, platform.RemoveAll)
}

func publishWithCleanup(destination string, verify, create func(string) error, cleanup func(string) error) error {
	return publishWithCleanupContext(context.Background(), destination, verify, create, cleanup)
}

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
