// Package wasirun executes WASI command applications. Build generators have
// their own deterministic, metered runtime and never use application grants.
package wasirun

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"cpx/internal/model"
)

const (
	Target         = model.WASITarget
	ThreadsTarget  = model.WASIThreadsTarget
	ABI            = "wasi_snapshot_preview1"
	MaxModuleSize  = 16 << 20
	maxDescriptor  = 1 << 20
	maxMemoryPages = 1024
)

type Capabilities = model.WASICapabilities
type Permissions = model.WASIPermissions

type ThreadRequirements struct {
	Entry   string `json:"entry,omitempty"`
	Minimum uint32 `json:"min_pages"`
	Maximum uint32 `json:"max_pages"`
}

type Manifest struct {
	Threads     *ThreadRequirements `json:"threads,omitempty"`
	Format      int                 `json:"format"`
	Target      string              `json:"target"`
	ABI         string              `json:"abi"`
	Entry       string              `json:"entry"`
	SHA256      string              `json:"sha256"`
	Imports     []string            `json:"imports"`
	Permissions Permissions         `json:"permissions"`
	BuildID     string              `json:"build_id,omitempty"`
	Toolchain   string              `json:"toolchain_sha256,omitempty"`
	Lock        string              `json:"lock_sha256,omitempty"`
	Arguments   []string            `json:"compiler_flags,omitempty"`
}

func readFile(name string, limit int) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: expected a regular file %s", name)
	}
	if info.Size() < 0 || info.Size() > int64(limit) {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: %s exceeds %d bytes", name, limit)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Size the read once. One extra byte detects a file growing after Stat
	// without accepting a prefix of a changed module or descriptor.
	body := make([]byte, int(info.Size())+1)
	n, err := io.ReadFull(f, body)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	if n != len(body)-1 {
		return nil, fmt.Errorf("INTEGRITY_FAILURE: size changed while reading %s", name)
	}
	return body[:n:n], nil
}

func decode(name string, dst any) error {
	body, err := readFile(name, maxDescriptor)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: %s: %w", name, err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("WASI_MODULE_INVALID: trailing JSON in %s", name)
	}
	return nil
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func readModule(file string) ([]byte, *Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		if errors.As(err, new(*os.PathError)) {
			return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
		}
		return nil, nil, err
	}
	sidecar := file + ".json"
	if _, err := os.Lstat(sidecar); errors.Is(err, os.ErrNotExist) {
		return data, nil, nil
	}
	var m Manifest
	if err := decode(sidecar, &m); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if m.Format != 1 || m.ABI != ABI || !model.IsWASI(m.Target) || m.Entry != "_start" {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: unsupported application descriptor %s", sidecar)
	}
	if digest(data) != m.SHA256 {
		return nil, nil, fmt.Errorf("INTEGRITY_FAILURE: %s SHA-256 differs from %s", file, sidecar)
	}
	if err := m.Permissions.Validate(); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	return data, &m, nil
}
