package resolve

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"cpx/internal/model"
)

// RegistryMigration is a reviewable source change. The plan binds the original
// and proposed bytes, including member comments and exact lock evidence.
type RegistryMigration struct {
	Format       int                `json:"format"`
	From         string             `json:"from"`
	To           string             `json:"to"`
	Files        []MigrationFile    `json:"files"`
	Removed      []MigrationPackage `json:"removed"`
	Added        []MigrationPackage `json:"added"`
	RemovedEdges []MigrationEdge    `json:"removed_edges"`
	AddedEdges   []MigrationEdge    `json:"added_edges"`
	PlanSHA256   string             `json:"plan_sha256"`
	Applied      bool               `json:"applied"`
}

type MigrationFile struct {
	Path   string `json:"path"`
	Before string `json:"before_sha256"`
	After  string `json:"after_sha256"`
}

type MigrationPackage struct {
	PackageSummary
	Archive       string `json:"archive_sha256,omitempty"`
	Tree          string `json:"source_tree_sha256,omitempty"`
	EffectiveTree string `json:"effective_tree_sha256,omitempty"`
	Recipe        string `json:"port_tree_sha256"`
	IndexProof    string `json:"index_proof_sha256,omitempty"`
	RecipeProof   string `json:"port_proof_sha256,omitempty"`
}

type MigrationEdge struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Context string   `json:"context"`
	Name    string   `json:"name"`
	Request string   `json:"request"`
	Domains []string `json:"domains"`
}

type migrationRequest struct {
	from, to, apply string
	plan            RegistryMigration
}

func MigrateRegistry(root string, opt Options, from, to, apply string) (RegistryMigration, error) {
	m := &migrationRequest{from: from, to: to, apply: apply}
	if !model.ValidName(from) || !model.ValidName(to) || from == to {
		return m.plan, fmt.Errorf("USAGE: choose two different registry names")
	}
	if apply != "" && !digestValid(apply) {
		return m.plan, fmt.Errorf("USAGE: --apply requires the SHA-256 from the migration preview")
	}
	if opt.Locked || opt.Frozen || opt.Upgrade || len(upgradeTargets(opt)) > 0 {
		return m.plan, fmt.Errorf("USAGE: registry migration must be separate from lock replay and upgrades")
	}
	_, err := run(root, opt, refreshProject, dependencyMutation{migration: m})
	m.plan.Applied = err == nil && apply != ""
	return m.plan, err
}

func migrationDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (m *migrationRequest) review(edit *manifestEdit, before, after []byte, old, next *lockFile) error {
	plan := RegistryMigration{Format: 1, From: m.from, To: m.to}
	for _, change := range edit.all() {
		plan.Files = append(plan.Files, MigrationFile{change.path, migrationDigest(change.before), migrationDigest(change.after)})
	}
	plan.Files = append(plan.Files, MigrationFile{"cpx.lock", migrationDigest(before), migrationDigest(after)})
	remaining := map[string]packageLock{}
	for _, pkg := range next.Packages {
		if strings.HasPrefix(pkg.ID, m.from+"/") {
			return fmt.Errorf("SOURCE_CONFLICT: %s still required by a local package or destination recipe", pkg.ID)
		}
		remaining[pkg.ID] = pkg
	}
	versions := map[string]map[string]bool{}
	for _, pkg := range old.Packages {
		if same, ok := remaining[pkg.ID]; ok {
			if canonical(same) != canonical(pkg) {
				return fmt.Errorf("SOURCE_CONFLICT: migration would change unrelated object %s", pkg.ID)
			}
			delete(remaining, pkg.ID)
			continue
		}
		report := migrationPackage(pkg)
		if report.Source != m.from {
			return fmt.Errorf("SOURCE_CONFLICT: migration would also remove %s", pkg.ID)
		}
		if versions[report.Name] == nil {
			versions[report.Name] = map[string]bool{}
		}
		versions[report.Name][report.Version] = true
		plan.Removed = append(plan.Removed, report)
	}
	for _, id := range sortedKeys(remaining) {
		report := migrationPackage(remaining[id])
		if report.Source != m.to {
			return fmt.Errorf("SOURCE_CONFLICT: unrequested registry package %s", id)
		}
		if required := versions[report.Name]; required != nil && !required[report.Version] {
			return fmt.Errorf("VERSION_CONFLICT: %s would also change upstream version; upgrade separately", id)
		}
		plan.Added = append(plan.Added, report)
	}
	// A destination can already have been used by another member.
	for _, pkg := range next.Packages {
		p := parseLockedPackageID(pkg.ID, pkg.Kind)
		if p.Source == m.to {
			delete(versions[p.Name], p.Version)
		}
	}
	for _, name := range sortedKeys(versions) {
		if len(versions[name]) != 0 {
			return fmt.Errorf("VERSION_CONFLICT: destination does not preserve %s %v", name, sortedKeys(versions[name]))
		}
	}
	left, right := migrationEdges(old), migrationEdges(next)
	plan.RemovedEdges = migrationDifference(left, right)
	plan.AddedEdges = migrationDifference(right, left)
	plan.PlanSHA256 = migrationDigest([]byte(canonical(plan)))
	if m.apply != "" && m.apply != plan.PlanSHA256 {
		return fmt.Errorf("WORKSPACE_CHANGED: migration plan no longer matches the reviewed digest; run cpx registry migrate again")
	}
	m.plan = plan
	return nil
}

func migrationPackage(p packageLock) MigrationPackage {
	return MigrationPackage{PackageSummary: parseLockedPackageID(p.ID, p.Kind), Archive: p.ArchiveSHA256, Tree: p.SourceTreeSHA256, EffectiveTree: p.EffectiveSourceTreeSHA256, Recipe: p.PortTreeSHA256, IndexProof: p.IndexProofSHA256, RecipeProof: p.PortProofSHA256}
}

func migrationEdges(lock *lockFile) map[string]MigrationEdge {
	out := map[string]MigrationEdge{}
	for _, sol := range lock.Solutions {
		for _, e := range sol.Edges {
			k := canonical(e)
			value := out[k]
			if value.From == "" {
				value = MigrationEdge{From: e.From, To: e.To, Context: e.Context, Name: e.Name, Request: e.Request}
			}
			value.Domains = append(value.Domains, sol.Domain+" "+sol.Host+" -> "+sol.Target+" "+sol.Selector)
			out[k] = value
		}
	}
	return out
}

func migrationDifference(a, b map[string]MigrationEdge) []MigrationEdge {
	var changes []MigrationEdge
	for _, k := range sortedKeys(a) {
		if canonical(a[k]) != canonical(b[k]) {
			changes = append(changes, a[k])
		}
	}
	return changes
}
