package model

import "io/fs"

// PrebuiltPackage describes a verified SDK prefix and the package selected
// from its component inventory. All asset locations are relative to Root.
type PrebuiltPackage struct {
	Root, SHA256                               string
	Target, Profile, Toolchain, CompilerTarget string
	Package                                    string
	Components                                 map[string]PrebuiltComponent
	Files                                      map[string]PrebuiltFile
	Artifact                                   *PrebuiltArtifact
	Immutable                                  bool
	LocalPrefix                                bool
}

type PrebuiltFile struct {
	SHA256 string
	Mode   fs.FileMode
}

type PrebuiltComponent struct {
	Package, Name, Version, ABI, Kind string
	Revision, CXXStandard             int
	CXX, CABI                         bool
	Library, ImportLibrary, Runtime   string
	Includes, Defines                 []string
	SystemLibraries, Frameworks       []string
	RuntimeFiles, Licenses, Features  []string
	Public, Private                   []PrebuiltDependency
	Options                           PrebuiltOptions
	DefaultExport                     *bool
	ProfileSettingsSHA256             string
}

type PrebuiltDependency struct {
	Package, Target string
	WholeArchive    bool
}

// PrebuiltOptions records the build settings that participate in the installed
// interface's compatibility contract.
type PrebuiltOptions struct {
	CStandard, CXXStandard, CPU, LTO string
	Exceptions, RTTI, Assertions     *bool
	Sanitize                         []string
}
