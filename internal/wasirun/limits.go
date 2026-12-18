package wasirun

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// malformed 统一标识截断、数值溢出等二进制结构错误，区别于合法模块超出运行配额。
var malformed = errors.New("WASI_MODULE_INVALID: malformed WebAssembly section")

// section 是指向尚未解析字节的游标。读取子块只截取原有切片，避免按模块声明的长度分配内存。
type section []byte

// take 检查剩余空间后推进游标，若长度越界则保持当前位置。
func (s *section) take(n uint32) (section, error) {
	if uint64(n) > uint64(len(*s)) {
		return nil, malformed
	}
	part := (*s)[:n]
	*s = (*s)[n:]
	return part, nil
}

// number 读取一个无符号 32 位变长整数，既限制编码长度也检查解码值是否越界。
func (s *section) number() (uint32, error) {
	value, n := binary.Uvarint(*s)
	if n <= 0 || n > 5 || value > 0xffffffff {
		return 0, malformed
	}
	*s = (*s)[n:]
	return uint32(value), nil
}

// block 读取长度前缀并切出独立的解析范围，子结构不能越过自身边界。
func (s *section) block() (section, error) {
	n, err := s.number()
	if err != nil {
		return nil, err
	}
	return s.take(n)
}

// moduleShape 在边界检查时收集执行计划所需信息。只用代码节估算编译工作量，
// 排除内嵌资源、名称和 DWARF 调试数据。
type moduleShape struct {
	shared          ThreadRequirements
	codeBytes       int
	functions       int
	functionImports uint32
}

// checkSections 在交给 wazero 完整校验前限制解码时的资源开销。普通导入只允许函数，
// 线程应用还可导入一块有明确上限的 env.memory。
func checkSections(data []byte, shape *moduleShape) error {
	shared := &shape.shared
	if len(data) < 8 || string(data[:8]) != "\x00asm\x01\x00\x00\x00" {
		return malformed
	}
	module := section(data[8:])
	for len(module) > 0 {
		id := module[0]
		module = module[1:]
		s, err := module.block()
		if err != nil {
			return err
		}
		// 自定义节、启动节和数据计数节不采用普通向量格式，不能将开头的整数当作元素数量。
		if id == 0 || id == 8 || id == 12 {
			continue
		}
		n, err := s.number()
		if err != nil {
			return err
		}
		if n > 65536 {
			return fmt.Errorf("WASI_RESOURCE_LIMIT: excessive section %d count", id)
		}
		switch id {
		case 2:
			if n > 256 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: excessive imports")
			}
			for range n {
				ns, err := s.block()
				if err != nil {
					return err
				}
				name, err := s.block()
				if err != nil {
					return err
				}
				kind, err := s.take(1)
				if err != nil {
					return err
				}
				// 标志值 3 同时要求共享属性和显式最大页数。记录成功后，
				// 第二个内存导入会落入非函数导入的拒绝分支。
				if kind[0] == 2 && string(ns) == "env" && string(name) == "memory" && shared.Maximum == 0 {
					flags, err := s.take(1)
					if err != nil || flags[0] != 3 {
						return fmt.Errorf("WASI_IMPORT_DENIED: env.memory must be shared, 32-bit and bounded")
					}
					if shared.Minimum, err = s.number(); err != nil {
						return err
					}
					if shared.Maximum, err = s.number(); err != nil {
						return err
					}
					if shared.Minimum > shared.Maximum || shared.Maximum == 0 || shared.Maximum > maxMemoryPages {
						return fmt.Errorf("WASI_RESOURCE_LIMIT: invalid shared memory limits (maximum 64 MiB)")
					}
					continue
				}
				if kind[0] != 0 {
					return fmt.Errorf("WASI_IMPORT_DENIED: non-function import")
				}
				shape.functionImports++
				if _, err = s.number(); err != nil {
					return err
				}
			}
		case 4:
			if n > 1 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: multiple tables")
			}
			if n == 0 {
				continue
			}
			kind, err := s.take(2)
			if err != nil {
				return err
			}
			if kind[1] != 1 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: an explicit table maximum is required")
			}
			minimum, err := s.number()
			if err != nil {
				return err
			}
			maximum, err := s.number()
			if err != nil {
				return err
			}
			if minimum > 65536 || maximum > 65536 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: table exceeds 65536 entries")
			}
		case 5:
			if n == 0 {
				continue
			}
			if n != 1 || shared.Maximum != 0 {
				return fmt.Errorf("WASI_MODULE_INVALID: multiple memories")
			}
			flags, err := s.take(1)
			if err != nil {
				return err
			}
			if flags[0] > 1 {
				return fmt.Errorf("WASI_IMPORT_DENIED: shared memory must be imported as env.memory")
			}
			initial, err := s.number()
			if err != nil {
				return err
			}
			if initial > maxMemoryPages {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: initial linear memory exceeds 64 MiB")
			}
		case 11:
			if shared.Maximum != 0 {
				// 工作实例创建时不能用初始数据覆盖运行中的共享状态。仅允许被动数据段，
				// 由 wasm-ld 生成的受保护初始化代码负责复制。
				for range n {
					if kind, err := s.number(); err != nil || kind != 1 {
						return fmt.Errorf("WASI_MODULE_INVALID: shared memory requires passive data segments")
					}
					if _, err := s.block(); err != nil {
						return err
					}
				}
			}
		case 10:
			shape.codeBytes, shape.functions = len(s), int(n)
			// 局部变量按组压缩存储。累加展开后的变量总数，防止很短的声明触发大量分配。
			var locals uint64
			for range n {
				body, err := s.block()
				if err != nil {
					return err
				}
				groups, err := body.number()
				if err != nil {
					return err
				}
				for range groups {
					count, err := body.number()
					if err != nil {
						return err
					}
					locals += uint64(count)
					if locals > 1<<20 {
						return fmt.Errorf("WASI_RESOURCE_LIMIT: too many local variables")
					}
					if _, err = body.take(1); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
