// Package bundle publishes relocatable application distributions.
package bundle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"cpx/internal/build"
	platformfs "cpx/internal/platform"
	"cpx/internal/toolchain"
)

type binaryInfo struct {
	imports   []string
	search    []string
	identity  string
	glibc     string
	signature bool
}

type bundledFile struct {
	Path          string   `json:"path"`
	SHA256        string   `json:"sha256"`
	Kind          string   `json:"kind,omitempty"`
	Imports       []string `json:"imports,omitempty"`
	SystemImports []string `json:"system_imports,omitempty"`
	RequiredGLIBC string   `json:"required_glibc,omitempty"`
	CodeSignature bool     `json:"code_signature_present,omitempty"`
	source        string
	info          binaryInfo
	mode          os.FileMode
	asset         *bundleAssetSource
}

type distribution struct {
	Format    int           `json:"format"`
	Target    string        `json:"target"`
	Profile   string        `json:"profile"`
	Toolchain string        `json:"toolchain"`
	Status    string        `json:"status"`
	Entry     string        `json:"entry"`
	Files     []bundledFile `json:"files"`
}

type inputFile struct {
	path string
	root string
}

type closure struct {
	target      platform
	manifest    distribution
	products    map[string][]inputFile
	runtimes    map[string][]inputFile
	files       map[string]*bundledFile
	binaries    map[string]*bundledFile
	byName      map[string]*bundledFile
	pending     []*bundledFile
	usesRuntime bool
}

// Create assembles a distribution and returns the absolute path to its executable.
func Create(root, target string, product build.Product, tools *toolchain.Tools) (string, error) {
	file, release, err := CreateLeasedContext(context.Background(), root, target, product, tools)
	if err != nil {
		return "", err
	}
	return file, release()
}

// CreateLeasedContext publishes a distribution and prevents another publisher
// from replacing it until its consumer calls release.
func CreateLeasedContext(ctx context.Context, root, target string, product build.Product, tools *toolchain.Tools) (_ string, release func() error, resultErr error) {
	p, err := platformFor(target)
	if err != nil {
		return "", nil, err
	}
	if tools == nil || tools.Target != "" && tools.Target != target {
		return "", nil, fmt.Errorf("bundle: toolchain does not match target %q", target)
	}
	if !validLeaf(product.Name) || strings.HasPrefix(strings.ToLower(product.Name), ".cpx-") {
		return "", nil, fmt.Errorf("bundle: invalid application name %q", product.Name)
	}
	profile := product.Profile
	if profile == "" {
		profile = "debug"
	}
	if !validLeaf(profile) || strings.HasPrefix(strings.ToLower(profile), ".cpx-") {
		return "", nil, fmt.Errorf("bundle: invalid profile %q", profile)
	}
	name := filepath.Base(product.Path)
	if !validLeaf(name) || p == windows && (strings.EqualFold(name, "bundle.json") || strings.EqualFold(name, "sbom.spdx.json")) {
		return "", nil, fmt.Errorf("bundle: invalid executable name %q", name)
	}
	if p == linux {
		name = path.Join("bin", name)
	}
	state := &closure{
		target:   p,
		manifest: distribution{Format: 1, Target: target, Profile: profile, Toolchain: tools.ID, Status: "built", Entry: name},
		products: make(map[string][]inputFile), runtimes: make(map[string][]inputFile),
		files: make(map[string]*bundledFile), binaries: make(map[string]*bundledFile),
		byName: make(map[string]*bundledFile),
	}
	if target == platformfs.MSVCTarget && product.CRT == "MDd" {
		state.manifest.Status = "local-debug"
		local := *tools
		local.RuntimeDirs = append(slices.Clone(tools.RuntimeDirs), tools.DebugRuntimeDirs...)
		tools = &local
	}
	base, releaseDist, err := distributionPath(ctx, root, target, profile)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, releaseDist())
		}
	}()
	dest := filepath.Join(base, product.Name)
	releaseProduct, err := publish(ctx, base, product.Name, func(stage string) error {
		if err := state.collect(root, product, tools); err != nil {
			return err
		}
		return state.write(ctx, stage, product)
	})
	if err != nil {
		return "", nil, fmt.Errorf("publish bundle %s: %w", dest, err)
	}
	return filepath.Join(dest, filepath.FromSlash(name)), func() error {
		return errors.Join(releaseProduct(), releaseDist())
	}, nil
}

// RunEnvironment removes host library search overrides from the child process.
func RunEnvironment(env []string, target string) []string {
	p, _ := platformFor(target)
	result := make([]string, 0, len(env))
	var root string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch p {
		case windows:
			if strings.EqualFold(key, "SystemRoot") {
				root = value
			}
			if strings.EqualFold(key, "PATH") {
				continue
			}
		case linux:
			switch key {
			case "LD_LIBRARY_PATH", "LD_PRELOAD", "LD_AUDIT":
				continue
			}
		}
		result = append(result, entry)
	}
	if p == windows {
		result = append(result, "PATH="+systemSearchPath(root))
	}
	return result
}

func (c *closure) collect(root string, product build.Product, tools *toolchain.Tools) error {
	// A local Linux toolchain may select the host's shared C++ runtime.
	// Keep those imports explicit in the manifest, and never apply this
	// exception to a release toolchain or an arbitrary host library.
	system := c.target.isSystem
	if c.target == linux && tools.HostGNU() {
		system = func(name string) bool {
			switch name {
			case "libstdc++.so.6", "libgcc_s.so.1", "libc++.so.1", "libc++abi.so.1", "libunwind.so.1":
				return true
			}
			return c.target.isSystem(name)
		}
	}
	appInput := inputFile{path: product.Path, root: filepath.Dir(product.Path)}
	if c.target == wasi {
		if len(product.RuntimeFiles) != 0 || !strings.HasSuffix(c.manifest.Entry, ".wasm") {
			return fmt.Errorf("TARGET_UNSUPPORTED: WASI bundle requires a command module without native libraries")
		}
		for _, suffix := range []string{"", ".json"} {
			in := inputFile{path: product.Path + suffix, root: appInput.root}
			name, err := in.regular()
			if err != nil {
				return err
			}
			file, err := newBundledFile(name)
			if err != nil {
				return err
			}
			file.Path = c.manifest.Entry + suffix
			file.mode = 0644
			c.files[c.target.key(file.Path)] = file
		}
	} else if _, err := c.addBinary(c.manifest.Entry, appInput, true); err != nil {
		return err
	}
	for _, filename := range product.RuntimeFiles {
		input := inputFile{path: filename, root: filepath.Dir(filename)}
		base := filepath.Base(filename)
		if !validLeaf(base) || system(base) {
			return fmt.Errorf("declared runtime %q would occupy a reserved or invalid name", filename)
		}
		name := c.runtimePath(base)
		file, err := c.addBinary(name, input, false)
		if err != nil {
			return err
		}
		c.indexProduct(base, input)
		if file.info.identity != "" {
			identity := path.Base(file.info.identity)
			if !validLeaf(identity) || system(identity) {
				return fmt.Errorf("runtime %s declares a reserved or invalid identity %q", filename, file.info.identity)
			}
			c.indexProduct(identity, input)
		}
	}
	if err := c.indexRuntimes(tools); err != nil {
		return err
	}
	for i := 0; i < len(c.pending); i++ {
		file := c.pending[i]
		if err := c.target.validateBaseline(file, tools.CompilerTarget); err != nil {
			return err
		}
		if err := c.target.validateSearch(file); err != nil {
			return err
		}
		for _, dependency := range file.info.imports {
			if system(dependency) {
				if !c.target.isSystem(dependency) {
					c.manifest.Status = "local-toolchain"
				}
				file.SystemImports = append(file.SystemImports, dependency)
				continue
			}
			if err := c.resolve(dependency, file); err != nil {
				return fmt.Errorf("%s imports %q: %w", file.source, dependency, err)
			}
			file.Imports = append(file.Imports, dependency)
		}
	}
	for _, filename := range product.LicenseFiles {
		if err := c.addLicense("project", filename, filepath.Dir(filename), projectLicensePath(root, filename)); err != nil {
			return err
		}
	}
	if c.usesRuntime && len(tools.LicenseFiles) == 0 {
		return fmt.Errorf("toolchain %q supplies runtime libraries without declared license files", tools.ID)
	}
	for _, filename := range tools.LicenseFiles {
		relative, err := filepath.Rel(tools.Root, filename)
		if err != nil || !filepath.IsLocal(relative) {
			return fmt.Errorf("toolchain license %q is outside %q", filename, tools.Root)
		}
		if err := c.addLicense("toolchain", filename, tools.Root, relative); err != nil {
			return err
		}
	}
	return nil
}

func (c *closure) runtimePath(name string) string {
	if c.target == windows {
		return name
	}
	return path.Join("lib", name)
}

func (c *closure) indexProduct(name string, file inputFile) {
	key := c.target.key(name)
	c.products[key] = append(c.products[key], file)
}

func (c *closure) indexRuntimes(tools *toolchain.Tools) error {
	for _, dir := range tools.RuntimeDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read declared runtime directory %q: %w", dir, err)
		}
		root := dir
		if tools.Root != "" && within(tools.Root, dir) {
			root = tools.Root
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !validLeaf(name) {
				continue
			}
			key := c.target.key(name)
			c.runtimes[key] = append(c.runtimes[key], inputFile{path: filepath.Join(dir, name), root: root})
		}
	}
	return nil
}

func (c *closure) resolve(dependency string, from *bundledFile) error {
	name, layout, err := c.target.location(dependency, from)
	if err != nil {
		return err
	}
	key := c.target.key(name)
	products, runtimes := c.products[key], c.runtimes[key]
	if len(products)+len(runtimes) == 0 {
		return errors.New("missing from declared product and toolchain runtime files")
	}
	for _, file := range products {
		if _, err := c.addBinary(layout, file, false); err != nil {
			return err
		}
	}
	for _, file := range runtimes {
		if _, err := c.addBinary(layout, file, false); err != nil {
			return err
		}
	}
	c.usesRuntime = c.usesRuntime || len(products) == 0
	return nil
}

func (c *closure) addBinary(name string, input inputFile, isApp bool) (*bundledFile, error) {
	filename, err := input.regular()
	if err != nil {
		return nil, err
	}
	file, err := newBundledFile(filename)
	if err != nil {
		return nil, err
	}
	file.Path = name
	key := c.target.key(name)
	if previous := c.files[key]; previous != nil {
		if previous.Path == c.manifest.Entry {
			return nil, fmt.Errorf("runtime %s conflicts with the entry point in %s", filename, previous.source)
		}
		return previous, sameContent(previous, file)
	}
	base := c.target.key(path.Base(name))
	if previous := c.byName[base]; previous != nil {
		if err := sameContent(previous, file); err != nil {
			return nil, err
		}
	}
	if previous := c.binaries[filename]; previous != nil && previous.SHA256 == file.SHA256 {
		file.info = previous.info
	} else {
		file.info, err = c.target.inspect(filename, isApp)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", filename, err)
		}
	}
	file.RequiredGLIBC, file.CodeSignature = file.info.glibc, file.info.signature
	if isApp && c.target != windows {
		file.mode = 0o755
	}
	c.files[key] = file
	c.byName[base] = file
	c.binaries[filename] = file
	c.pending = append(c.pending, file)
	return file, nil
}

func (c *closure) addLicense(namespace, filename, sourceRoot, relative string) error {
	regular, err := (inputFile{path: filename, root: sourceRoot}).regular()
	if err != nil {
		return err
	}
	file, err := newBundledFile(regular)
	if err != nil {
		return err
	}
	if relative == "" {
		relative = filepath.Join("external", file.SHA256, filepath.Base(filename))
	}
	if !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("invalid license path %q", relative)
	}
	file.Path = path.Join("licenses", namespace, filepath.ToSlash(relative))
	key := c.target.key(file.Path)
	if previous := c.files[key]; previous != nil {
		return sameContent(previous, file)
	}
	c.files[key] = file
	return nil
}

func (c *closure) write(ctx context.Context, dir string, product build.Product) (resultErr error) {
	assetRoots := make(map[string]*os.Root)
	defer func() {
		for _, root := range assetRoots {
			resultErr = errors.Join(resultErr, root.Close())
		}
	}()
	if err := c.collectAssets(ctx, product.Assets, assetRoots); err != nil {
		return err
	}
	if err := c.validateBundleDirectories(); err != nil {
		return err
	}
	paths := make([]string, 0, len(c.files))
	for name := range c.files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := c.files[name]
		if err := file.copyTo(dir); err != nil {
			return err
		}
		c.manifest.Files = append(c.manifest.Files, *file)
	}
	if err := c.addSBOM(ctx, dir, product.SBOM); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c.manifest, "", "  ")
	if err != nil {
		return err
	}
	manifest, err := os.OpenFile(filepath.Join(dir, "bundle.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err = manifest.Write(append(data, '\n')); err != nil {
		return errors.Join(err, manifest.Close())
	}
	return errors.Join(manifest.Sync(), manifest.Close())
}

func (file *bundledFile) copyTo(dir string) error {
	dest := filepath.Join(dir, filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	open := func() (*os.File, error) { return os.Open(file.source) }
	if file.asset != nil {
		open = file.asset.open
	}
	source, err := open()
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("bundle input %s is not a regular file", file.source)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, file.mode)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, hash), source)
	if err == nil {
		err = out.Chmod(file.mode)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("bundle input changed while reading %s", file.source)
	}
	return nil
}

func (input inputFile) regular() (string, error) {
	filename, err := platformfs.CanonicalPath(input.path)
	if err != nil {
		return "", err
	}
	root, err := platformfs.CanonicalPath(input.root)
	if err != nil {
		return "", err
	}
	if !within(root, filename) {
		return "", fmt.Errorf("bundle input %s resolves outside declared directory %s", input.path, root)
	}
	info, err := os.Stat(filename)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("bundle input %s is not a regular file", filename)
	}
	return filename, nil
}

func newBundledFile(filename string) (*bundledFile, error) {
	source, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return readBundledFile(source, filename)
}

func readBundledFile(source *os.File, filename string) (*bundledFile, error) {
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("bundle input %s is not a regular file", filename)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, source); err != nil {
		return nil, err
	}
	return &bundledFile{SHA256: hex.EncodeToString(hash.Sum(nil)), source: filename, mode: info.Mode().Perm()}, nil
}

func sameContent(first, second *bundledFile) error {
	if first.SHA256 != second.SHA256 {
		return fmt.Errorf("conflicting bundle name %q: %s (%s) and %s (%s)", first.Path, first.source, first.SHA256, second.source, second.SHA256)
	}
	return nil
}

func within(root, filename string) bool {
	relative, err := filepath.Rel(root, filename)
	return err == nil && filepath.IsLocal(relative)
}

func projectLicensePath(root, license string) string {
	// Registry sources live at sources/<host OS>/<verified tree SHA-256>/tree.
	// An explicit license-file can reside under a nested directory.
	for tree := filepath.Dir(license); tree != filepath.Dir(tree); tree = filepath.Dir(tree) {
		identity := filepath.Dir(tree)
		if filepath.Base(tree) == "tree" && filepath.Base(filepath.Dir(filepath.Dir(identity))) == "sources" {
			encoded := filepath.Base(identity)
			if digest, err := hex.DecodeString(encoded); err == nil && len(digest) == sha256.Size {
				rel, err := filepath.Rel(tree, license)
				if err == nil && filepath.IsLocal(rel) {
					return filepath.Join("registry", encoded, rel)
				}
			}
		}
	}
	if relative, err := filepath.Rel(root, license); err == nil && filepath.IsLocal(relative) {
		return filepath.Join("local", relative)
	}
	return ""
}

func validLeaf(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.IsLocal(name) &&
		!strings.ContainsAny(name, "/\\:\x00<>\"|?*") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}
