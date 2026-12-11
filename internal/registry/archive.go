package registry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

var sourceArchiveSuffixes = []string{".zip", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst", ".tar"}

type extractor struct {
	directory string
	strip     int
	prefix    [2]string
	entries   tree
	names     map[string]string
	output    int64
}

func extractArchive(archive, stage string, strip int, archiveSHA, treeSHA string) error {
	return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, false, nil)
}

// The layout hook selects an authenticated archive's root before any links
// are resolved or materialized.
func extractArchiveWithLayout(archive, stage string, strip int, archiveSHA, treeSHA string, plainTar bool, layout func(*extractor) error) error {
	if strip < 0 || strip > 2 {
		return fmt.Errorf("invalid strip-components %d", strip)
	}
	file, err := openRegular(filepath.Dir(archive), filepath.Base(archive))
	if err != nil {
		return err
	}
	defer file.Close()
	actual, size, err := hashSourceArchive(file)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	if actual != archiveSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive changed before extraction: expected %s, got %s", archiveSHA, actual)
	}
	var magic [6]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: unreadable archive signature: %w", err)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), strip: strip, entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	switch {
	case bytes.HasPrefix(magic[:], []byte("PK\x03\x04")) || bytes.HasPrefix(magic[:], []byte("PK\x05\x06")):
		err = x.readZIP(file, size)
	default:
		err = x.readArchiveTar(io.NewSectionReader(file, 0, size), magic, plainTar)
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	if layout != nil {
		if err := layout(&x); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
		}
	}
	if err := x.materializeLinks(treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

func (x *extractor) archivePath(raw string, directory bool) (string, error) {
	name := raw
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if directory {
		name = strings.TrimSuffix(name, "/")
		if name == "." || name == "" && raw == "./" {
			return "", nil
		}
	}
	if len(name) > 1024 || strings.Count(name, "/") >= 64 || !portablePath(name) {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	for i := range x.strip {
		prefix, remaining, present := strings.Cut(name, "/")
		if !present && !directory {
			return "", fmt.Errorf("strip-components = %d requires %d common directory components: %q", x.strip, x.strip, raw)
		}
		if x.prefix[i] == "" {
			x.prefix[i] = prefix
		} else if prefix != x.prefix[i] {
			return "", fmt.Errorf("strip-components = %d requires a common directory prefix, found %q and %q", x.strip, x.prefix[i], prefix)
		}
		if !present {
			return "", nil
		}
		name = remaining
	}
	return name, nil
}

func writeSourceTreeRecord(stage string, logical tree) error {
	data, err := json.Marshal(logical)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, "tree.json"), data, 0o644)
}

func (x *extractor) reserve(name string, entry treeEntry) error {
	if name == "" && entry.Kind == directoryEntry {
		return nil
	}
	if err := checkPath(x.names, name); err != nil {
		return err
	}
	if existing, ok := x.entries[name]; ok {
		if entry.Kind == directoryEntry && existing.Kind == directoryEntry {
			return nil
		}
		return fmt.Errorf("conflicting archive entry %q", name)
	}
	if parent := path.Dir(name); parent != "." {
		if err := x.reserve(parent, treeEntry{Kind: directoryEntry}); err != nil {
			return err
		}
	}
	if len(x.entries) >= maxSourceArchiveEntries {
		return fmt.Errorf("source archive exceeds %d entries", maxSourceArchiveEntries)
	}
	if entry.Kind == directoryEntry {
		if err := os.Mkdir(x.path(name), 0o755); err != nil {
			return x.creationError(name, err)
		}
	}
	x.entries[name] = entry
	return nil
}

func (x *extractor) path(name string) string {
	return filepath.Join(x.directory, filepath.FromSlash(name))
}

func (x *extractor) creationError(name string, err error) error {
	info, statErr := os.Lstat(x.path(name))
	if statErr == nil {
		for _, existing := range x.entries.names() {
			if existing == name {
				continue
			}
			other, err := os.Lstat(x.path(existing))
			if err == nil && os.SameFile(info, other) {
				return fmt.Errorf("path name collision between %q and %q", existing, name)
			}
		}
	}
	return fmt.Errorf("create archive path %q: %w", name, err)
}

func (x *extractor) writeFile(name string, contents io.Reader, executable bool) error {
	entry := treeEntry{Kind: fileEntry, Executable: executable}
	if err := x.reserve(name, entry); err != nil {
		return err
	}
	hash := sha256.New()
	if err := copyRegular(io.TeeReader(contents, hash), x.path(name), fileMode(entry)); err != nil {
		return x.creationError(name, err)
	}
	entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
	x.entries[name] = entry
	return nil
}

func (x *extractor) readZIP(file *os.File, size int64) error {
	input := &mirrorZIPReader{source: file, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return err
	}
	input.bounded = false
	for _, entry := range reader.File {
		mode := entry.Mode()
		name, err := x.archivePath(entry.Name, mode.IsDir())
		if err != nil {
			return err
		}
		switch {
		case mode.IsDir():
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case mode.IsRegular(), mode&os.ModeSymlink != 0:
			err = x.readZIPFile(entry, name)
		default:
			err = fmt.Errorf("unsupported ZIP entry %q", entry.Name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (x *extractor) readZIPFile(entry *zip.File, name string) error {
	if entry.UncompressedSize64 > uint64(maxSourceArchiveFile) {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	if entry.Mode().IsRegular() {
		if err := x.chargeOutput(name, int64(entry.UncompressedSize64)); err != nil {
			return err
		}
	}
	file, err := entry.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	if entry.Mode().IsRegular() {
		return x.writeFile(name, file, entry.Mode().Perm()&0o111 != 0)
	}
	const maxLinkText = 1 << 16
	data, err := io.ReadAll(io.LimitReader(file, maxLinkText+1))
	if err != nil {
		return err
	}
	if len(data) > maxLinkText {
		return fmt.Errorf("ZIP link target is too long: %q", name)
	}
	return x.reserve(name, treeEntry{Kind: symlinkEntry, Target: string(data)})
}

func (x *extractor) readTar(source io.Reader) error {
	decoded := &tarStream{source: source, limit: maxSourceArchiveDecoded}
	reader := tar.NewReader(decoded)
	globalHeaders := 0
	for {
		start := decoded.read
		header, err := reader.Next()
		if err == io.EOF {
			// archive/tar also returns EOF for zero or one end records.
			if decoded.read-start < 1024 || decoded.tailZeros < 1024 {
				return fmt.Errorf("tar archive is missing its end marker: %w", io.ErrUnexpectedEOF)
			}
			return decoded.checkPadding()
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// archive/tar consumes these records through the decoded byte budget.
			// Their pseudo-paths do not participate in the materialized source tree.
			globalHeaders++
			if globalHeaders > maxSourceArchiveEntries {
				return fmt.Errorf("tar exceeds %d PAX global headers", maxSourceArchiveEntries)
			}
			if err := validateGlobalPAX(header.PAXRecords); err != nil {
				return err
			}
			continue
		}
		name, err := x.archivePath(header.Name, header.Typeflag == tar.TypeDir)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case tar.TypeReg, tar.TypeRegA:
			if err := x.chargeOutput(name, header.Size); err != nil {
				return err
			}
			err = x.writeFile(name, reader, header.Mode&0o111 != 0)
		case tar.TypeSymlink:
			err = x.reserve(name, treeEntry{Kind: symlinkEntry, Target: header.Linkname})
		case tar.TypeLink:
			target, pathErr := x.archivePath(header.Linkname, false)
			if pathErr != nil {
				return pathErr
			}
			err = x.reserve(name, treeEntry{Kind: hardlinkEntry, Target: target})
		default:
			err = fmt.Errorf("unsupported tar entry %q (type %q)", header.Name, header.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

func validateGlobalPAX(records map[string]string) error {
	// archive/tar omits PAXRecords if merging a malformed standard field fails.
	if records == nil {
		return fmt.Errorf("invalid PAX global metadata: %w", tar.ErrHeader)
	}
	if records["path"] != "" || records["linkpath"] != "" || records["size"] != "" {
		return fmt.Errorf("PAX global metadata cannot set file paths or sizes")
	}
	for key, value := range records {
		if value != "" && strings.HasPrefix(key, "GNU.sparse.") {
			return fmt.Errorf("PAX global metadata cannot set sparse file layout")
		}
	}
	return nil
}

func (x *extractor) materializeLinks(expected string) error {
	resolved, err := x.entries.resolveLinks()
	if err != nil {
		return err
	}
	for _, name := range x.entries.names() {
		if x.entries[name].Kind != hardlinkEntry {
			continue
		}
		target := resolved[name]
		if err := x.chargeLinkedFile(name, target); err != nil {
			return err
		}
		x.entries[name] = x.entries[target]
		if err := os.Link(x.path(target), x.path(name)); err != nil {
			if err := x.copyFile(name, target, x.entries[target]); err != nil {
				return err
			}
		}
		delete(resolved, name)
	}
	if actual := treeDigest(x.entries); expected != "" && actual != expected {
		return fmt.Errorf("source tree SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	if runtime.GOOS == "windows" {
		visible, copies, err := x.entries.copyLayout(resolved)
		if err != nil {
			return err
		}
		for _, name := range visible.names() {
			if visible[name].Kind == directoryEntry && x.entries[name].Kind != directoryEntry {
				if err := os.Mkdir(x.path(name), 0o755); err != nil {
					return x.creationError(name, err)
				}
			}
			if source, ok := copies[name]; ok {
				if err := x.chargeLinkedFile(name, source); err != nil {
					return err
				}
				if err := x.copyFile(name, source, visible[name]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, name := range x.entries.names() {
		if link := x.entries[name]; link.Kind == symlinkEntry {
			if err := os.Symlink(link.Target, x.path(name)); err != nil {
				return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %q -> %q: %w", name, link.Target, err)
			}
		}
	}
	return nil
}

func (x *extractor) chargeLinkedFile(name, target string) error {
	info, err := os.Stat(x.path(target))
	if err != nil {
		return err
	}
	return x.chargeOutput(name, info.Size())
}

func (x *extractor) chargeOutput(name string, size int64) error {
	if size < 0 || size > maxSourceArchiveFile {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	if size > maxSourceArchiveOutput-x.output {
		return fmt.Errorf("source archive expands beyond %d bytes at %q", int64(maxSourceArchiveOutput), name)
	}
	x.output += size
	return nil
}

func (x *extractor) copyFile(destination, source string, entry treeEntry) error {
	file, err := openRegular(x.directory, filepath.FromSlash(source))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := copyRegular(file, x.path(destination), fileMode(entry)); err != nil {
		return x.creationError(destination, err)
	}
	return nil
}
