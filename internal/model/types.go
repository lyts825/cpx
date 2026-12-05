package model

type Manifest struct {
	Format             int                   `toml:"format"`
	Package            Package               `toml:"package"`
	Port               Port                  `toml:"port"`
	Workspace          Workspace             `toml:"workspace"`
	Targets            []Target              `toml:"targets"`
	Dependencies       map[string]Dependency `toml:"dependencies"`
	DevDependencies    map[string]Dependency `toml:"dev-dependencies" json:",omitempty"`
	BuildDependencies  map[string]Dependency `toml:"build-dependencies"`
	Overrides          map[string]Dependency `toml:"overrides"`
	Patches            map[string][]Patch    `toml:"patches"`
	Features           map[string][]string   `toml:"features"`
	MutexFeatures      [][]string            `toml:"mutex-features"`
	Profiles           map[string]Profile    `toml:"profiles"`
	Source             Source                `toml:"source"`
	Build              Build                 `toml:"build"`
	Supports           []map[string]string   `toml:"supports"`
	PairedDependencies map[string]string     `toml:"paired-dependencies"`
}

type Package struct {
	Name    string `toml:"name"`
	Version string `toml:"version"`
	Edition string `toml:"edition"`
	ABI     string `toml:"abi"`
}

type Port struct {
	Name     string `toml:"name"`
	Version  string `toml:"version"`
	ABI      string `toml:"abi"`
	Revision int    `toml:"revision"`
	Edition  string `toml:"edition"`
}

type Dependency struct {
	Registry     string            `toml:"registry"`
	Version      string            `toml:"version"`
	Path         string            `toml:"path"`
	Features     []string          `toml:"features"`
	Public       bool              `toml:"public"`
	Optional     bool              `toml:"optional"`
	When         map[string]string `toml:"when"`
	WholeArchive bool              `toml:"whole-archive" json:"-"`
	Workspace    bool              `toml:"workspace" json:",omitempty"`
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
	Name              string            `toml:"name"`
	Kind              string            `toml:"kind"`
	When              map[string]string `toml:"when"`
	Sources           []string          `toml:"sources"`
	Exclude           []string          `toml:"exclude"`
	CStandard         string            `toml:"c-standard"`
	CXXStandard       string            `toml:"cxx-standard"`
	Optimization      string            `toml:"optimization"`
	Warnings          string            `toml:"warnings"`
	WarningsAsErrors  *bool             `toml:"warnings-as-errors"`
	Exceptions        *bool             `toml:"exceptions"`
	RTTI              *bool             `toml:"rtti"`
	Visibility        string            `toml:"visibility"`
	Subsystem         string            `toml:"subsystem"`
	DebugInfo         string            `toml:"debug-info"`
	PublicHeaders     []string          `toml:"public-headers"`
	IncludeDirs       []string          `toml:"includes"`
	Defines           []string          `toml:"defines"`
	PublicDefines     []string          `toml:"public-defines"`
	SystemLibraries   []string          `toml:"system-libraries"`
	Dependencies      []string          `toml:"dependencies"`
	LocalDependencies map[string]bool   `toml:"-"`
	LocalWholeArchive map[string]bool   `toml:"-"`
	Assets            []Asset           `toml:"assets"`
	Platform          []Platform        `toml:"platform"`
	CABI              *CABIContract     `toml:"c-abi"`
	Configure         []Configure       `toml:"configure" json:",omitempty"`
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

type Profile struct {
	CStandard        string   `toml:"c-standard"`
	CXXStandard      string   `toml:"cxx-standard"`
	DebugInfo        string   `toml:"debug-info"`
	Optimization     string   `toml:"optimization"`
	Linkage          string   `toml:"linkage"`
	CXXRuntime       string   `toml:"cxx-runtime"`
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
	Kind              string   `toml:"kind"`
	SHA256            string   `toml:"sha256"`
	TreeSHA256        string   `toml:"tree-sha256"`
	PatchedTreeSHA256 string   `toml:"patched-tree-sha256"`
	Patches           []string `toml:"patches"`
	StripComponents   int      `toml:"strip-components"`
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
	ID            string
	Dir           string
	Manifest      *Manifest
	Deps          []Edge
	Features      []string
	SourcePatches *SourcePatches

	// Set only for a materialized registry tree verified at Dir during this resolution.
	SourceTreeSHA256 string
	// Indicates that the lifetime of this graph keeps the verified source immutable.
	SourceTreeImmutable bool
}

type Edge struct {
	ID       string
	Name     string
	Context  string
	Request  string
	Override string
	Public   bool
	Dev      bool `json:",omitempty"`
	Features []string
}
