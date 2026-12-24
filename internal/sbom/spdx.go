// Package sbom 从实际构建组件和暂存产物生成 SPDX 2.3 软件物料清单，供发行包与 SDK 使用。
package sbom

import (
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/version"
)

// 应用发行包和 SDK 共用物料清单文件名与固定节点标识。缺少声明时使用 SPDX 的 NOASSERTION，
// 避免凭空推断许可证等信息。
const (
	Filename       = "sbom.spdx.json"
	noAssertion    = "NOASSERTION"
	documentID     = "SPDXRef-DOCUMENT"
	distributionID = "SPDXRef-Distribution"
	toolchainID    = "SPDXRef-Toolchain"
)

// Inventory 记录构建目标、配置、工具链和实际参与的源码组件，
// Roots 标出发行物直接来自哪些组件。
type Inventory struct {
	Target, Profile, Toolchain, ToolchainFlavor string
	Components                                  []Component
	Roots                                       []string
	WASIRuntime                                 *GeneratorRuntime
}

// GeneratorRuntime 描述生成源码时使用的解释器。ModuleSum 表示 Go 模块树校验和，
// 与归档及可执行文件摘要含义不同。
type GeneratorRuntime struct {
	Module, Version, ModuleSum string
}

// Component 保存源码节点的版本、ABI、依赖与来源证据，补丁摘要按实际应用顺序排列。
type Component struct {
	Key, Name, Version, ABI                   string
	Revision                                  int
	ArchiveSHA256, TreeSHA256, OriginalSHA256 string
	Patches, Dependencies                     []string
	RawFiles                                  []File `json:",omitempty"`
	OverlaySHA256                             string `json:",omitempty"`
}

// File 关联相对路径与发布方验证过的 SHA-256，许可声明文件另加用途标记。
type File struct {
	Path, SHA256  string
	LicenseNotice bool
}

// Output 指定发布物身份、物料清单的安装位置和要逐项验证的文件集合。
type Output struct {
	Name, Purpose, Path string
	Mode                fs.FileMode
	Files               []File
	// 归属清单内含本文件的摘要，必须排除这些文件以免摘要循环依赖。
	ExcludedFiles []string
}

// document 对应最终 SPDX JSON 文档，包、文件和关系通过稳定的元素标识关联。
type document struct {
	ID            string         `json:"SPDXID"`
	Version       string         `json:"spdxVersion"`
	DataLicense   string         `json:"dataLicense"`
	Name          string         `json:"name"`
	Namespace     string         `json:"documentNamespace"`
	Creation      creation       `json:"creationInfo"`
	Packages      []spdxPackage  `json:"packages"`
	Files         []spdxFile     `json:"files"`
	Relationships []relationship `json:"relationships"`
}

// creation 记录生成工具与固定创建时间，避免同一输入因运行时间不同而得到不同的结果。
type creation struct {
	Created  string   `json:"created"`
	Creators []string `json:"creators"`
	Comment  string   `json:"comment"`
}

// spdxPackage 表示发行物、构建工具或源码包，只有实际分析过文件的包才会填写验证信息。
type spdxPackage struct {
	ID              string        `json:"SPDXID"`
	Name            string        `json:"name"`
	Version         string        `json:"versionInfo"`
	Purpose         string        `json:"primaryPackagePurpose"`
	Download        string        `json:"downloadLocation"`
	Analyzed        bool          `json:"filesAnalyzed"`
	Verification    *verification `json:"packageVerificationCode,omitempty"`
	Checksums       []checksum    `json:"checksums,omitempty"`
	SourceInfo      string        `json:"sourceInfo,omitempty"`
	LicenseDeclared string        `json:"licenseDeclared"`
	License         string        `json:"licenseConcluded"`
	LicenseInfo     []string      `json:"licenseInfoFromFiles,omitempty"`
	Copyright       string        `json:"copyrightText"`
}

// verification 保存按文件摘要计算的包验证值和不参与该值计算的路径。
type verification struct {
	Value    string   `json:"packageVerificationCodeValue"`
	Excluded []string `json:"packageVerificationCodeExcludedFiles"`
}

// spdxFile 记录发布目录中的一个普通文件及其校验和，许可信息没有依据时保持未断言状态。
type spdxFile struct {
	ID          string     `json:"SPDXID"`
	Name        string     `json:"fileName"`
	Checksums   []checksum `json:"checksums"`
	Comment     string     `json:"comment,omitempty"`
	License     string     `json:"licenseConcluded"`
	LicenseInfo []string   `json:"licenseInfoInFiles"`
	Copyright   string     `json:"copyrightText"`
}

// checksum 将算法名与对应的十六进制摘要绑定，避免混用文件校验和与包验证值。
type checksum struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"checksumValue"`
}

// relationship 用有向关系描述文档、发布物、工具、源码组件和实际文件之间的联系。
type relationship struct {
	From string `json:"spdxElementId"`
	Type string `json:"relationshipType"`
	To   string `json:"relatedSpdxElement"`
}

// Write 按发布方提供的 SHA-256 核对暂存内容，
// 生成 SPDX 文档并返回最终字节的 SHA-256 供发行元数据引用。
func (inventory Inventory) Write(ctx context.Context, stage string, output Output) (string, error) {
	doc := inventory.document(output)
	files := slices.Clone(output.Files)
	slices.SortFunc(files, func(a, b File) int { return cmp.Compare(a.Path, b.Path) })
	fileHashes := make([]string, 0, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		fileInfo, err := hashFile(stage, file)
		if err != nil {
			return "", err
		}
		if len(doc.Files) > 0 && doc.Files[len(doc.Files)-1].Name == fileInfo.Name {
			return "", fmt.Errorf("duplicate SBOM input %q", file.Path)
		}
		doc.Files = append(doc.Files, fileInfo)
		doc.Relationships = append(doc.Relationships, relationship{distributionID, "CONTAINS", fileInfo.ID})
		fileHashes = append(fileHashes, fileInfo.Checksums[0].Value)
	}
	// 包验证值使用排序后拼接的文件 SHA-1 列表。
	// 文件是否和发布方确认的内容一致另由 SHA-256 检查。
	slices.Sort(fileHashes)
	excluded := []string{"./" + output.Path}
	for _, name := range output.ExcludedFiles {
		excluded = append(excluded, "./"+name)
	}
	slices.Sort(excluded)
	doc.Packages[0].Verification = &verification{
		Value: fmt.Sprintf("%x", sha1.Sum([]byte(strings.Join(fileHashes, "")))), Excluded: excluded,
	}
	slices.SortFunc(doc.Relationships, func(a, b relationship) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Type, b.Type), cmp.Compare(a.To, b.To))
	})
	doc.Relationships = slices.Compact(doc.Relationships)
	// 先对尚未填入命名空间的规范内容求摘要，避免文档标识引用自身。
	identity, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	doc.Namespace = fmt.Sprintf("https://spdx.org/spdxdocs/cpx-%x", sha256.Sum256(identity))
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data = append(data, '\n')
	if _, err := platform.CreateFile(filepath.Join(stage, filepath.FromSlash(output.Path)), data, output.Mode); err != nil {
		return "", fmt.Errorf("write SBOM: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// document 构造包级条目和来源关系。仅在根组件唯一时将其版本用于发行物，构建工具单独标识。
func (inventory Inventory) document(output Output) document {
	distribution := newPackage(distributionID, output.Name, noAssertion, output.Purpose)
	distribution.Analyzed = true
	distribution.LicenseInfo = []string{noAssertion}
	distribution.SourceInfo = fmt.Sprintf("cpx target %s, profile %s", inventory.Target, inventory.Profile)
	toolchain := newPackage(toolchainID, "kaede toolchain", noAssertion, "APPLICATION")
	toolchain.SourceInfo = fmt.Sprintf("Private kaede toolchain for %s (%s)", inventory.Target, cmp.Or(inventory.ToolchainFlavor, noAssertion))
	if digest := inventory.Toolchain; len(digest) == sha256.Size*2 && strings.Trim(digest, "0123456789abcdef") == "" {
		toolchain.Checksums = []checksum{{"SHA256", digest}}
	} else {
		toolchain.SourceInfo += ". Toolchain archive SHA-256: " + noAssertion
	}
	doc := document{
		ID: documentID, Version: "SPDX-2.3", DataLicense: "CC0-1.0", Name: output.Name,
		Creation: creation{
			Created: "1970-01-01T00:00:00Z", Creators: []string{"Tool: cpx-" + version.String()},
			Comment: "cpx uses the Unix epoch as a fixed timestamp for reproducible SBOMs.",
		},
		Packages:      []spdxPackage{distribution, toolchain},
		Files:         []spdxFile{},
		Relationships: []relationship{{documentID, "DESCRIBES", distributionID}, {toolchainID, "BUILD_TOOL_OF", distributionID}},
	}
	if runtime := inventory.WASIRuntime; runtime != nil {
		pkg := newPackage("SPDXRef-WASIGeneratorRuntime", runtime.Module, runtime.Version, "LIBRARY")
		pkg.LicenseDeclared = "Apache-2.0"
		pkg.SourceInfo = "WASI generator interpreter embedded in cpx"
		if runtime.ModuleSum != "" {
			pkg.SourceInfo += ". Go module checksum: " + runtime.ModuleSum
		}
		doc.Packages = append(doc.Packages, pkg)
		doc.Relationships = append(doc.Relationships, relationship{pkg.ID, "BUILD_TOOL_OF", distributionID})
	}
	components := slices.Clone(inventory.Components)
	slices.SortFunc(components, func(a, b Component) int { return cmp.Compare(a.Key, b.Key) })
	for _, component := range components {
		id := elementID("Source", component.Key)
		pkg := newPackage(id, component.Name, cmp.Or(component.Version, noAssertion), "SOURCE")
		pkg.SourceInfo = component.sourceInfo()
		if len(inventory.Roots) == 1 && inventory.Roots[0] == component.Key {
			doc.Packages[0].Version = pkg.Version
		}
		doc.Packages = append(doc.Packages, pkg)
		for _, dependency := range component.Dependencies {
			doc.Relationships = append(doc.Relationships, relationship{id, "DEPENDS_ON", elementID("Source", dependency)})
		}
	}
	for _, root := range inventory.Roots {
		doc.Relationships = append(doc.Relationships, relationship{distributionID, "GENERATED_FROM", elementID("Source", root)})
	}
	return doc
}

// sourceInfo 依次列出可用的源码树、归档、逐文件摘要及补丁来源，
// 缺失的树摘要保持未断言状态。
func (component Component) sourceInfo() string {
	info := []string{"cpx source tree SHA-256: " + cmp.Or(component.TreeSHA256, noAssertion)}
	if component.ArchiveSHA256 != "" {
		info = append(info, "Verified source archive SHA-256: "+component.ArchiveSHA256)
	}
	for _, file := range component.RawFiles {
		info = append(info, fmt.Sprintf("Verified source file %s SHA-256: %s", file.Path, file.SHA256))
	}
	if component.OriginalSHA256 != "" {
		info = append(info, "Original source tree SHA-256: "+component.OriginalSHA256)
	}
	if component.OverlaySHA256 != "" {
		info = append(info, "Applied recipe overlay SHA-256: "+component.OverlaySHA256)
	}
	if len(component.Patches) > 0 {
		info = append(info, "Applied patch SHA-256 in order: "+strings.Join(component.Patches, ", "))
	}
	if component.ABI != "" {
		info = append(info, "cpx ABI: "+component.ABI)
	}
	if component.Revision != 0 {
		info = append(info, fmt.Sprintf("cpx recipe revision: %d", component.Revision))
	}
	return strings.Join(info, "\n")
}

// newPackage 初始化一个 SPDX 包，对尚无证据的下载位置、许可和版权信息使用 NOASSERTION。
func newPackage(id, name, version, purpose string) spdxPackage {
	return spdxPackage{ID: id, Name: name, Version: version, Purpose: purpose, Download: noAssertion,
		LicenseDeclared: noAssertion, License: noAssertion, Copyright: noAssertion}
}

// elementID 以元素种类和原始键的摘要生成稳定标识，避免包名或路径中的特殊字符进入引用。
func elementID(kind, key string) string {
	return fmt.Sprintf("SPDXRef-%s-%x", kind, sha256.Sum256([]byte(key)))
}

// hashFile 限制输入为暂存区内的规范相对路径，核对打开前后的文件身份，
// 再一次性读取并计算两种摘要。
func hashFile(stage string, file File) (spdxFile, error) {
	if file.Path == "." || path.Clean(file.Path) != file.Path || !filepath.IsLocal(file.Path) || strings.ContainsAny(file.Path, "\\:\x00") {
		return spdxFile{}, fmt.Errorf("invalid SBOM input path %q", file.Path)
	}
	filename := filepath.Join(stage, filepath.FromSlash(file.Path))
	info, err := os.Lstat(filename)
	if err != nil {
		return spdxFile{}, err
	}
	if !info.Mode().IsRegular() {
		return spdxFile{}, fmt.Errorf("SBOM input %q is not a regular file", file.Path)
	}
	in, err := os.Open(filename)
	if err != nil {
		return spdxFile{}, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return spdxFile{}, err
	}
	if !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
		return spdxFile{}, fmt.Errorf("SBOM input %q changed while opening", file.Path)
	}
	sha1Hash, sha256Hash := sha1.New(), sha256.New()
	if _, err := io.Copy(io.MultiWriter(sha1Hash, sha256Hash), in); err != nil {
		return spdxFile{}, err
	}
	if hex.EncodeToString(sha256Hash.Sum(nil)) != file.SHA256 {
		return spdxFile{}, fmt.Errorf("SBOM input %q does not match the verified SHA-256", file.Path)
	}
	entry := spdxFile{ID: elementID("File", file.Path), Name: "./" + file.Path,
		Checksums: []checksum{{"SHA1", hex.EncodeToString(sha1Hash.Sum(nil))}, {"SHA256", file.SHA256}},
		License:   noAssertion, LicenseInfo: []string{noAssertion}, Copyright: noAssertion}
	if file.LicenseNotice {
		entry.Comment = "License notice included in the distribution."
	}
	return entry, nil
}
