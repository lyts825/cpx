package registry

import (
	"archive/zip"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	mirrorZIPMaxInput    = 2 << 30
	mirrorZIPMaxIndex    = 16 << 20
	mirrorZIPMaxManifest = 8 << 20
	mirrorZIPMaxMember   = 1 << 30
	mirrorZIPMaxOutput   = 8 << 30
	mirrorZIPMaxRatio    = 256
	mirrorZIPMaxEntries  = 65536
	mirrorZIPMaxPath     = 1024
	mirrorZIPMaxDepth    = 32
	mirrorManifestPath   = ".cpx-mirror.json"
)

type mirrorManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type mirrorManifestDocument struct {
	Format int                  `json:"format"`
	Files  []mirrorManifestFile `json:"files"`
}

type mirrorRange struct {
	offset int64
	data   []byte
}

// Bound central-directory reads before archive/zip allocates its entries. On a
// manifest ZIP, retain the metadata ranges to authenticate them in the same
// sequential pass that calculates the ZIP's raw cache identity.
type mirrorZIPReader struct {
	source  io.ReaderAt
	budget  int
	bounded bool
	capture bool
	ranges  []mirrorRange
}

func (r *mirrorZIPReader) ReadAt(p []byte, off int64) (int, error) {
	if r.bounded {
		if len(p) > r.budget {
			return 0, fmt.Errorf("ZIP metadata exceeds its read limit")
		}
		r.budget -= len(p)
	}
	n, err := r.source.ReadAt(p, off)
	if r.capture && n != 0 {
		r.ranges = append(r.ranges, mirrorRange{offset: off, data: bytes.Clone(p[:n])})
	}
	return n, err
}

func openMirrorZIP(cache, file string) (string, error) {
	dir, err := importMirrorZIP(cache, file)
	if err != nil {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: offline registry ZIP %s: %w", file, err)
	}
	return dir, nil
}

func importMirrorZIP(cache, file string) (string, error) {
	source, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size == 0 || size > mirrorZIPMaxInput {
		return "", fmt.Errorf("expected a regular ZIP file of 1 to %d bytes", int64(mirrorZIPMaxInput))
	}
	return importMirrorReader(cache, source, size)
}

func importMirrorReader(cache string, source io.ReaderAt, size int64) (string, error) {
	input := &mirrorZIPReader{source: source, budget: mirrorZIPMaxIndex, bounded: true, capture: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return "", err
	}
	manifest := mirrorManifestMember(reader.File)
	if manifest == nil {
		// Legacy input has no authenticated list of plaintext hashes. Fix its
		// bytes to a private temporary file before decompression, with one
		// streaming pass and no archive-sized allocation.
		input.ranges = nil
		return importLegacyMirror(cache, source, size)
	}
	layout, err := mirrorLayout(reader.File, size)
	if err != nil {
		return "", err
	}
	input.budget = 2*mirrorZIPMaxManifest + 65536
	manifestData, err := readMirrorManifest(manifest, layout)
	if err != nil {
		return "", err
	}
	digest, err := hashMirrorRanges(source, size, input.ranges)
	if err != nil {
		return "", err
	}
	input.ranges, input.bounded, input.capture = nil, false, false
	members := slices.DeleteFunc(slices.Clone(reader.File), func(file *zip.File) bool { return file == manifest })
	return publishMirror(cache, digest, layout, members, manifestData)
}

func importLegacyMirror(cache string, source io.ReaderAt, size int64) (string, error) {
	snapshot, err := os.CreateTemp("", "cpx-registry-*.zip")
	if err != nil {
		return "", err
	}
	defer os.Remove(snapshot.Name())
	defer snapshot.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(snapshot, hash), io.NewSectionReader(source, 0, size+1))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("ZIP size changed while reading")
	}
	input := &mirrorZIPReader{source: snapshot, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return "", err
	}
	if mirrorManifestMember(reader.File) != nil {
		return "", fmt.Errorf("ZIP manifest changed while reading")
	}
	layout, err := mirrorLayout(reader.File, size)
	if err != nil {
		return "", err
	}
	input.bounded = false
	return publishMirror(cache, fmt.Sprintf("%x", hash.Sum(nil)), layout, reader.File, nil)
}

func hashMirrorRanges(source io.ReaderAt, size int64, ranges []mirrorRange) (string, error) {
	slices.SortFunc(ranges, func(a, b mirrorRange) int { return cmp.Compare(a.offset, b.offset) })
	hash := sha256.New()
	buf := make([]byte, 256<<10)
	reader := io.NewSectionReader(source, 0, size+1)
	for offset := int64(0); ; {
		n, err := reader.Read(buf)
		end := offset + int64(n)
		if end > size {
			return "", fmt.Errorf("ZIP size changed while reading")
		}
		for _, item := range ranges {
			if item.offset >= end {
				break
			}
			left, right := max(offset, item.offset), min(end, item.offset+int64(len(item.data)))
			if right > left && !bytes.Equal(buf[left-offset:right-offset], item.data[left-item.offset:right-item.offset]) {
				return "", fmt.Errorf("ZIP metadata changed at offset %d", left)
			}
		}
		for len(ranges) > 0 && ranges[0].offset+int64(len(ranges[0].data)) <= end {
			ranges = ranges[1:]
		}
		hash.Write(buf[:n])
		offset = end
		if err == io.EOF {
			if offset != size || len(ranges) != 0 {
				return "", fmt.Errorf("ZIP size changed while reading")
			}
			return fmt.Sprintf("%x", hash.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func publishMirror(cache, digest string, layout tree, files []*zip.File, manifest []byte) (string, error) {
	dest := filepath.Join(cache, "mirrors", digest)
	expected := layout
	var err error
	verify := func(dir string) error {
		if expected == nil {
			expected, err = readMirrorEntries(layout, files, "")
			if err != nil {
				return err
			}
		}
		return verifyMirror(dir, expected, files, manifest)
	}
	if manifest == nil {
		expected = nil
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		if err != nil {
			return "", err
		}
		return dest, nil
	}
	create := func(dir string) error {
		expected, err = readMirrorEntries(layout, files, dir)
		if err == nil && manifest != nil {
			err = os.WriteFile(filepath.Join(dir, mirrorManifestPath), manifest, 0o644)
		}
		return err
	}
	if err := publishObject(dest, verify, create); err != nil {
		return "", err
	}
	return dest, nil
}

func mirrorLayout(files []*zip.File, size int64) (tree, error) {
	if len(files) == 0 || len(files) > mirrorZIPMaxEntries {
		return nil, fmt.Errorf("expected 1 to %d ZIP entries", mirrorZIPMaxEntries)
	}
	layout := make(tree)
	seen := make(map[string]bool, len(files))
	names := make(map[string]string)
	type memberRange struct {
		start, end int64
		name       string
	}
	var ranges []memberRange
	var output uint64
	for _, file := range files {
		mode := file.Mode()
		dir := mode.Type() == fs.ModeDir
		if (!dir && !mode.IsRegular()) || file.Flags&1 != 0 {
			return nil, fmt.Errorf("unsupported ZIP entry %q", file.Name)
		}
		name := strings.TrimSuffix(file.Name, "/")
		manifest := name == mirrorManifestPath
		if len(name) > mirrorZIPMaxPath || strings.Count(name, "/") >= mirrorZIPMaxDepth ||
			!portablePath(name) || (!manifest && !validMirrorPath(name, dir)) || (manifest && dir) {
			return nil, fmt.Errorf("invalid registry mirror path %q", file.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate ZIP entry %q", file.Name)
		}
		seen[name] = true
		offset, err := file.DataOffset()
		if err != nil || offset < 0 || offset > size || file.CompressedSize64 > uint64(size-offset) {
			return nil, fmt.Errorf("invalid ZIP storage range for entry %q", file.Name)
		}
		if file.CompressedSize64 != 0 {
			ranges = append(ranges, memberRange{start: offset, end: offset + int64(file.CompressedSize64), name: name})
		}
		if dir && (file.UncompressedSize64 != 0 || file.CRC32 != 0) {
			return nil, fmt.Errorf("ZIP directory %q contains data", file.Name)
		}
		if file.UncompressedSize64 > uint64(mirrorZIPMaxMember) || (manifest && file.UncompressedSize64 > mirrorZIPMaxManifest) {
			return nil, fmt.Errorf("oversized ZIP entry %q", file.Name)
		}
		if file.UncompressedSize64 > file.CompressedSize64*mirrorZIPMaxRatio {
			return nil, fmt.Errorf("ZIP compression ratio exceeds %d at %q", mirrorZIPMaxRatio, file.Name)
		}
		if file.UncompressedSize64 > uint64(mirrorZIPMaxOutput)-output {
			return nil, fmt.Errorf("expanded ZIP exceeds %d bytes at %q", uint64(mirrorZIPMaxOutput), file.Name)
		}
		output += file.UncompressedSize64
		if manifest {
			continue
		}
		entry := treeEntry{Kind: directoryEntry}
		if !dir {
			entry = treeEntry{Kind: fileEntry, Executable: runtime.GOOS != "windows" && mode.Perm()&0o111 != 0}
		}
		if err := reserveMirrorPath(layout, names, name, entry); err != nil {
			return nil, err
		}
	}
	if len(layout) == 0 || output > uint64(size)*mirrorZIPMaxRatio {
		return nil, fmt.Errorf("invalid registry mirror size")
	}
	slices.SortFunc(ranges, func(a, b memberRange) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(ranges); i++ {
		if ranges[i-1].end > ranges[i].start {
			return nil, fmt.Errorf("overlapping ZIP entries %q and %q", ranges[i-1].name, ranges[i].name)
		}
	}
	return layout, nil
}

func mirrorManifestMember(files []*zip.File) *zip.File {
	for _, file := range files {
		if file.Name == mirrorManifestPath {
			return file
		}
	}
	return nil
}

func readMirrorManifest(file *zip.File, layout tree) ([]byte, error) {
	if file == nil {
		return nil, fmt.Errorf("missing ZIP mirror manifest")
	}
	source, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer source.Close()
	data, err := io.ReadAll(io.LimitReader(source, int64(file.UncompressedSize64)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != file.UncompressedSize64 || crc32.ChecksumIEEE(data) != file.CRC32 {
		return nil, fmt.Errorf("invalid ZIP mirror manifest bytes")
	}
	var manifest mirrorManifestDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("invalid ZIP mirror manifest: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF || manifest.Format != 1 || manifest.Files == nil ||
		len(manifest.Files) == 0 && (len(layout) != 1 || layout["registries"].Kind != directoryEntry) {
		return nil, fmt.Errorf("invalid ZIP mirror manifest format")
	}
	for _, file := range manifest.Files {
		entry, ok := layout[file.Path]
		if !ok || entry.Kind != fileEntry || entry.SHA256 != "" || !validDigest(file.SHA256) {
			return nil, fmt.Errorf("invalid ZIP mirror manifest entry %q", file.Path)
		}
		entry.SHA256 = file.SHA256
		layout[file.Path] = entry
	}
	for name, entry := range layout {
		if entry.Kind == fileEntry && entry.SHA256 == "" {
			return nil, fmt.Errorf("ZIP mirror manifest omits %q", name)
		}
	}
	return data, nil
}

func validMirrorPath(name string, dir bool) bool {
	parts := strings.Split(name, "/")
	if len(parts) == 1 {
		return !dir && name == "config.json" || dir && (name == "archives" || name == "ports" || name == "registries" || name == "proofs" || name == "index")
	}
	if (parts[0] == "ports" || parts[0] == "archives") && parts[1] == "sha256" {
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && len(parts[2]) == 2 && strings.Trim(parts[2], "0123456789abcdef") == ""
		case 4:
			if parts[0] == "archives" {
				return !dir && validDigest(parts[3]) && sparseArchivePath(parts[3]) == name
			}
			digest, ok := strings.CutSuffix(parts[3], ".tar.zst")
			return !dir && ok && validDigest(digest) && sparsePortPath(digest) == name
		}
		return false
	}
	switch parts[0] {
	case "index":
		if len(parts) == 2 {
			return dir && len(parts[1]) <= 2 && strings.ToLower(parts[1]) == parts[1]
		}
		if len(parts) != 3 || dir {
			return false
		}
		pkg, ok := strings.CutSuffix(parts[2], ".json")
		return ok && isRegistryName(pkg) && sparseIndexPath(pkg) == name
	case "archives":
		if dir || len(parts) != 2 {
			return false
		}
		for _, suffix := range sourceArchiveSuffixes {
			if digest, ok := strings.CutSuffix(parts[1], suffix); ok {
				return validDigest(digest)
			}
		}
		return validDigest(parts[1])
	case "ports":
		return validDigest(parts[1]) && (len(parts) > 2 || dir)
	case "proofs":
		if parts[1] != "sha256" {
			return false
		}
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && len(parts[2]) == 2 && strings.Trim(parts[2], "0123456789abcdef") == ""
		case 4:
			return !dir && SignatureProofPath(parts[3]) == name
		}
	case "registries":
		if !isRegistryName(parts[1]) {
			return false
		}
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && parts[2] == "snapshots" || !dir && (parts[2] == "index.json" || parts[2] == "signed.json")
		case 4:
			digest, json := strings.CutSuffix(parts[3], ".json")
			return !dir && parts[2] == "snapshots" && json && validDigest(digest)
		}
	}
	return false
}

func reserveMirrorPath(layout tree, names map[string]string, name string, entry treeEntry) error {
	if err := checkPath(names, name); err != nil {
		return err
	}
	if existing, ok := layout[name]; ok {
		if existing.Kind == directoryEntry && entry.Kind == directoryEntry {
			return nil
		}
		return fmt.Errorf("conflicting ZIP entry %q", name)
	}
	if parent := path.Dir(name); parent != "." {
		if err := reserveMirrorPath(layout, names, parent, treeEntry{Kind: directoryEntry}); err != nil {
			return err
		}
	}
	if len(layout) >= mirrorZIPMaxEntries {
		return fmt.Errorf("registry mirror exceeds %d paths", mirrorZIPMaxEntries)
	}
	layout[name] = entry
	return nil
}

func readMirrorEntries(layout tree, files []*zip.File, dir string) (tree, error) {
	for _, name := range layout.names() {
		if dir != "" && layout[name].Kind == directoryEntry {
			if err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(name)), 0o755); err != nil {
				return nil, err
			}
		}
	}
	for _, file := range files {
		if file.Mode().IsDir() {
			continue
		}
		entry := layout[file.Name]
		var destination string
		if dir != "" {
			destination = filepath.Join(dir, filepath.FromSlash(file.Name))
		}
		actual, err := readMirrorEntry(file, destination, fileMode(entry))
		if err != nil {
			return nil, fmt.Errorf("ZIP entry %q: %w", file.Name, err)
		}
		if entry.SHA256 != "" && entry.SHA256 != actual {
			return nil, fmt.Errorf("ZIP mirror manifest SHA-256 differs for %q", file.Name)
		}
		entry.SHA256 = actual
		layout[file.Name] = entry
	}
	return layout, nil
}

func readMirrorEntry(file *zip.File, destination string, mode fs.FileMode) (string, error) {
	source, err := file.Open()
	if err != nil {
		return "", err
	}
	defer source.Close()
	// Read through EOF for the ZIP checksum while bounding actual expansion.
	limited := &io.LimitedReader{R: source, N: int64(file.UncompressedSize64) + 1}
	hash := sha256.New()
	crc := crc32.NewIEEE()
	checksums := io.MultiWriter(hash, crc)
	if destination == "" {
		_, err = io.Copy(checksums, limited)
	} else {
		err = copyRegular(io.TeeReader(limited, checksums), destination, mode)
	}
	if err != nil {
		return "", err
	}
	if limited.N != 1 {
		return "", fmt.Errorf("uncompressed size differs from declared %d bytes", file.UncompressedSize64)
	}
	if crc.Sum32() != file.CRC32 {
		return "", zip.ErrChecksum
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func verifyMirror(dir string, expected tree, files []*zip.File, manifest []byte) error {
	if manifest != nil {
		file, err := openRegular(dir, mirrorManifestPath)
		if err != nil {
			return err
		}
		actual, err := io.ReadAll(io.LimitReader(file, int64(len(manifest))+1))
		file.Close()
		if err != nil || !bytes.Equal(actual, manifest) {
			return fmt.Errorf("cached mirror manifest differs from the original ZIP")
		}
	}
	members := make(map[string]*zip.File, len(files))
	for _, file := range files {
		members[file.Name] = file
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || manifest != nil && name == mirrorManifestPath {
			return err
		}
		want, ok := expected[name]
		if !ok || entry.IsDir() != (want.Kind == directoryEntry) || !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected registry mirror entry %q", name)
		}
		seen++
		if entry.IsDir() {
			return nil
		}
		file, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		executable := runtime.GOOS != "windows" && info.Mode().Perm()&0o111 != 0
		member := members[name]
		if member == nil || !info.Mode().IsRegular() || info.Size() != int64(member.UncompressedSize64) || executable != want.Executable {
			return fmt.Errorf("registry mirror metadata differs for %q", name)
		}
		hash := sha256.New()
		crc := crc32.NewIEEE()
		if _, err := io.Copy(io.MultiWriter(hash, crc), io.LimitReader(file, int64(member.UncompressedSize64)+1)); err != nil {
			return err
		}
		if crc.Sum32() != member.CRC32 || fmt.Sprintf("%x", hash.Sum(nil)) != want.SHA256 {
			return fmt.Errorf("registry mirror content differs for %q", name)
		}
		return nil
	})
	if err == nil && seen != len(expected) {
		return fmt.Errorf("registry mirror is incomplete")
	}
	return err
}
