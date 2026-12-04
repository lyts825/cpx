package actioncache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/platform"

	"github.com/gofrs/flock"
)

const digestPrefix = "sha256:"

var errConflictingOutputs = errors.New("action cache isolated the key because executions produced different outputs")

type store struct {
	dir string
}

type stage struct {
	dir     string
	outputs []string
	scan    string
	depfile string
}

type actionStage struct {
	stage
	destinations []string
	prepare      func() error
}

func (s *actionStage) ensure() error {
	if s.dir != "" {
		return nil
	}
	if s.prepare != nil {
		if err := s.prepare(); err != nil {
			return err
		}
	}
	staged, err := newStage(s.destinations)
	if err != nil {
		return err
	}
	s.stage = staged
	return nil
}

func (s *actionStage) clear() error {
	if s.dir == "" {
		return nil
	}
	return s.stage.clear()
}

func (s *actionStage) cleanup() {
	if s.dir != "" {
		_ = platform.RemoveAll(s.dir)
	}
}

type manifestEntry struct {
	Name   string
	Mode   uint32
	Digest string
}

type outputManifest struct {
	Key     string
	Outputs []manifestEntry
}

type actionMapping struct {
	Key      string
	Manifest string
}

func fingerprint(domain string, value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var size [8]byte
	hash := sha256.New()
	binary.BigEndian.PutUint64(size[:], uint64(len(domain)))
	hash.Write(size[:])
	io.WriteString(hash, domain)
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	hash.Write(size[:])
	hash.Write(data)
	return digestPrefix + hex.EncodeToString(hash.Sum(nil))
}

func bytesDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return digestPrefix + hex.EncodeToString(sum[:])
}

func validDigest(value string) bool {
	if len(value) != len(digestPrefix)+sha256.Size*2 || value[:len(digestPrefix)] != digestPrefix {
		return false
	}
	for _, char := range value[len(digestPrefix):] {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func digestName(digest string) string {
	return digest[len(digestPrefix):]
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !stat.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return digestPrefix + hex.EncodeToString(hash.Sum(nil)), nil
}

func (s store) lease(ctx context.Context, shared bool) (*flock.Flock, error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(s.dir, "action-store.lock"))
	var ok bool
	var err error
	if shared {
		ok, err = lock.TryRLockContext(ctx, lockInterval)
	} else {
		ok, err = lock.TryLockContext(ctx, lockInterval)
	}
	if err != nil || !ok {
		lock.Close()
		return nil, fmt.Errorf("lease action cache: %w", errors.Join(err, ctx.Err()))
	}
	return lock, nil
}

func (s store) lock(ctx context.Context, key string) (*flock.Flock, error) {
	dir := filepath.Join(s.dir, "leases", "actions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, digestName(key)+".lock"))
	ok, err := lock.TryLockContext(ctx, lockInterval)
	if err != nil || !ok {
		lock.Close()
		return nil, fmt.Errorf("lock action %s: %w", key, errors.Join(err, ctx.Err()))
	}
	return lock, nil
}

func newStage(outputs []string) (stage, error) {
	dir := filepath.Dir(outputs[0])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return stage{}, err
	}
	dir, err := os.MkdirTemp(dir, ".a-")
	if err != nil {
		return stage{}, err
	}
	staged := stage{dir: dir, scan: filepath.Join(dir, "scan.d"), depfile: filepath.Join(dir, "compile.d")}
	for i, path := range outputs {
		parent := filepath.Join(dir, fmt.Sprint(i))
		if err := os.Mkdir(parent, 0o755); err != nil {
			os.RemoveAll(dir)
			return stage{}, err
		}
		staged.outputs = append(staged.outputs, filepath.Join(parent, filepath.Base(path)))
	}
	return staged, nil
}

func (s stage) clearOutputs() error {
	for _, path := range s.outputs {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s stage) clear() error {
	for _, path := range []string{s.scan, s.depfile} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return s.clearOutputs()
}

func (s stage) install(outputs []string) error {
	// Check every declared output before materializing any of them.
	modes := make([]os.FileMode, len(s.outputs))
	for i, in := range s.outputs {
		stat, err := os.Lstat(in)
		if err != nil {
			return fmt.Errorf("missing action output %s: %w", outputs[i], err)
		}
		if !stat.Mode().IsRegular() {
			return fmt.Errorf("invalid action output %s", outputs[i])
		}
		modes[i] = stat.Mode().Perm()
	}
	for i, out := range outputs {
		if err := copyFile(s.outputs[i], out, modes[i], ""); err != nil {
			return fmt.Errorf("materialize action output %s: %w", out, err)
		}
	}
	return nil
}

func (s store) actionPath(key string) string {
	return filepath.Join(s.dir, "actions", "sha256", digestName(key)+".json")
}

func (s store) conflictPath(key string) string {
	return filepath.Join(s.dir, "actions", "conflicts", digestName(key)+".json")
}

func (s store) conflicted(key string) bool {
	_, err := os.Stat(s.conflictPath(key))
	return !errors.Is(err, os.ErrNotExist)
}

func (s store) discoveryPath(key string) string {
	return filepath.Join(s.dir, "discovery", "sha256", digestName(key)+".json")
}

func (s store) objectPath(digest string) string {
	short := digestName(digest)
	return filepath.Join(s.dir, "action-cas", "sha256", short[:2], short)
}

func (s store) mapping(key string) (outputManifest, bool) {
	var m actionMapping
	if !readJSON(s.actionPath(key), &m) || m.Key != key || !validDigest(m.Manifest) {
		return outputManifest{}, false
	}
	var manifest outputManifest
	if !s.readObject(m.Manifest, &manifest) || manifest.Key != key || len(manifest.Outputs) == 0 {
		return outputManifest{}, false
	}
	for _, entry := range manifest.Outputs {
		if !validDigest(entry.Digest) || entry.Name == "" || filepath.Base(entry.Name) != entry.Name || entry.Mode&^0o777 != 0 {
			return outputManifest{}, false
		}
	}
	return manifest, true
}

func (s store) matchOutputs(key string, outputs []string) (outputManifest, bool) {
	manifest, ok := s.mapping(key)
	if !ok || len(manifest.Outputs) != len(outputs) {
		return outputManifest{}, false
	}
	for i, out := range outputs {
		if filepath.Base(out) != manifest.Outputs[i].Name {
			return outputManifest{}, false
		}
	}
	return manifest, true
}

func (s store) verifyOutputs(manifest outputManifest) bool {
	for _, entry := range manifest.Outputs {
		if !verifiedFile(s.objectPath(entry.Digest), entry.Digest) {
			return false
		}
	}
	return true
}

func (s store) restore(manifest outputManifest, outputs []string) bool {
	for i, out := range outputs {
		entry := manifest.Outputs[i]
		if err := copyFile(s.objectPath(entry.Digest), out, os.FileMode(entry.Mode), entry.Digest); err != nil {
			return false
		}
	}
	return true
}

func (s store) publish(key string, outputs []string) (outputManifest, error) {
	manifest := outputManifest{Key: key}
	for _, out := range outputs {
		stat, err := os.Lstat(out)
		if err != nil {
			return outputManifest{}, err
		}
		if !stat.Mode().IsRegular() {
			return outputManifest{}, fmt.Errorf("cannot cache non-file output %s", out)
		}
		digest, err := fileDigest(out)
		if err != nil {
			return outputManifest{}, err
		}
		object := s.objectPath(digest)
		if !verifiedFile(object, digest) {
			if err := copyFile(out, object, 0o644, digest); err != nil {
				return outputManifest{}, fmt.Errorf("publish action content %s: %w", digest, err)
			}
		}
		manifest.Outputs = append(manifest.Outputs, manifestEntry{
			Name: filepath.Base(out), Mode: uint32(stat.Mode().Perm()), Digest: digest,
		})
	}
	if previous, ok := s.mapping(key); ok && !slices.Equal(previous.Outputs, manifest.Outputs) {
		if err := writeJSON(s.conflictPath(key), []outputManifest{previous, manifest}); err != nil {
			return outputManifest{}, err
		}
		return outputManifest{}, errConflictingOutputs
	}
	digest, err := s.writeObject(manifest)
	if err != nil {
		return outputManifest{}, err
	}
	return manifest, writeJSON(s.actionPath(key), actionMapping{Key: key, Manifest: digest})
}

func (s store) discovered(key string) []fileInput {
	var mapping actionMapping
	if !readJSON(s.discoveryPath(key), &mapping) || mapping.Key != key || !validDigest(mapping.Manifest) {
		return nil
	}
	// Bind the depfile evidence to its declared input and directory snapshot.
	// The object digest detects edits and partial writes before use.
	var record discoveryRecord
	if !s.readObject(mapping.Manifest, &record) || record.Key != key || len(record.Reads) == 0 {
		return nil
	}
	return record.Reads
}

type discoveryRecord struct {
	Key   string
	Reads []fileInput
}

func (s store) finish(a Action, preliminary string, result Result, value evidence) error {
	if a.Scan != nil && (result.Scanned || !result.Hit) {
		digest, err := s.writeObject(discoveryRecord{Key: preliminary, Reads: value.Reads})
		if err != nil {
			return err
		}
		if err := writeJSON(s.discoveryPath(preliminary), actionMapping{Key: preliminary, Manifest: digest}); err != nil {
			return err
		}
	}
	return s.record(a, result, value)
}

func (s store) readObject(digest string, value any) bool {
	data, err := os.ReadFile(s.objectPath(digest))
	return err == nil && bytesDigest(data) == digest && json.Unmarshal(data, value) == nil
}

func (s store) writeObject(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := bytesDigest(data)
	path := s.objectPath(digest)
	if verifiedFile(path, digest) {
		return digest, nil
	}
	return digest, platform.WriteFile(path, data, 0o644)
}

func verifiedFile(path, want string) bool {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return false
	}
	digest, err := fileDigest(path)
	return err == nil && digest == want
}

func readJSON(path string, value any) bool {
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, value) == nil
}

func writeJSON(path string, value any) error {
	return platform.AtomicWrite(path, 0o644, func(out io.Writer) error {
		return json.NewEncoder(out).Encode(value)
	})
}

func copyFile(in, out string, mode os.FileMode, digest string) error {
	source, err := os.Open(in)
	if err != nil {
		return err
	}
	defer source.Close()
	stat, err := source.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("cannot copy non-file %s", in)
	}
	return platform.AtomicWrite(out, mode, func(dest io.Writer) error {
		if digest == "" {
			_, err := io.Copy(dest, source)
			return err
		}
		hash := sha256.New()
		if _, err := io.Copy(io.MultiWriter(dest, hash), source); err != nil {
			return err
		}
		if digestPrefix+hex.EncodeToString(hash.Sum(nil)) != digest {
			return fmt.Errorf("content digest mismatch for %s", in)
		}
		return nil
	})
}
