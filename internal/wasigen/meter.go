package wasigen

import "fmt"

// 新增的全局变量通过保留名称导出给宿主。所有位均为一的值专门表示超出执行预算，
// 不能用作普通初始额度。
const (
	meterFuelExport    = "__cpx_wasi_fuel_v1"
	fuelExhaustedValue = ^uint64(0)
)

// meterState 记录计量改写后供宿主读取的全局计数器名称，
// 以便在陷阱发生后区分预算耗尽和其他执行错误。
type meterState struct {
	fuelGlobal string
}

// instrumentModule 在运行时已验证的原始模块上添加执行计量。
// 把计数器和临时变量追加到原全局表末尾，
// 保留所有原索引。原客体代码无法引用这两项新增状态，计数器导出仅供宿主读取。
func instrumentModule(module []byte, budget uint64) ([]byte, meterState, error) {
	if budget == 0 || budget == fuelExhaustedValue {
		return nil, meterState{}, fmt.Errorf("invalid WASM execution budget")
	}
	layout, err := parseMeterLayout(module)
	if err != nil {
		return nil, meterState{}, err
	}
	m := newMeterCode(layout.globals)
	output := append(make([]byte, 0, len(module)), wasmHeader...)
	var globals, exports bool
	// 在遇到相应节或更靠后的节时补入全局变量和导出，原节若存在则扩展其向量，避免重复写节。
	for _, section := range layout.sections {
		if !globals && section.id >= wasmGlobalSection {
			globals = true
			var original []byte
			if section.id == wasmGlobalSection {
				original = section.body
			}
			output = appendMeterSection(output, wasmGlobalSection, appendMeterGlobals(original, budget))
		}
		if !exports && section.id >= wasmExportSection {
			exports = true
			var original []byte
			if section.id == wasmExportSection {
				original = section.body
			}
			output = appendMeterSection(output, wasmExportSection, appendMeterExport(original, layout.globals))
		}
		switch section.id {
		case wasmGlobalSection, wasmExportSection:
			continue
		case wasmTableSection, wasmMemorySection:
			section.body = boundMeterLimits(section.id, section.body)
		case wasmCodeSection:
			section.body, err = m.rewriteCode(section.body)
			if err != nil {
				return nil, meterState{}, err
			}
		}
		output = appendMeterSection(output, section.id, section.body)
		if len(output) > meterOutputBytes {
			return nil, meterState{}, fmt.Errorf("instrumented WASM module exceeds %d bytes", meterOutputBytes)
		}
	}
	if !globals {
		output = appendMeterSection(output, wasmGlobalSection, appendMeterGlobals(nil, budget))
	}
	if !exports {
		output = appendMeterSection(output, wasmExportSection, appendMeterExport(nil, layout.globals))
	}
	return output, meterState{fuelGlobal: meterFuelExport}, nil
}

// appendWasmU32 以无符号 LEB128 编码写入节长度、索引或向量元素数，
// 每个字节携带七位有效数据。
func appendWasmU32(out []byte, value uint32) []byte {
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

// appendWasmI64 使用有符号 LEB128 编码 i64 常量，
// 只有剩余位与当前字节的符号位一致时才停止。
func appendWasmI64(out []byte, value int64) []byte {
	for {
		low := byte(value & 0x7f)
		value >>= 7
		if value == 0 && low&0x40 == 0 || value == -1 && low&0x40 != 0 {
			return append(out, low)
		}
		out = append(out, low|0x80)
	}
}

// appendMeterSection 用改写后正文的实际长度重新编码节头，再附上该节的完整正文。
func appendMeterSection(out []byte, id byte, body []byte) []byte {
	out = appendWasmU32(append(out, id), uint32(len(body)))
	return append(out, body...)
}

// incrementWasmVector 扩展已校验向量的计数并保留原始元素字节。
// 原节缺失时直接生成新增元素的计数。
func incrementWasmVector(original []byte, extra uint32) []byte {
	if len(original) == 0 {
		return appendWasmU32(nil, extra)
	}
	r := meterReader{data: original}
	count := r.u32()
	out := appendWasmU32(make([]byte, 0, len(original)+32), count+extra)
	return append(out, r.data...)
}

// appendMeterGlobals 追加可变 i64 预算与可变 i32 临时值，
// 临时值用来保存批量指令的栈顶操作数。
func appendMeterGlobals(original []byte, budget uint64) []byte {
	out := incrementWasmVector(original, 2)
	out = append(out, 0x7e, 0x01, 0x42) // mutable i64, i64.const
	out = appendWasmI64(out, int64(budget))
	// 结束计数器的初始化表达式，再将批量操作的临时变量初始化为零。
	return append(out, 0x0b, 0x7f, 0x01, 0x41, 0, 0x0b)
}

// appendMeterExport 将预算计数器按保留名称导出，供运行时在命令结束后查询。
func appendMeterExport(original []byte, index uint32) []byte {
	out := appendWasmU32(incrementWasmVector(original, 1), uint32(len(meterFuelExport)))
	out = append(out, meterFuelExport...)
	return appendWasmU32(append(out, 3), index) // global export
}

// boundMeterLimits 保留已核实的初始大小，
// 为每张表和线性内存显式写出经沙箱上限约束的最大值。
func boundMeterLimits(section byte, original []byte) []byte {
	r := meterReader{data: original}
	count := r.u32()
	out := appendWasmU32(nil, count)
	for range count {
		maximum := uint32(meterMemoryPages)
		if section == wasmTableSection {
			out = append(out, r.referenceType())
			maximum = meterTableSize
		}
		minimum, maximum := r.limits(maximum)
		out = appendWasmU32(append(out, 1), minimum)
		out = appendWasmU32(out, maximum)
	}
	return out
}

// meterCode 按成本类型保存可复用的计量指令片段，index 是新增预算全局变量的索引。
type meterCode struct {
	index uint32
	fuel  [meterTableEntries + 1][]byte
}

// newMeterCode 预先编码计量逻辑。普通指令消耗一个单位，批量操作还要按长度付费，
// 结构分隔符不扣费。
func newMeterCode(index uint32) meterCode {
	m := meterCode{index: index}
	readFuel := appendWasmU32([]byte{0x23}, index) // global.get
	writeFuel := appendWasmU32([]byte{0x24}, index)
	// 预算不足时先写入全一位的耗尽标记再触发陷阱，避免把客体自身触发的陷阱误判为超限。
	trap := appendWasmU32([]byte{0x04, 0x40, 0x42, 0x7f, 0x24}, index) // if; i64.const -1; global.set
	trap = append(trap, 0x00, 0x0b)                                    // unreachable; end
	unit := append(append([]byte{}, readFuel...), 0x50)                // i64.eqz
	unit = append(unit, trap...)
	unit = append(unit, readFuel...)
	unit = append(unit, 0x42, 0x01, 0x7d) // i64.const 1; i64.sub
	unit = append(unit, writeFuel...)
	m.fuel[meterUnit] = unit
	readSize := appendWasmU32([]byte{0x23}, index+1)
	writeSize := appendWasmU32([]byte{0x24}, index+1)
	for cost := meterMemoryBytes; cost <= meterTableEntries; cost++ {
		size := append(append([]byte{}, readSize...), 0xad) // i64.extend_i32_u
		switch cost {
		case meterMemoryBytes:
			// 批量访问内存按每 64 字节加收一个单位，不足 64 字节也算一份。
			size = append(size, 0x42, 0x3f, 0x7c, 0x42, 0x06, 0x88) // (size + 63) >> 6
		case meterMemoryGrow:
			// 每页为 64 KiB，按 64 字节折算，一页增加 1024 个单位。
			size = append(size, 0x42, 0x0a, 0x86) // size << 10
		case meterTableEntries:
			// 操作表时每个表项额外消耗一个单位。
		}
		// 暂存原栈顶长度，用无符号比较确认余额足够后再扣减，最后压回原长度供真正的指令使用。
		charge := append(append([]byte{}, unit...), writeSize...)
		charge = append(charge, readFuel...)
		charge = append(charge, size...)
		charge = append(charge, 0x54) // i64.lt_u
		charge = append(charge, trap...)
		charge = append(charge, readFuel...)
		charge = append(charge, size...)
		charge = append(charge, 0x7d) // i64.sub
		charge = append(charge, writeFuel...)
		m.fuel[cost] = append(charge, readSize...)
	}
	return m
}

// rewriteCode 保留每个函数的局部变量声明，在指令前插入相应计量片段，
// 检查扩展后大小再重写函数体长度。
func (m meterCode) rewriteCode(code []byte) ([]byte, error) {
	reader := meterReader{data: code}
	count := reader.u32()
	out := appendWasmU32(nil, count)
	for range count {
		original := reader.take(reader.u32())
		body := meterReader{data: original}
		readMeterLocals(&body)
		locals := original[:len(original)-len(body.data)]
		modified := append(make([]byte, 0, len(original)), locals...)
		err := walkMeterInstructions(&body, m.index, func(instruction []byte, cost meterCost) error {
			if len(out)+len(modified)+len(m.fuel[cost])+len(instruction)+5 > meterOutputBytes {
				return fmt.Errorf("instrumented WASM code exceeds %d bytes", meterOutputBytes)
			}
			modified = append(modified, m.fuel[cost]...)
			modified = append(modified, instruction...)
			return nil
		})
		if err != nil {
			return nil, err
		}
		out = appendWasmU32(out, uint32(len(modified)))
		out = append(out, modified...)
	}
	return out, reader.finish()
}
