package sdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"cpx/internal/model"
	"cpx/internal/platform"
)

const maxMetadata = 32 << 20
const maxOwnedFiles = 65536
const maxMemberBytes int64 = 2 << 30

var ErrOwnerMismatch = errors.New("SDK ownership SHA-256 mismatch")

// Load verifies a prefix in place, including the receipt when available.
// Its files may change after verification.
func Load(ctx context.Context, prefix, expectedOwnerSHA string) (*model.PrebuiltPackage, error) {
	return loadSDK(ctx, prefix, expectedOwnerSHA, false, nil)
}

// LoadWithReceipt requires an authenticated receipt. A supplied verifier
// unwraps a signed receipt after authenticating its original bytes.
func LoadWithReceipt(ctx context.Context, prefix, expectedOwnerSHA string, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	return loadSDK(ctx, prefix, expectedOwnerSHA, true, verify)
}

func loadSDK(ctx context.Context, prefix, expectedOwnerSHA string, requireReceipt bool, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	pkg, err := load(ctx, prefix, expectedOwnerSHA, requireReceipt, verify)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: SDK prefix %q: %w", prefix, err)
	}
	return pkg, nil
}

func load(ctx context.Context, prefix, expected string, requireReceipt bool, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(prefix)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("expected a directory")
	}
	root, err := os.OpenRoot(prefix)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		return nil, fmt.Errorf("SDK directory changed while opening")
	}
	var ownerBytes bytes.Buffer
	ownerSHA, ownerMode, err := readOwned(ctx, root, OwnerPath, maxMetadata, &ownerBytes)
	if err != nil {
		return nil, err
	}
	if expected != "" && ownerSHA != expected {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrOwnerMismatch, expected, ownerSHA)
	}
	var owner ownerRecord
	if err := parseDocument(ownerBytes.Bytes(), &owner); err != nil {
		return nil, fmt.Errorf("invalid SDK ownership record: %w", err)
	}
	if owner.Format != 1 || len(owner.Files) == 0 || len(owner.Files) > maxOwnedFiles {
		return nil, fmt.Errorf("unsupported SDK ownership record format or file count")
	}
	pkg := &model.PrebuiltPackage{Root: prefix, SHA256: ownerSHA, Files: make(map[string]model.PrebuiltFile, len(owner.Files)+1)}
	pkg.Files[OwnerPath] = model.PrebuiltFile{SHA256: ownerSHA, Mode: ownerMode}
	dirs := map[string]bool{".": true}
	names := map[string]string{strings.ToLower(OwnerPath): OwnerPath}
	for _, file := range owner.Files {
		if !portableSDKPath(file.Path) || !digestValid(file.SHA256) || file.Mode.Perm() != file.Mode {
			return nil, fmt.Errorf("invalid owned SDK file %q", file.Path)
		}
		if _, exists := names[strings.ToLower(file.Path)]; exists {
			return nil, fmt.Errorf("duplicate or conflicting SDK entry %q", file.Path)
		}
		names[strings.ToLower(file.Path)] = file.Path
		pkg.Files[file.Path] = model.PrebuiltFile{SHA256: file.SHA256, Mode: file.Mode}
		for dir := path.Dir(file.Path); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			folded := strings.ToLower(dir)
			if previous, exists := names[folded]; exists && previous != dir {
				return nil, fmt.Errorf("conflicting SDK directory %q", dir)
			}
			if _, exists := pkg.Files[dir]; exists {
				return nil, fmt.Errorf("conflicting SDK file and directory %q", dir)
			}
			names[folded] = dir
			dirs[dir] = true
		}
	}
	var installation, receipt bytes.Buffer
	var count int
	err = fs.WalkDir(root.FS(), ".", func(name string, dir fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir.IsDir() && dirs[name] {
			return nil
		}
		file, exists := pkg.Files[name]
		if !exists || !dir.Type().IsRegular() {
			return fmt.Errorf("unowned or non-regular SDK entry %q", name)
		}
		var output io.Writer
		limit := maxMemberBytes
		switch name {
		case InstallPath:
			output, limit = &installation, maxMetadata
		case BuildReceiptPath:
			output, limit = &receipt, maxMetadata
		case OwnerPath:
			limit = maxMetadata
		}
		actual, mode, err := readOwned(ctx, root, name, limit, output)
		if err != nil {
			return err
		}
		if actual != file.SHA256 || runtime.GOOS != "windows" && mode&0o111 != file.Mode&0o111 {
			return fmt.Errorf("SDK file %q differs from its ownership record", name)
		}
		count++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count != len(pkg.Files) || installation.Len() == 0 {
		return nil, fmt.Errorf("SDK is missing owned files or the install manifest")
	}
	var install installRecord
	if err := parseDocument(installation.Bytes(), &install); err != nil {
		return nil, fmt.Errorf("invalid install manifest: %w", err)
	}
	var build *buildReceipt
	if _, present := pkg.Files[BuildReceiptPath]; present {
		receiptData := receipt.Bytes()
		if verify != nil {
			receiptData, err = verify(receiptData)
			if err != nil {
				return nil, err
			}
		}
		build = new(buildReceipt)
		if err := parseDocument(receiptData, build); err != nil {
			return nil, fmt.Errorf("invalid build receipt: %w", err)
		}
	} else if requireReceipt || install.CompilerTarget != "" {
		return nil, fmt.Errorf("SDK is missing the build receipt")
	}
	if err := projectInstall(pkg, dirs, install, build); err != nil {
		return nil, err
	}
	return pkg, nil
}

func parseDocument(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected data after JSON document")
	}
	return nil
}

func readOwned(ctx context.Context, root *os.Root, name string, limit int64, output io.Writer) (string, fs.FileMode, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return "", 0, err
	}
	if !before.Mode().IsRegular() || before.Size() > limit {
		return "", 0, fmt.Errorf("invalid or oversized owned SDK file %q", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(before, info) || !info.Mode().IsRegular() || info.Size() != before.Size() {
		return "", 0, fmt.Errorf("SDK file %q changed while opening", name)
	}
	hash := sha256.New()
	var writer io.Writer = hash
	if output != nil {
		writer = io.MultiWriter(hash, output)
	}
	count, err := io.Copy(writer, io.LimitReader(contextReader{ctx, file}, info.Size()+1))
	if err != nil {
		return "", 0, err
	}
	if count != info.Size() {
		return "", 0, fmt.Errorf("SDK file %q changed while reading", name)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), info.Mode().Perm(), nil
}

type contextReader struct {
	ctx context.Context
	in  io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(p)
}

func digestValid(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func portableSDKPath(name string) bool {
	if len(name) > 1024 || !fs.ValidPath(name) || name == "." || strings.Count(name, "/") > 31 {
		return false
	}
	for _, item := range strings.Split(name, "/") {
		if strings.HasSuffix(item, ".") || strings.HasSuffix(item, " ") || strings.ContainsAny(item, `<>:"\|?*`) ||
			strings.ContainsFunc(item, unicode.IsControl) {
			return false
		}
		base, _, _ := strings.Cut(strings.ToUpper(item), ".")
		switch strings.TrimRight(base, " ") {
		case "CON", "PRN", "NUL", "AUX", "CONIN$", "CONOUT$", "COM1", "COM2", "COM3", "COM4", "COM5",
			"COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³", "LPT1", "LPT2", "LPT3", "LPT4",
			"LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³":
			return false
		}
	}
	return true
}

// Open verifies the supplied prefix and copies it into a private,
// content-addressed cache. Its caller holds the shared cache lease.
func Open(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string) (*model.PrebuiltPackage, error) {
	return open(ctx, cacheDir, prefix, expectedOwnerSHA, nil)
}

// CacheProtection applies and verifies the registry's platform-specific
// protections on an SDK cache generation.
type CacheProtection struct {
	Seal, Verify, Remove func(directory string) error
}

func OpenProtected(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string, protection CacheProtection) (*model.PrebuiltPackage, error) {
	return open(ctx, cacheDir, prefix, expectedOwnerSHA, &protection)
}

func open(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string, protection *CacheProtection) (_ *model.PrebuiltPackage, resultErr error) {
	pkg, err := Load(ctx, prefix, expectedOwnerSHA)
	if err != nil {
		return nil, err
	}
	base := filepath.Join(cacheDir, "sdk")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(base); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("invalid SDK cache directory %q", base)
	}
	destination := filepath.Join(base, pkg.SHA256)
	release, err := platform.LeaseFile(ctx, destination+".lock", platform.ExclusiveLease)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	if _, err := os.Lstat(destination); err == nil {
		return loadCached(ctx, destination, pkg.SHA256, protection)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	stage, err := os.MkdirTemp(base, ".import-")
	if err != nil {
		return nil, err
	}
	remove := removeStage
	if protection != nil {
		remove = protection.Remove
	}
	defer func() {
		if stage != "" {
			resultErr = errors.Join(resultErr, remove(stage))
		}
	}()
	if err := copyPrefix(ctx, stage, pkg, protection != nil); err != nil {
		return nil, err
	}
	if protection != nil {
		if err := protection.Seal(stage); err != nil {
			return nil, err
		}
	}
	authenticated, err := loadCached(ctx, stage, pkg.SHA256, protection)
	if err != nil {
		return nil, err
	}
	if err := platform.PublishNewDirectory(stage, destination); err != nil {
		return nil, err
	}
	stage = ""
	authenticated.Root = destination
	return authenticated, nil
}

func copyPrefix(ctx context.Context, stage string, pkg *model.PrebuiltPackage, seal bool) error {
	source, err := os.OpenRoot(pkg.Root)
	if err != nil {
		return err
	}
	defer source.Close()
	names := make([]string, 0, len(pkg.Files))
	for name := range pkg.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		file := pkg.Files[name]
		mode := fs.FileMode(0o444) | file.Mode&0o111
		if seal {
			mode |= 0o200
		}
		if err := platform.AtomicWrite(filepath.Join(stage, filepath.FromSlash(name)), mode, func(out io.Writer) error {
			actual, _, err := readOwned(ctx, source, name, maxMemberBytes, out)
			if err == nil && actual != file.SHA256 {
				err = fmt.Errorf("ARTIFACT_UNTRUSTED: SDK file %q changed while copying", name)
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func loadCached(ctx context.Context, destination, expected string, protection *CacheProtection) (*model.PrebuiltPackage, error) {
	pkg, err := Load(ctx, destination, expected)
	if err != nil {
		return nil, err
	}
	if protection != nil {
		if err := protection.Verify(destination); err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %w", err)
		}
		return pkg, nil
	}
	for name := range pkg.Files {
		info, err := os.Lstat(filepath.Join(destination, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: cached SDK file %q is not read-only", name)
		}
	}
	return pkg, nil
}

func removeStage(stage string) error {
	if runtime.GOOS == "windows" {
		if err := filepath.WalkDir(stage, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			return os.Chmod(name, 0o666)
		}); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return platform.RemoveAll(stage)
}
