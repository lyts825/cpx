package resolve

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// PackageSummary identifies one resolved dependency package for CLI reporting.
type PackageSummary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Revision int    `json:"revision,omitempty"`
	Source   string `json:"source,omitempty"`
}

// PackageUpdate describes a dependency whose resolved version or revision changed.
type PackageUpdate struct {
	Name        string `json:"name"`
	OldVersion  string `json:"old_version"`
	OldRevision int    `json:"old_revision,omitempty"`
	NewVersion  string `json:"new_version"`
	NewRevision int    `json:"new_revision,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ResolutionReport summarizes the outcome and dependency diff of a resolve run.
type ResolutionReport struct {
	TotalPackages int              `json:"total_packages"`
	Added         []PackageSummary `json:"added,omitempty"`
	Removed       []PackageSummary `json:"removed,omitempty"`
	Updated       []PackageUpdate  `json:"updated,omitempty"`
	LockChanged   bool             `json:"lock_changed"`
	ReusedLock    bool             `json:"reused_lock"`
	// LockSHA256 describes the lock after a successful commit. A temporary
	// selection in a project without a lock leaves this empty.
	LockSHA256   string        `json:"-"`
	FetchAllowed bool          `json:"-"`
	Duration     time.Duration `json:"-"`
}

func buildResolutionReport(oldLock, nextLock *lockFile, lockChanged, reusedLock bool, elapsed time.Duration) ResolutionReport {
	report := ResolutionReport{
		LockChanged: lockChanged,
		ReusedLock:  reusedLock,
		Duration:    elapsed,
	}
	if nextLock == nil {
		return report
	}
	report.TotalPackages = countResolvedPackages(nextLock)
	if reusedLock {
		return report
	}
	before := lockPackageMap(oldLock)
	after := lockPackageMap(nextLock)
	for key, nextPkg := range after {
		prevPkg, existed := before[key]
		if !existed {
			report.Added = append(report.Added, nextPkg)
			continue
		}
		if prevPkg.ID != nextPkg.ID || prevPkg.Version != nextPkg.Version || prevPkg.Revision != nextPkg.Revision {
			report.Updated = append(report.Updated, PackageUpdate{
				Name:        nextPkg.Name,
				OldVersion:  prevPkg.Version,
				OldRevision: prevPkg.Revision,
				NewVersion:  nextPkg.Version,
				NewRevision: nextPkg.Revision,
				Source:      nextPkg.Source,
			})
		}
	}
	for key, prevPkg := range before {
		if _, exists := after[key]; !exists {
			report.Removed = append(report.Removed, prevPkg)
		}
	}
	slices.SortFunc(report.Added, func(a, b PackageSummary) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(report.Removed, func(a, b PackageSummary) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(report.Updated, func(a, b PackageUpdate) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.NewVersion, b.NewVersion)
	})
	return report
}

func countResolvedPackages(lock *lockFile) int {
	if lock == nil {
		return 0
	}
	seen := make(map[string]bool)
	for _, pkg := range lock.Packages {
		seen[pkg.ID] = true
	}
	for _, sol := range lock.Solutions {
		rootPkg, _, _ := strings.Cut(sol.Domain, "/")
		if rootPkg != "" {
			seen[rootPkg] = true
		}
		for _, edge := range sol.Edges {
			if edge.To != "" {
				seen[edge.To] = true
			}
		}
	}
	return len(seen)
}

func lockPackageMap(lock *lockFile) map[string]PackageSummary {
	result := make(map[string]PackageSummary)
	if lock == nil {
		return result
	}
	for _, pkg := range lock.Packages {
		summary := parseLockedPackageID(pkg.ID, pkg.Kind)
		key := summary.Name
		if existing, ok := result[key]; ok && existing.Source != summary.Source {
			key = summary.Source + "/" + summary.Name
		}
		result[key] = summary
	}
	for _, sol := range lock.Solutions {
		for _, edge := range sol.Edges {
			switch {
			case strings.HasPrefix(edge.To, "path:"):
				name := edge.Name
				if name == "" {
					name = strings.TrimPrefix(edge.To, "path:")
				}
				if _, exists := result[name]; !exists {
					result[name] = PackageSummary{
						ID:      edge.To,
						Name:    name,
						Version: "path",
						Source:  "path",
					}
				}
			case strings.HasPrefix(edge.To, "prefix:"):
				name := edge.Name
				if name == "" {
					name = strings.TrimPrefix(edge.To, "prefix:")
				}
				if _, exists := result[name]; !exists {
					result[name] = PackageSummary{
						ID:      edge.To,
						Name:    name,
						Version: "sdk",
						Source:  "prefix",
					}
				}
			}
		}
	}
	return result
}

func parseLockedPackageID(id, kind string) PackageSummary {
	if kind == directKind || strings.HasPrefix(id, "direct:") {
		rest := strings.TrimPrefix(id, "direct:")
		name, ver, ok := strings.Cut(rest, "@")
		if !ok {
			return PackageSummary{ID: id, Name: rest, Version: "url", Source: "url"}
		}
		if short, _, hasHash := strings.Cut(ver, "#"); hasHash {
			ver = short
		}
		return PackageSummary{ID: id, Name: name, Version: ver, Source: "url"}
	}
	source, rest, hasSource := strings.Cut(id, "/")
	if !hasSource {
		rest = id
		source = ""
	}
	name, verRev, hasVer := strings.Cut(rest, "@")
	if !hasVer {
		return PackageSummary{ID: id, Name: rest, Source: source}
	}
	ver, revText, hasRev := strings.Cut(verRev, "#")
	rev := 0
	if hasRev {
		rev, _ = strconv.Atoi(revText)
	}
	return PackageSummary{
		ID:       id,
		Name:     name,
		Version:  ver,
		Revision: rev,
		Source:   source,
	}
}
