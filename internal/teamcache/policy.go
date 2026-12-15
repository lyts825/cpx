// Package teamcache authenticates shared build results. Trust and signing
// credentials belong to the user, never to a project or the cache itself.
package teamcache

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/platform"
)

const (
	publisher  = "publisher"
	reader     = "reader"
	policyFile = "policy.json"
	seedFile   = "signing.key"
)

// Policy is also the public status response. It contains no private key.
type Policy struct {
	Enabled   bool   `json:"enabled"`
	Directory string `json:"directory,omitempty"`
	Role      string `json:"role,omitempty"`
	PublicKey string `json:"public_key,omitempty"`
	Builder   string `json:"builder_sha256,omitempty"`
}

func state(ctx context.Context, mode platform.LeaseMode) (string, func() error, error) {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return "", nil, errors.New("CONFIG_INVALID: 无法定位 Team 用户配置目录")
	}
	if err := os.MkdirAll(config, 0700); err != nil {
		return "", nil, err
	}
	dir := filepath.Join(config, "cpx-team-trust")
	if err := platform.PrivateDirectory(dir); err != nil {
		return "", nil, err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(dir, "policy.lock"), mode)
	return dir, release, err
}

func identity(key string) (ed25519.PublicKey, string, error) {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, "", errors.New("CONFIG_INVALID: --public-key 需要 64 位十六进制 Ed25519 公钥")
	}
	return ed25519.PublicKey(raw), fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func readPrivate(path string, max int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > max {
		return nil, errors.New("CONFIG_INVALID: Team 用户文件类型或长度异常")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) != info.Size() {
		return nil, errors.New("CONFIG_INVALID: Team 用户文件发生变化")
	}
	return data, err
}

func loadPolicy(dir string) (Policy, error) {
	raw, err := readPrivate(filepath.Join(dir, policyFile), 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{}, err
	}
	var p Policy
	if json.Unmarshal(raw, &p) != nil || !p.Enabled || !filepath.IsAbs(p.Directory) || (p.Role != publisher && p.Role != reader) {
		return Policy{}, errors.New("CONFIG_INVALID: Team 信任配置损坏，请先运行 cpx team disable")
	}
	_, builder, err := identity(p.PublicKey)
	if err != nil || builder != p.Builder {
		return Policy{}, errors.New("CONFIG_INVALID: Team 公钥与构建者指纹不匹配")
	}
	return p, nil
}

func signingKey(dir string, create bool) (ed25519.PrivateKey, error) {
	path := filepath.Join(dir, seedFile)
	seed, err := readPrivate(path, ed25519.SeedSize)
	if create && errors.Is(err, os.ErrNotExist) {
		seed = make([]byte, ed25519.SeedSize)
		if _, err = rand.Read(seed); err == nil {
			_, err = platform.CreateFile(path, seed, 0600)
		}
	}
	defer clear(seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("CONFIG_INVALID: Team 签名密钥不可用，请检查发布账户和用户目录权限")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Configure refuses implicit key or endpoint changes. Disabling removes only
// trust, preserving the publisher's private seed and all shared objects.
func Configure(ctx context.Context, operation, directory, key string) (Policy, error) {
	mode := platform.ExclusiveLease
	if operation == "status" {
		mode = platform.SharedLease
	}
	dir, release, err := state(ctx, mode)
	if err != nil {
		return Policy{}, err
	}
	defer release()
	path := filepath.Join(dir, policyFile)
	if operation == "disable" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Policy{}, err
		}
		return Policy{}, nil
	}
	previous, err := loadPolicy(dir)
	if operation == "status" || err != nil {
		return previous, err
	}
	p := Policy{Enabled: true, Role: reader}
	switch operation {
	case "init":
		p.Role = publisher
	case "trust":
		if _, _, err := identity(key); err != nil {
			return Policy{}, err
		}
	default:
		return Policy{}, errors.New("CONFIG_INVALID: 未知的 Team 操作")
	}
	if directory == "" {
		return Policy{}, errors.New("CONFIG_INVALID: 请指定 --directory")
	}
	if p.Role == publisher && !previous.Enabled {
		if err := os.MkdirAll(directory, 0755); err != nil {
			return Policy{}, err
		}
	}
	p.Directory, err = canonical(directory)
	if err != nil {
		return Policy{}, err
	}
	if info, err := os.Stat(p.Directory); err != nil || !info.IsDir() || filepath.Dir(p.Directory) == p.Directory {
		return Policy{}, errors.New("CONFIG_INVALID: 请为 Team 缓存指定独立目录")
	}
	if err := separate(p.Directory, dir); err != nil {
		return Policy{}, err
	}
	if p.Role == publisher {
		signer, err := signingKey(dir, !previous.Enabled)
		if err != nil {
			return Policy{}, err
		}
		defer clear(signer)
		key = hex.EncodeToString(signer.Public().(ed25519.PublicKey))
	}
	p.PublicKey = strings.ToLower(key)
	_, p.Builder, err = identity(p.PublicKey)
	if err != nil {
		return Policy{}, err
	}
	if previous.Enabled && p != previous {
		return Policy{}, errors.New("CONFIG_INVALID: 变更共享目录、角色或受信公钥前请先运行 cpx team disable")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return Policy{}, err
	}
	return p, platform.WriteFile(path, raw, 0600)
}

func canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return platform.CanonicalPath(abs)
}

// Canonicalize the existing parent of a yet-to-be-created local cache.
// Do not create even a lease file until the share has been ruled out.
func destination(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for parent := abs; ; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(parent); err == nil {
			real, err := platform.CanonicalPath(parent)
			if err != nil {
				return "", err
			}
			rel, err := filepath.Rel(parent, abs)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, rel), nil
		} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(parent) == parent {
			return "", err
		}
	}
}

// Compare canonical roots to catch aliases through mounted directories.
func separate(share, other string) error {
	real, err := destination(other)
	if err != nil {
		return err
	}
	within := func(base, path string) bool {
		rel, err := filepath.Rel(base, path)
		return err == nil && filepath.IsLocal(rel)
	}
	if within(share, real) || within(real, share) {
		return errors.New("CONFIG_INVALID: 共享目录须与工程、本机缓存和用户信任目录分开")
	}
	return nil
}
