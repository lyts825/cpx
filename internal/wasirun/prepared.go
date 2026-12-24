package wasirun

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/tetratelabs/wazero"
)

// program 保存已验证但尚未运行的代码。
// 此时没有挂载目录、应用环境、用户内存或打开的应用句柄。
type program struct {
	rt       wazero.Runtime
	mod      wazero.CompiledModule
	shape    moduleShape
	manifest Manifest
}

// close 用独立上下文释放整个运行时，即使原命令已取消也能执行清理。
func (p *program) close() error { return p.rt.Close(context.Background()) }

// PreparedModules 在同一条命令的构建和运行或测试阶段间移交校验结果。
// 每个运行时只有一个所有者，命令结束时统一关闭未取走的模块，包括跳过的测试。零值可用。
type PreparedModules struct {
	mu       sync.Mutex
	programs map[string]*program
	bytes    int
}

// take 按摘要取出并删除模块，将关闭责任移交调用方。累计字节数保留到 Close，
// 限制整个保留周期内接纳的字节总量。
func (s *PreparedModules) take(hash string) *program {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.programs[hash]
	delete(s.programs, hash)
	return p
}

// Close 逐一关闭剩余模块并合并错误，清空索引和累计字节数。已移交给执行方的运行时不受影响。
func (s *PreparedModules) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for _, p := range s.programs {
		err = errors.Join(err, p.close())
	}
	s.programs = nil
	s.bytes = 0
	return err
}

// retain 在数量和字节预算内保留摘要唯一的模块。预算与工作区测试数量无关，
// 未保留的模块下次执行时走与独立 kaede-vm 相同的校验路径。
func (s *PreparedModules) retain(p *program, size int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := p.manifest.SHA256
	if len(s.programs) >= 4 || s.bytes+size > 2<<20 || s.programs[key] != nil {
		return false
	}
	if s.programs == nil {
		s.programs = make(map[string]*program)
	}
	s.programs[key] = p
	s.bytes += size
	return true
}

// Describe 读取文件并按解释器模式验证，不提前生成本机代码。
// 接收者为 nil 时仅返回描述信息，不保留运行时。
func (s *PreparedModules) Describe(ctx context.Context, file string) (Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		return Manifest{}, err
	}
	return s.DescribeBytes(ctx, data)
}

// DescribeBytes 校验已有模块字节，由校验过程计算摘要，避免为检查模块再创建临时文件。
func (s *PreparedModules) DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	return s.describe(ctx, data, "")
}

// describe 接收可选的已核实摘要。未移交给缓存的运行时立即关闭，关闭失败也随描述信息返回。
func (s *PreparedModules) describe(ctx context.Context, data []byte, hash string) (Manifest, error) {
	p, err := prepare(ctx, data, hash)
	if err != nil {
		return Manifest{}, err
	}
	m := p.manifest
	if !s.retain(p, len(data)) {
		return m, p.close()
	}
	// 构建器会补写描述信息，复制其中可变的切片和指针，避免外部改动影响后续核验依据。
	m.Imports = slices.Clone(m.Imports)
	if m.Threads != nil {
		threads := *m.Threads
		m.Threads = &threads
	}
	return m, nil
}
