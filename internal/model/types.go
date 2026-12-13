package model

type Manifest struct {
	Format             int                    `toml:"format"`
	Environments       map[string]Environment `toml:"environments,omitempty" json:"-"`
	Project            *Project               `toml:"project,omitempty" json:"-"`
	Package            Package                `toml:"package"`
	Port               Port                   `toml:"port"`
	Workspace          Workspace              `toml:"workspace"`
	Targets            []Target               `toml:"targets"`
	Dependencies       map[string]Dependency  `toml:"dependencies"`
	DevDependencies    map[string]Dependency  `toml:"dev-dependencies" json:",omitempty"`
	BuildDependencies  map[string]Dependency  `toml:"build-dependencies"`
	Overrides          map[string]Dependency  `toml:"overrides"`
	Patches            map[string][]Patch     `toml:"patches"`
	Features           map[string][]string    `toml:"features"`
	MutexFeatures      [][]string             `toml:"mutex-features"`
	Profiles           map[string]Profile     `toml:"profiles"`
	Source             Source                 `toml:"source"`
	Build              Build                  `toml:"build"`
	Artifacts          []PrebuiltArtifact     `toml:"artifacts,omitempty" json:",omitempty"`
	Supports           []map[string]string    `toml:"supports"`
	PairedDependencies map[string]string      `toml:"paired-dependencies"`
	Registries         map[string]Registry    `toml:"registries,omitempty" json:"-"`
	Mirrors            map[string]string      `toml:"mirrors,omitempty" json:"-"`
}

const (
	BuildSystemCPX           = "cpx"
	BuildSystemCMakeNative   = "cmake-native"
	BuildSystemCMakeExternal = "cmake-external"
)

type Project struct {
	BuildSystem *string `toml:"build-system,omitempty"`
}

type Package struct {
	Name        string   `toml:"name"`
	Version     string   `toml:"version"`
	Edition     string   `toml:"edition"`
	ABI         string   `toml:"abi"`
	License     string   `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string   `toml:"license-file,omitempty" json:",omitempty"`
	Description string   `toml:"description,omitempty" json:",omitempty"`
	Repository  string   `toml:"repository,omitempty" json:",omitempty"`
	Include     []string `toml:"include,omitempty" json:",omitempty"`
	Exclude     []string `toml:"exclude,omitempty" json:",omitempty"`
}

type Port struct {
	Description string `toml:"description,omitempty" json:",omitempty"`
	License     string `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string `toml:"license-file,omitempty" json:",omitempty"`
	Repository  string `toml:"repository,omitempty" json:",omitempty"`
	Name        string `toml:"name"`
	Version     string `toml:"version"`
	ABI         string `toml:"abi"`
	Revision    int    `toml:"revision"`
	Edition     string `toml:"edition"`
}

type Dependency struct {
	Registry     string            `toml:"registry"`
	Version      string            `toml:"version"`
	Path         string            `toml:"path,omitempty"`
	Prefix       string            `toml:"prefix,omitempty" json:",omitempty"`
	URL          string            `toml:"url,omitempty" json:"-"`
	SHA256       string            `toml:"sha256,omitempty" json:",omitempty"`
	Port         string            `toml:"port,omitempty" json:",omitempty"`
	Features     []string          `toml:"features"`
	Components   []string          `toml:"components,omitempty" json:",omitempty"`
	Public       bool              `toml:"public"`
	Optional     bool              `toml:"optional"`
	When         map[string]string `toml:"when"`
	WholeArchive bool              `toml:"whole-archive" json:"-"`
	Workspace    bool              `toml:"workspace,omitempty" json:",omitempty"`
}

type Workspace struct {
	Members        []string              `toml:"members"`
	ResolveTargets []ResolveTarget       `toml:"resolve-targets"`
	DefaultTarget  string                `toml:"default-target"`
	Dependencies   map[string]Dependency `toml:"dependencies" json:",omitempty"`
}

type ResolveTarget struct {
	Host         string            `toml:"host"`
	Target       string            `toml:"target"`
	RootFeatures []string          `toml:"root-features"`
	Conditions   map[string]string `toml:"conditions"`
}

type Target struct {
	WASI                  *WASIPermissions  `toml:"wasi,omitempty" json:",omitempty"`
	Export                *TargetExport     `toml:"export,omitempty" json:",omitempty"`
	ConsumerTest          bool              `toml:"consumer-test,omitempty" json:",omitempty"`
	Name                  string            `toml:"name"`
	PCH                   string            `toml:"pch,omitempty" json:",omitempty"`
	Kind                  string            `toml:"kind"`
	DefaultExport         *bool             `toml:"default-export,omitempty" json:",omitempty"`
	When                  map[string]string `toml:"when"`
	Sources               []string          `toml:"sources"`
	Exclude               []string          `toml:"exclude"`
	CStandard             string            `toml:"c-standard"`
	CXXStandard           string            `toml:"cxx-standard"`
	Optimization          string            `toml:"optimization"`
	Warnings              string            `toml:"warnings"`
	WarningsAsErrors      *bool             `toml:"warnings-as-errors"`
	Exceptions            *bool             `toml:"exceptions"`
	RTTI                  *bool             `toml:"rtti"`
	Visibility            string            `toml:"visibility"`
	Subsystem             string            `toml:"subsystem"`
	DebugInfo             string            `toml:"debug-info"`
	PublicHeaders         []string          `toml:"public-headers"`
	PublicHeaderMap       map[string]string `toml:"public-header-map" json:",omitempty"`
	Synthesize            []Synthesis       `toml:"synthesize" json:",omitempty"`
	Generate              []Generator       `toml:"generate" json:",omitempty"`
	IncludeDirs           []string          `toml:"includes"`
	Defines               []string          `toml:"defines"`
	PublicDefines         []string          `toml:"public-defines"`
	SystemLibraries       []string          `toml:"system-libraries"`
	Dependencies          []string          `toml:"dependencies"`
	LocalDependencies     map[string]bool   `toml:"-"`
	LocalWholeArchive     map[string]bool   `toml:"-"`
	Assets                []Asset           `toml:"assets"`
	Embedded              *EmbeddedAssets   `toml:"-" json:",omitempty"`
	Platform              []Platform        `toml:"platform"`
	CABI                  *CABIContract     `toml:"c-abi"`
	Configure             []Configure       `toml:"configure" json:",omitempty"`
	PrebuiltLibrary       string            `toml:"prebuilt-library,omitempty" json:",omitempty"`
	PrebuiltImportLibrary string            `toml:"prebuilt-import-library,omitempty" json:",omitempty"`
	PrebuiltRuntimeFiles  []string          `toml:"prebuilt-runtime-files,omitempty" json:",omitempty"`
}

type Platform struct {
	When              map[string]string `toml:"when"`
	Assets            []Asset           `toml:"assets"`
	Sources           []string          `toml:"sources"`
	Exclude           []string          `toml:"exclude"`
	SystemLibraries   []string          `toml:"system-libraries"`
	IncludeDirs       []string          `toml:"includes"`
	Defines           []string          `toml:"defines"`
	PublicDefines     []string          `toml:"public-defines"`
	Dependencies      []string          `toml:"dependencies"`
	LocalDependencies map[string]bool   `toml:"-"`
	LocalWholeArchive map[string]bool   `toml:"-"`
}

// Asset selects a file or glob relative to the package root. An empty To
// preserves the package-relative path of each match.
type Asset struct {
	From string `toml:"from"`
	To   string `toml:"to"`
}

// Synthesis declares the includes and private macros of one translation unit.
type Synthesis struct {
	Name     string   `toml:"name"`
	Language string   `toml:"language"`
	Defines  []string `toml:"defines"`
	Includes []string `toml:"includes"`
}

type Profile struct {
	CStandard        string   `toml:"c-standard"`
	CXXStandard      string   `toml:"cxx-standard"`
	DebugInfo        string   `toml:"debug-info"`
	Optimization     string   `toml:"optimization"`
	Linkage          string   `toml:"linkage"`
	CXXRuntime       string   `toml:"cxx-runtime"`
	CRT              string   `toml:"crt,omitempty" json:",omitempty"`
	CPU              string   `toml:"cpu"`
	Exceptions       *bool    `toml:"exceptions"`
	RTTI             *bool    `toml:"rtti"`
	Warnings         string   `toml:"warnings"`
	WarningsAsErrors *bool    `toml:"warnings-as-errors"`
	Sanitize         []string `toml:"sanitize"`
	LTO              string   `toml:"lto"`
	Strip            string   `toml:"strip"`
	GCSections       *bool    `toml:"gc-sections"`
	Defines          []string `toml:"defines"`
	Assertions       *bool    `toml:"assertions"`
	Name             string   `toml:"-" json:"-"`
}

type Source struct {
	Kind              string       `toml:"kind"`
	SHA256            string       `toml:"sha256"`
	TreeSHA256        string       `toml:"tree-sha256"`
	PatchedTreeSHA256 string       `toml:"patched-tree-sha256"`
	Patches           []string     `toml:"patches"`
	StripComponents   int          `toml:"strip-components"`
	URLs              []string     `toml:"urls"`
	IncludeFiles      []string     `toml:"include-files"`
	Files             []SourceFile `toml:"files"`
}

// SourceFile pins one literal file path in a source of kind files.
type SourceFile struct {
	Path   string   `toml:"path"`
	SHA256 string   `toml:"sha256"`
	URLs   []string `toml:"urls"`
}

type Build struct {
	Driver string `toml:"driver"`
}

type Graph struct {
	Root       string
	TargetName string
	Nodes      map[string]*Node
	Host       string
	Target     string
	Conditions map[string]string
}

type Node struct {
	ID              string
	Dir             string
	Manifest        *Manifest
	Deps            []Edge
	Features        []string
	SourcePatches   *SourcePatches
	WorkspaceMember bool `json:"-"`
	// Prebuilt identifies the validated SDK package selected for this graph node.
	Prebuilt           *PrebuiltPackage
	NativeSourcePinned bool

	// Set only for a materialized registry tree verified at Dir during this resolution.
	SourceTreeSHA256 string
	// Indicates that the lifetime of this graph keeps the verified source immutable.
	SourceTreeImmutable bool
}

type Edge struct {
	ID         string
	Name       string
	Context    string
	Request    string
	Override   string
	Public     bool
	Dev        bool `json:",omitempty"`
	BuildOnly  bool `json:"-"`
	Features   []string
	Components []string `json:",omitempty"`
}
