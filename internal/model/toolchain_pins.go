package model

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

const ToolchainFile = "cpx-toolchain.toml"
const maxPinBytes = 64 << 10

// A pin constrains an independently selected toolchain. It must never
// provide a download location, command line or path to a host executable.
type ToolchainPin struct {
	Host    string `toml:"host" json:"host"`
	Target  string `toml:"target" json:"target"`
	Flavor  string `toml:"flavor" json:"flavor"`
	Version string `toml:"version" json:"version"`
	SHA256  string `toml:"sha256" json:"sha256"`
}

type ToolchainPins struct {
	Format  int            `toml:"format"`
	Entries []ToolchainPin `toml:"toolchain"`
}

func (pins ToolchainPins) ForTarget(target string) *ToolchainPin {
	for _, p := range pins.Entries {
		if p.Host == HostTarget() && p.Target == target {
			return &p
		}
	}
	return nil
}

func (pins ToolchainPins) validate() error {
	if pins.Format != 1 {
		return fmt.Errorf("unsupported format %d", pins.Format)
	}
	seen := make(map[[2]string]bool)
	for _, p := range pins.Entries {
		key := [2]string{p.Host, p.Target}
		if seen[key] || (p.Host != WindowsTarget && p.Host != LinuxTarget) || !SupportedTarget(p.Target) ||
			(p.Target == MSVCTarget && p.Host != WindowsTarget) {
			return fmt.Errorf("invalid or duplicate toolchain pair %q -> %q", p.Host, p.Target)
		}
		seen[key] = true
		if !ValidName(p.Flavor) || !validDigest(p.SHA256) || p.SHA256 != strings.ToLower(p.SHA256) ||
			p.Version == "" || len(p.Version) > 512 || strings.TrimSpace(p.Version) != p.Version ||
			strings.IndexFunc(p.Version, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid flavor, version or sha256 for %s -> %s", p.Host, p.Target)
		}
	}
	return nil
}

func (pins ToolchainPins) Encode() ([]byte, error) {
	if err := pins.validate(); err != nil {
		return nil, err
	}
	data, err := toml.Marshal(pins)
	if len(data) > maxPinBytes {
		return nil, fmt.Errorf("%s exceeds 64 KiB", ToolchainFile)
	}
	return data, err
}

func ReadToolchainPins(root string) (pins ToolchainPins, err error) {
	pins.Format = 1
	if root == "" {
		return pins, nil
	}
	path := filepath.Join(root, ToolchainFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return pins, nil
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("CONFIG_INVALID: %s: %w", path, err)
		}
	}()
	if err != nil {
		return pins, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPinBytes {
		return pins, errors.New("expected a regular file no larger than 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return pins, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return pins, errors.New("toolchain file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPinBytes+1))
	if err != nil {
		return pins, err
	}
	if len(data) > maxPinBytes {
		return pins, errors.New("toolchain file exceeds 64 KiB")
	}
	pins.Format = 0
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&pins); err != nil {
		return pins, err
	}
	return pins, pins.validate()
}
