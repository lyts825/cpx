package resolve

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"kaede/internal/model"
)

// RegistryMigration 描述一次可复核的注册表迁移。计划绑定原始与拟提交的文件字节，
// 成员清单中的注释或锁文件中的证明改变也会影响确认摘要。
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

// MigrationFile 保存一个工作区文件在迁移前后的摘要，用于识别预览到应用之间的变化。
type MigrationFile struct {
	Path   string `json:"path"`
	Before string `json:"before_sha256"`
	After  string `json:"after_sha256"`
}

// MigrationPackage 将包名和版本与归档、有效源码树、配方及证明关联，
// 便于检查换源后的内容差异。
type MigrationPackage struct {
	PackageSummary
	Archive       string `json:"archive_sha256,omitempty"`
	Tree          string `json:"source_tree_sha256,omitempty"`
	EffectiveTree string `json:"effective_tree_sha256,omitempty"`
	Recipe        string `json:"port_tree_sha256"`
	IndexProof    string `json:"index_proof_sha256,omitempty"`
	RecipeProof   string `json:"port_proof_sha256,omitempty"`
}

// MigrationEdge 汇总一条依赖边出现的求解域及平台组合，迁移时可据此追踪受影响的目标。
type MigrationEdge struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Context string   `json:"context"`
	Name    string   `json:"name"`
	Request string   `json:"request"`
	Domains []string `json:"domains"`
}

// migrationRequest 保存本次换源的两端和可选的确认摘要，预览与应用共用同一套计划计算逻辑。
type migrationRequest struct {
	from, to, apply string
	plan            RegistryMigration
}

// MigrateRegistry 预览或应用注册表迁移。apply 为空时只生成计划，
// 非空时须匹配本次重新计算的摘要，
// 换源过程不同时执行版本升级或锁重放。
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

// migrationDigest 对文件原始字节或规范化的迁移计划计算可直接比较的 SHA-256。
func migrationDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// review 对比新旧锁的包和依赖边。拒绝修改无关对象、保留旧来源或同时更换上游版本，
// 最后把文件摘要及差异一同纳入用户确认的迁移计划。
func (m *migrationRequest) review(edit *manifestEdit, before, after []byte, old, next *lockFile) error {
	plan := RegistryMigration{Format: 1, From: m.from, To: m.to}
	for _, change := range edit.all() {
		plan.Files = append(plan.Files, MigrationFile{change.path, migrationDigest(change.before), migrationDigest(change.after)})
	}
	plan.Files = append(plan.Files, MigrationFile{"kaede.lock", migrationDigest(before), migrationDigest(after)})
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
	// 目标来源可能已被其他成员使用。要检查整个新锁，不能只在新增包中查找原版本。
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
		return fmt.Errorf("WORKSPACE_CHANGED: migration plan no longer matches the reviewed digest; run kaede registry migrate again")
	}
	m.plan = plan
	return nil
}

// migrationPackage 为迁移审阅提取包身份和用于验证内容的摘要，不携带本机下载位置。
func migrationPackage(p packageLock) MigrationPackage {
	return MigrationPackage{PackageSummary: parseLockedPackageID(p.ID, p.Kind), Archive: p.ArchiveSHA256, Tree: p.SourceTreeSHA256, EffectiveTree: p.EffectiveSourceTreeSHA256, Recipe: p.PortTreeSHA256, IndexProof: p.IndexProofSHA256, RecipeProof: p.PortProofSHA256}
}

// migrationEdges 按完整的锁定边归并各个求解域，保留主机、目标和选择摘要用于区分矩阵行。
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

// migrationDifference 按稳定顺序找出仅在第一组中存在或适用范围已变的边，
// 交换参数可计算反向差异。
func migrationDifference(a, b map[string]MigrationEdge) []MigrationEdge {
	var changes []MigrationEdge
	for _, k := range sortedKeys(a) {
		if canonical(a[k]) != canonical(b[k]) {
			changes = append(changes, a[k])
		}
	}
	return changes
}
