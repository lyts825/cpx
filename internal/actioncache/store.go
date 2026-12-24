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

	"kaede/internal/platform"
)

// digestPrefix 是缓存内摘要的算法标记，落盘时只用后面的十六进制部分作为文件名。
const digestPrefix = "sha256:"

// errConflictingOutputs 表示具有同一动作键的两次执行产物不一致，该键将停止参与正常复用。
var errConflictingOutputs = errors.New("action cache isolated the key because executions produced different outputs")

// store 以缓存根目录定位动作映射、依赖发现记录和按内容摘要寻址的对象。
type store struct {
	dir string
}

// stage 保存一次动作的私有临时目录，扫描和编译使用独立的依赖文件以便执行后比较。
type stage struct {
	dir     string
	outputs []string
	scan    string
	depfile string
}

// actionStage 将输出目的地和初始化回调保留到第一次需要真实文件时，
// 避免命中缓存仍创建工作目录。
type actionStage struct {
	stage
	destinations []string
	prepare      func() error
}

// ensure 首次使用时先准备调用方目录，再为当前动作建立独立暂存区。后续调用沿用同一目录。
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

// clear 清理重试前的扫描记录和输出。未创建暂存区时无需操作。
func (s *actionStage) clear() error {
	if s.dir == "" {
		return nil
	}
	return s.stage.clear()
}

// cleanup 只移除本动作已创建的临时目录，最终输出和调用方的上层目录由各自的所有者管理。
func (s *actionStage) cleanup() {
	if s.dir != "" {
		_ = platform.RemoveAll(s.dir)
	}
}

// manifestEntry 以文件名、原始权限和内容摘要描述一个输出，
// 恢复时无需信任生成机器上的绝对路径。
type manifestEntry struct {
	Name   string
	Mode   uint32
	Digest string
}

// outputManifest 将完整动作键和有序输出列表绑定，以便验证动作映射是否指向正确的结果。
type outputManifest struct {
	Key     string
	Outputs []manifestEntry
}

// actionMapping 把可查找的动作键映射到清单的内容摘要。查找时还须复核清单内部的键。
type actionMapping struct {
	Key      string
	Manifest string
}

// fingerprint 分别写入摘要域和 JSON 载荷的长度及内容。显式长度消除拼接边界歧义，
// 不同用途的键即使使用同一份数据也不会混用。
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

// bytesDigest 直接计算原始对象字节的 SHA-256，用于验证按内容寻址的文件。
func bytesDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return digestPrefix + hex.EncodeToString(sum[:])
}

// validDigest 校验算法前缀、长度和小写十六进制格式，拒绝把不可信的路径片段当成对象摘要。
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

// digestName 从已经校验过的摘要中去掉算法标记，返回适合拼接文件名的部分。
func digestName(digest string) string {
	return digest[len(digestPrefix):]
}

// fileDigest 从打开的普通文件流式计算摘要，避免把大型编译产物一次读入内存。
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

// lease 取得整个缓存的共享或独占使用权。动作执行与回收通过同一套锁协调。
func (s store) lease(ctx context.Context, mode platform.LeaseMode) (func() error, error) {
	_, release, err := platform.LeaseCacheContext(ctx, s.dir, mode)
	if err != nil {
		return nil, fmt.Errorf("lease action cache: %w", err)
	}
	return release, nil
}

// lock 按声明键获取独占锁，使相同输入的并发请求共享已完成的扫描和构建结果。
func (s store) lock(ctx context.Context, key string) (func() error, error) {
	dir := filepath.Join(s.dir, "leases", "actions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(dir, digestName(key)+".lock"), platform.ExclusiveLease)
	if err != nil {
		return nil, fmt.Errorf("lock action %s: %w", key, err)
	}
	return release, nil
}

// newStage 在第一个输出的父目录中创建暂存区。每个输出使用独立编号目录，
// 允许不同目的地的文件拥有相同的基本名。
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

// clearOutputs 删除旧的暂存输出，防止下一次工具调用漏写文件时误用上次残留的产物。
func (s stage) clearOutputs() error {
	for _, path := range s.outputs {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// clear 在输入变化后同时清除两份依赖记录和产物，保留暂存目录供重试使用。
func (s stage) clear() error {
	for _, path := range []string{s.scan, s.depfile} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return s.clearOutputs()
}

// install 先验证整组输出的类型并取得权限，再按声明顺序逐文件安装。
// 这样工具漏写某个输出时不会先覆盖其他目的文件。
func (s stage) install(outputs []string) error {
	// 此处只做完整性预检，实际替换的原子性以单个文件为单位。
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

// actionPath 返回完整动作键对应的输出清单索引路径。
func (s store) actionPath(key string) string {
	return filepath.Join(s.dir, "actions", "sha256", digestName(key)+".json")
}

// conflictPath 将同键异结果的隔离记录与普通动作映射分开存放。
func (s store) conflictPath(key string) string {
	return filepath.Join(s.dir, "actions", "conflicts", digestName(key)+".json")
}

// conflicted 只有确认隔离标记不存在时才允许复用，读取状态出错也按有冲突处理。
func (s store) conflicted(key string) bool {
	_, err := os.Stat(s.conflictPath(key))
	return !errors.Is(err, os.ErrNotExist)
}

// discoveryPath 用声明键定位扫描记录，此时实际依赖尚未参与最终动作键的计算。
func (s store) discoveryPath(key string) string {
	return filepath.Join(s.dir, "discovery", "sha256", digestName(key)+".json")
}

// objectPath 按摘要前两个字符分目录存放对象，避免所有输出和清单集中在一个目录。
func (s store) objectPath(digest string) string {
	short := digestName(digest)
	return filepath.Join(s.dir, "action-cas", "sha256", short[:2], short)
}

// mapping 依次检查映射、清单内容摘要和清单内部键。输出只能包含基本文件名与普通权限位，
// 任一字段无效都按未命中处理，不能据此恢复文件。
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

// matchOutputs 在清单可信后按顺序比较输出数量和文件名，防止将有效产物装到错误的位置。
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

// verifyOutputs 复核清单引用的每个实际文件，供延迟写出时确认缓存命中。
func (s store) verifyOutputs(manifest outputManifest) bool {
	for _, entry := range manifest.Outputs {
		if !verifiedFile(s.objectPath(entry.Digest), entry.Digest) {
			return false
		}
	}
	return true
}

// restore 逐个复制并核对摘要。任一文件恢复失败即放弃本次命中，由上层重新生成整组输出。
func (s store) restore(manifest outputManifest, outputs []string) bool {
	for i, out := range outputs {
		entry := manifest.Outputs[i]
		if err := copyFile(s.objectPath(entry.Digest), out, os.FileMode(entry.Mode), entry.Digest); err != nil {
			return false
		}
	}
	return true
}

// publish 先发布内容对象，再发布清单，最后原子替换动作映射。
// 读者看到新映射时，它引用的清单和内容都已写入。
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
	// 同一键产生不同的文件名、权限或摘要时保留两份清单作为冲突证据，
	// 不要直接用后一次结果覆盖先前映射。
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

// discovered 按声明键加载已记录的读取集合。记录缺失、损坏或为空时由调用方重新扫描。
func (s store) discovered(key string) []fileInput {
	var mapping actionMapping
	if !readJSON(s.discoveryPath(key), &mapping) || mapping.Key != key || !validDigest(mapping.Manifest) {
		return nil
	}
	// 映射和记录必须指向同一份声明输入与目录快照，内容摘要还能识别残缺或被修改的记录。
	var record discoveryRecord
	if !s.readObject(mapping.Manifest, &record) || record.Key != key || len(record.Reads) == 0 {
		return nil
	}
	return record.Reads
}

// discoveryRecord 保存从声明键到已发现文件列表的关联，
// 列表中的内容在每次复用前都要重新核验。
type discoveryRecord struct {
	Key   string
	Reads []fileInput
}

// finish 成功执行或重新扫描后更新依赖发现记录，再写用于解释缓存决策的历史。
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

// readObject 先按文件字节复核内容摘要，再解码对象，任何失败都视为不可用。
func (s store) readObject(digest string, value any) bool {
	data, err := os.ReadFile(s.objectPath(digest))
	return err == nil && bytesDigest(data) == digest && json.Unmarshal(data, value) == nil
}

// writeObject 按实际编码字节生成对象地址。已有对象只有通过重新校验才能跳过写入。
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

// verifiedFile 拒绝链接和特殊文件，并通过重新读取内容确认摘要，不能只依赖文件名。
func verifiedFile(path, want string) bool {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return false
	}
	digest, err := fileDigest(path)
	return err == nil && digest == want
}

// readJSON 读取普通 JSON 索引，文件缺失与解码失败都由调用方按记录不可用处理。
func readJSON(path string, value any) bool {
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, value) == nil
}

// writeJSON 通过临时文件原子更新索引，避免并发读取者看到部分 JSON。
func writeJSON(path string, value any) error {
	return platform.AtomicWrite(path, 0o644, func(out io.Writer) error {
		return json.NewEncoder(out).Encode(value)
	})
}

// copyFile 在临时文件中完成复制与可选的摘要校验。需要校验时边复制边计算，
// 只有本次写出的字节与预期一致才能替换目标。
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
