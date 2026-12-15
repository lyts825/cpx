package wasirun

import (
	"encoding/binary"
	"errors"
	"fmt"
)

var malformed = errors.New("WASI_MODULE_INVALID: malformed WebAssembly section")

type section []byte

func (s *section) take(n uint32) (section, error) {
	if uint64(n) > uint64(len(*s)) {
		return nil, malformed
	}
	part := (*s)[:n]
	*s = (*s)[n:]
	return part, nil
}
func (s *section) number() (uint32, error) {
	value, n := binary.Uvarint(*s)
	if n <= 0 || n > 5 || value > 0xffffffff {
		return 0, malformed
	}
	*s = (*s)[n:]
	return uint32(value), nil
}
func (s *section) block() (section, error) {
	n, err := s.number()
	if err != nil {
		return nil, err
	}
	return s.take(n)
}

// Collect planning inputs during the existing bounds check. Data segments
// (e.g. embedded assets), names and DWARF are not machine code to compile.
type moduleShape struct {
	shared          ThreadRequirements
	codeBytes       int
	functions       int
	functionImports uint32
}

// Bound allocations before decoding. wazero remains the authoritative binary
// validator. Threaded commands may additionally import one bounded env.memory.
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
				// Worker instantiation must not copy initial bytes over live
				// application state. wasm-ld emits guarded passive segments.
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
