// Package actioncache 按构建动作的声明输入和实际读取内容复用输出。
// 声明键定位依赖发现记录，完整动作键定位输出清单，文件内容再按各自的摘要存放。
package actioncache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/platform"
	"cpx/internal/timings"
)

// Input 表示原生命令的一个输入。LogicalPath 让临时文件能以稳定名称参与计算，
// 同一会话中的 Artifact 还可推迟到工具实际需要时才写入 Path。
type Input struct {
	Path        string
	Kind        string
	LogicalPath string
	Artifact    *Artifact
	// 将调用方检查过的内容与本次计算键使用的字节绑定。这里使用不带算法前缀的小写十六进制。
	ExpectedSHA256 string
}

// ImmutableRoot 指向已由调用方验证过内容和内部链接目标的只读目录，例如工具链或源码存储。
// 缓存可使用整个目录的摘要，前提是使用期间目录保持不变。
type ImmutableRoot struct {
	Path, Digest string
	LogicalPath  string
}

// Setting 记录影响动作结果但没有直接出现在参数中的设置，
// 例如生成头的可见性和探测结果的写法。
type Setting struct {
	Name, Value string
}

// PrebuiltDependencySetting 是消费方动作中记录 SDK 身份的设置名前缀。
const PrebuiltDependencySetting = "dependencies.prebuilt."

// Action 描述一次实际构建动作。Args 用稳定的逻辑路径描述暂存输入输出，
// Execute 必须写入调用方给出的路径。带扫描步骤的编译还要用 -MD 记录完整依赖，
// 供执行后与扫描结果交叉核对。
type Action struct {
	CacheDir       string
	Workspace      string
	Directory      string
	Package        string
	Name           string
	Kind           string
	Target         string // Identifies the diagnostic history for this target triple.
	Profile        string // Identifies the diagnostic history for this build profile.
	TargetName     string // Identifies the build target within its package.
	ToolID         string
	Features       []string
	Settings       []Setting
	Args           []string
	Environment    []string
	Inputs         []Input
	SearchRoots    []string
	ImmutableRoots []ImmutableRoot
	Outputs        []string
	Snapshot       *SearchSnapshot
	UncachedReason string
	// 为不同原生构建暂存区中的生成输入提供稳定的相对位置。
	StagingRoot string
	// 要求所有输入都能核验。无法完整跟踪时必须报错，不允许转为无缓存执行。
	RequireTracked bool
	// 标记 Clang 的 -M -MG 探测。其相对条目可能对应查找失败，
	// 这类结果依赖搜索目录的快照。
	MissingDepfileTarget string
	// 无法证明依赖集合完整时，保留工具原有调用形式，不再额外请求依赖文件。
	OmitUncachedDepfile bool
	// 延迟把已缓存的输出复制到工程目录，改由当前会话返回 Artifact。
	// 仅 Session.Run 可使用此选项，无缓存执行仍须立即安装输出。
	DeferOutputs bool
	// 在首次需要真实输入或输出之前初始化调用方持有的暂存目录，完整命中时可能无需调用。
	PrepareStage func() error
	// 确认在本次语言、平台和配置下，编译器内置及命令行均未定义某个宏。
	// 没有回调或结论不明确时，不得据此跳过头文件验证。
	UndefinedByDriver func(string) bool
	Scan              func(context.Context, string) error
	Execute           func(context.Context, []string, string) error
	paths             []pathMapping
	inputState        *inputValidation
	session           *Session
	materialized      bool
}

// Result 区分是否复用产物和是否执行过依赖扫描。扫描之后仍可能命中缓存，
// Reason 用于解释未命中或无法缓存的具体原因。
type Result struct {
	Key     string
	Hit     bool
	Scanned bool
	Reason  string
	// 会话中的已验证产物与 Action.Outputs 按下标一一对应。
	Artifacts []*Artifact
	// 仅会话中成功跟踪的动作提供此回调，供下游动作完成后再次核验上游输入。
	Verify      func() error
	declaredKey string
}

// fileInput 以逻辑路径、输入角色和内容摘要描述单个文件，避免仅凭文件名或修改时间复用结果。
type fileInput struct {
	Path   string
	Kind   string
	Digest string
}

// rootInput 关联一个搜索目录或不可变输入根及其摘要，不同目录的同名文件仍能区分。
type rootInput struct {
	Path   string
	Digest string
}

// baseKey 汇总扫描前已经知道的输入。参数和输出名保留顺序，特性与设置按确定顺序记录，
// 供依赖发现阶段定位可复核的先前读取列表。
type baseKey struct {
	Workspace      string
	Directory      string
	Kind           string
	ToolID         string
	Args           []string
	Environment    []string
	Inputs         []fileInput
	SearchRoots    []rootInput
	ImmutableRoots []rootInput
	OutputNames    []string
	Features       []string  `json:",omitempty"`
	Settings       []Setting `json:",omitempty"`
}

// evidence 在声明输入上补充编译器实际读取的文件，二者共同决定最终动作键。
type evidence struct {
	Base  baseKey
	Reads []fileInput
}

// errChanged 标记扫描、执行或恢复期间发生的输入变化，外层据此丢弃暂存结果并重试。
var errChanged = errors.New("action inputs changed during execution")

// ErrTimeMacro 表示扫描无法证明日期或时间宏的展开可复现，此时不能发布可复用的动作记录。
var ErrTimeMacro = errors.New("time-dependent preprocessor macro")

// UnverifiedInput 让扫描器保留无法验证的原因，调用方再按跟踪策略选择报错或跳过缓存。
func UnverifiedInput(reason string) error { return fmt.Errorf("%w: %s", errUntracked, reason) }

// Run 在独立调用中查找或执行动作并安装独立的输出副本。
// 延迟写出依赖会话持有的缓存保护，不能由此入口返回。
func Run(ctx context.Context, a Action) (Result, error) {
	if a.DeferOutputs {
		return Result{}, errors.New("deferred action outputs require an action cache session")
	}
	return runAction(ctx, a)
}

// runAction 规范化输入后为单次调用或已有会话安排缓存访问。
// 未提供工具身份时不能构造可靠的动作键，输入发生变化时则用新快照有限重试。
func runAction(ctx context.Context, a Action) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := prepare(&a); err != nil {
		return Result{}, err
	}
	if a.CacheDir != "" && a.session == nil {
		release, err := (store{a.CacheDir}).lease(ctx, platform.SharedLease)
		if err != nil {
			return Result{}, err
		}
		defer release()
	}
	staged := actionStage{destinations: a.Outputs, prepare: a.PrepareStage}
	defer staged.cleanup()
	if a.UncachedReason != "" {
		return executeUncached(ctx, a, &staged, false, a.UncachedReason)
	}
	if a.CacheDir == "" || a.ToolID == "" {
		return executeUncached(ctx, a, &staged, false, "no verified cache directory or toolchain identity")
	}
	var scanned bool
	var changed error
	fresh := false
	for range 3 {
		result, err := run(ctx, a, &staged, fresh)
		scanned = scanned || result.Scanned
		if !errors.Is(err, errChanged) {
			result.Scanned = scanned
			return result, err
		}
		// 本轮暂存文件与已失效的输入对应。下一次必须重新检查目录，并清除旧扫描和编译输出。
		changed = err
		fresh = true
		if err := staged.clear(); err != nil {
			return Result{Scanned: scanned}, err
		}
	}
	return Result{Scanned: scanned}, fmt.Errorf("%s: %w after 3 attempts", a.Name, changed)
}

// prepare 在动作副本上统一路径和集合顺序，检查同一输出是否存在多个路径别名。
// 来自其他会话的产物可能已失去保护，不能作为延迟输入。
func prepare(a *Action) error {
	if a.Execute == nil || len(a.Outputs) == 0 {
		return errors.New("action needs an execution function and at least one output")
	}
	var err error
	a.Workspace, err = filepath.Abs(a.Workspace)
	if err != nil {
		return err
	}
	if a.CacheDir != "" {
		a.CacheDir, err = filepath.Abs(a.CacheDir)
		if err != nil {
			return err
		}
	}
	a.Directory = actionPath(a.Workspace, a.Directory)
	if a.StagingRoot != "" {
		a.StagingRoot = actionPath(a.Workspace, a.StagingRoot)
	}
	a.Inputs = slices.Clone(a.Inputs)
	for i := range a.Inputs {
		input := &a.Inputs[i]
		if input.Artifact != nil && (a.session == nil || input.Artifact.session != a.session || input.Path == "") {
			return fmt.Errorf("action input %q requires a path and an artifact from the active session", input.Path)
		}
		input.Path = actionPath(a.Workspace, input.Path)
	}
	a.ImmutableRoots = slices.Clone(a.ImmutableRoots)
	for i := range a.ImmutableRoots {
		a.ImmutableRoots[i].Path = actionPath(a.Workspace, a.ImmutableRoots[i].Path)
		if a.ImmutableRoots[i].Digest == "" {
			a.UncachedReason = "immutable input tree has no verified digest"
		}
	}
	a.Environment = effectiveEnvironment(a.Environment)
	a.Features = slices.Compact(slices.Sorted(slices.Values(a.Features)))
	a.Settings = slices.Clone(a.Settings)
	slices.SortFunc(a.Settings, func(a, b Setting) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	a.Outputs = slices.Clone(a.Outputs)
	outputs := make(map[string]bool)
	for i := range a.Outputs {
		a.Outputs[i] = actionPath(a.Workspace, a.Outputs[i])
		if outputs[pathID(a.Outputs[i])] {
			return fmt.Errorf("duplicate action output %s", a.Outputs[i])
		}
		outputs[pathID(a.Outputs[i])] = true
	}
	a.SearchRoots = searchRoots(*a)
	a.paths = pathMappings(*a)
	a.inputState = &inputValidation{}
	return nil
}

// effectiveEnvironment 从后向前保留每个变量最后一次赋值，再排序得到稳定的环境表示。
// 名称按宿主的大小写规则比较。
func effectiveEnvironment(env []string) []string {
	var effective []string
	seen := make(map[string]bool)
	for i := len(env) - 1; i >= 0; i-- {
		entry := env[i]
		key, _, ok := strings.Cut(entry, "=")
		if key == "" || !ok {
			// Windows 的驱动器状态键以等号开头，需要从第二个等号处分隔变量值。
			key = entry
			if strings.HasPrefix(entry, "=") {
				if n := strings.IndexByte(entry[1:], '='); n >= 0 {
					key = entry[:n+1]
				}
			}
		}
		key = pathID(key)
		if !seen[key] {
			effective = append(effective, entry)
			seen[key] = true
		}
	}
	slices.Sort(effective)
	return effective
}

// run 处理一次缓存查找或执行。先用声明键串行化同一组输入，再合并已核验的实际读取列表，
// 只有完整键和产物内容都匹配时才可跳过执行。
func run(ctx context.Context, a Action, staged *actionStage, fresh bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	readDone := timings.Start(ctx, timings.CacheRead)
	before, err := readBase(a, fresh)
	readDone()
	if errors.Is(err, errUntracked) {
		return executeUncached(ctx, a, staged, false, err.Error())
	}
	if err != nil {
		return Result{}, err
	}
	preliminary := fingerprint(declaredKeyDomain, before)
	s := store{a.CacheDir}
	release, err := s.lock(ctx, preliminary)
	if err != nil {
		return Result{}, err
	}
	defer release()

	result := Result{Reason: "verified action unavailable", declaredKey: preliminary}
	current := evidence{Base: before}
	// 发现记录只是待验证的线索。文件内容变化或记录缺失时，仍须运行依赖扫描。
	if a.Scan != nil {
		readDone = timings.Start(ctx, timings.CacheRead)
		current.Reads = s.discovered(preliminary)
		reuse := current.Reads != nil && filesMatch(a, current.Reads)
		readDone()
		if !reuse {
			result.Scanned = true
			if err := a.prepareExecution(ctx, staged); err != nil {
				return result, err
			}
			if err := timings.Command(ctx, timings.Scan, func(ctx context.Context) error { return a.Scan(ctx, staged.scan) }); err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				if a.RequireTracked {
					return result, err
				}
				if errors.Is(err, ErrTimeMacro) || errors.Is(err, errUntracked) {
					return executeUncached(ctx, a, staged, true, err.Error())
				}
				return executeUncached(ctx, a, staged, true, "dependency scan was unavailable")
			}
			current.Reads, err = readDependencies(a, staged.scan)
			if errors.Is(err, errUntracked) {
				return executeUncached(ctx, a, staged, true, err.Error())
			}
			if err != nil {
				return result, err
			}
		}
	}
	// 将本轮读取集合纳入最终键。同一键曾产生不同输出时，隔离记录优先于现有缓存映射。
	result.Key = fingerprint("action/v2", current)
	if s.conflicted(result.Key) {
		return executeUncached(ctx, a, staged, result.Scanned, errConflictingOutputs.Error())
	}
	readDone = timings.Start(ctx, timings.CacheRead)
	manifest, hit := s.matchOutputs(result.Key, a.Outputs)
	// 延迟输出模式也必须验证所有内容对象，不能仅凭清单存在就报告命中。
	if hit && a.DeferOutputs {
		hit = s.verifyOutputs(manifest)
	} else if hit {
		if err := staged.ensure(); err != nil {
			return result, err
		}
		hit = s.restore(manifest, staged.outputs)
	}
	readDone()
	if hit {
		// 恢复输出时输入也可能变化。复核成功且未取消，才可把暂存结果放入工程目录。
		if err := verifyInputs(a, preliminary, current.Reads); err != nil {
			return result, err
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !a.DeferOutputs {
			if err := staged.install(a.Outputs); err != nil {
				return result, err
			}
		}
		result.Hit = true
		result.Reason = "verified action restored"
		a.attachArtifacts(&result, manifest)
		a.attachVerifier(&result, preliminary, current.Reads)
		defer timings.Start(ctx, timings.CacheWrite)()
		return result, s.finish(a, preliminary, result, current)
	}
	// 等待同键锁期间原始输入可能已变，在启动编译器之前重新检查。
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged.outputs, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// 扫描看到的依赖和真正编译时的依赖必须一致。前后两次输入校验还能识别
	// 依赖列表未变、文件内容或搜索目录已经改变的情况。
	var observed []fileInput
	var depErr error
	if a.Scan != nil {
		observed, depErr = readDependencies(a, staged.depfile)
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if a.Scan != nil {
		if !a.RequireTracked && errors.Is(depErr, errUntracked) {
			uncached := Result{Scanned: result.Scanned, Reason: depErr.Error()}
			if err := staged.install(a.Outputs); err != nil {
				return uncached, err
			}
			return uncached, s.record(a, uncached, evidence{})
		}
		if depErr != nil {
			return result, depErr
		}
		if !slices.Equal(current.Reads, observed) {
			return result, fmt.Errorf("%w: scan and compiler dependency lists differ", errChanged)
		}
	}
	// 所有输入校验完成后才允许发布。遇到同键异结果时，只有宽松模式可继续使用本次私有输出。
	defer timings.Start(ctx, timings.CacheWrite)()
	manifest, err = s.publish(result.Key, staged.outputs)
	if !a.RequireTracked && errors.Is(err, errConflictingOutputs) {
		uncached := Result{Scanned: result.Scanned, Reason: err.Error()}
		if err := staged.install(a.Outputs); err != nil {
			return uncached, err
		}
		return uncached, s.record(a, uncached, evidence{})
	} else if err != nil {
		return result, err
	}
	if !a.DeferOutputs {
		if err := staged.install(a.Outputs); err != nil {
			return result, err
		}
	}
	a.attachArtifacts(&result, manifest)
	a.attachVerifier(&result, preliminary, current.Reads)
	return result, s.finish(a, preliminary, result, current)
}

// attachVerifier 把本次验证的声明键和读取列表留给会话，方便发布最终视图之前再次检查。
func (a Action) attachVerifier(result *Result, preliminary string, reads []fileInput) {
	if a.session != nil {
		result.Verify = func() error { return verifyInputs(a, preliminary, reads) }
	}
}

// execute 将链接和归档计入链接阶段，其余动作计入编译阶段，沙箱准备由计时器单独扣除。
func (a Action) execute(ctx context.Context, outputs []string, depfile string) error {
	phase := timings.Compile
	if a.Kind == "link" || a.Kind == "archive" {
		phase = timings.Link
	}
	return timings.Command(ctx, phase, func(ctx context.Context) error { return a.Execute(ctx, outputs, depfile) })
}

// executeUncached 在允许放弃跟踪时仍通过暂存目录执行并安装输出，只记录诊断原因，
// 不把缺少输入证据的结果发布为可复用动作。
func executeUncached(ctx context.Context, a Action, staged *actionStage, scanned bool, reason string) (Result, error) {
	result := Result{Reason: reason, Scanned: scanned}
	if a.RequireTracked {
		return result, fmt.Errorf("%s cannot certify action inputs: %s", a.Name, reason)
	}
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil && !a.OmitUncachedDepfile {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged.outputs, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := staged.install(a.Outputs); err != nil {
		return result, err
	}
	if a.CacheDir != "" {
		return result, (store{a.CacheDir}).record(a, result, evidence{})
	}
	return result, nil
}

// verifyInputs 强制更新声明输入的快照，并重新核对发现的依赖。
// 文件消失、目录成员变化或依赖内容改变都应触发整次动作重试。
func verifyInputs(a Action, want string, reads []fileInput) error {
	base, err := readBase(a, true)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errUntracked) {
		return errChanged
	}
	if err != nil {
		return err
	}
	if fingerprint(declaredKeyDomain, base) != want {
		return fmt.Errorf("%w: declared files or search directory names changed", errChanged)
	}
	if !filesMatch(a, reads) {
		return fmt.Errorf("%w: a discovered dependency changed", errChanged)
	}
	return nil
}

// declaredKeyDomain 为扫描前的声明键指定独立的摘要域，避免与相同编码的完整动作键混用。
const declaredKeyDomain = "action-declared/v2"
