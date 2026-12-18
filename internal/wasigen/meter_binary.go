package wasigen

import (
	"bytes"
	"errors"
	"fmt"
)

// 在运行时解析和分配内存前，分别限制模块大小、执行结构数量和改写后的代码体积。
const (
	meterInputBytes  = 4 << 20
	meterOutputBytes = 8 << 20
	meterMemoryPages = 1024
	meterTableSize   = 16 << 10
	meterTableCount  = 4
	meterFunctions   = 4096
	meterTypes       = 2048
	meterGlobals     = 1024
	meterSegments    = 1024
	meterLocalCount  = 1024
	meterLocalTotal  = 64 << 10
	meterCodeBytes   = 256 << 10
	meterOps         = 100_000
)

// wasmHeader 包含 WebAssembly 魔数和版本号，改写结果也必须保留相同文件头。
const wasmHeader = "\x00asm\x01\x00\x00\x00"

// 按 WebAssembly 二进制格式的标准节编号排列。编号零留给自定义节，
// 插入新节时还要遵循实际布局顺序。
const (
	wasmTypeSection = iota + 1
	wasmImportSection
	wasmFunctionSection
	wasmTableSection
	wasmMemorySection
	wasmGlobalSection
	wasmExportSection
	wasmStartSection
	wasmElementSection
	wasmCodeSection
	wasmDataSection
	wasmDataCountSection
)

// meterSection 保存通过预检的标准节编号与原始正文，改写时只重新生成需要变化的节。
type meterSection struct {
	id   byte
	body []byte
}

// meterReader 用剩余字节切片表示读取位置，统一保留首个解析错误，
// 让后续字段读取不会覆盖失败原因。
type meterReader struct {
	data []byte
	err  error
}

// reject 只记录第一次违规，避免截断或越界引起的后续错误淹没真实原因。
func (r *meterReader) reject(reason string) {
	if r.err == nil {
		r.err = errors.New(reason)
	}
}

// take 检查剩余长度后消费一段字节，发生错误时不继续推进读取位置。
func (r *meterReader) take(size uint32) []byte {
	if r.err != nil {
		return nil
	}
	if uint64(size) > uint64(len(r.data)) {
		r.reject("truncated WASM binary")
		return nil
	}
	data := r.data[:size]
	r.data = r.data[size:]
	return data
}

// next 消费单个字节。失败时返回零占位，调用方通过累计错误区分真实的零值与截断输入。
func (r *meterReader) next() byte {
	if data := r.take(1); data != nil {
		return data[0]
	}
	return 0
}

// u32 读取最多五字节的无符号 LEB128 数，最后一字节仅允许低四位有效。
func (r *meterReader) u32() uint32 {
	var value uint32
	for shift := range 5 {
		low := r.next()
		if shift == 4 && low > 0x0f {
			r.reject("invalid WASM u32 encoding")
			return 0
		}
		value |= uint32(low&0x7f) << (7 * shift)
		if low < 0x80 {
			return value
		}
	}
	return value
}

// signed 在限定字节数内跳过有符号立即数，完整的数值与类型合法性仍由运行时验证。
func (r *meterReader) signed(maxBytes int) {
	for range maxBytes {
		if r.next() < 0x80 {
			return
		}
	}
	r.reject("invalid WASM signed integer encoding")
}

// count 解码向量数量并在进入循环前检查预算，超限后返回零防止继续按异常数量遍历。
func (r *meterReader) count(limit uint32) uint32 {
	value := r.u32()
	if value > limit {
		r.reject("WASM vector exceeds the sandbox limit")
		return 0
	}
	return value
}

// finish 检查本节或函数是否恰好读完，拒绝解析器未能解释的尾部字节。
func (r *meterReader) finish() error {
	if r.err == nil && len(r.data) != 0 {
		r.reject("unexpected trailing WASM section or function bytes")
	}
	return r.err
}

// referenceType 只接受当前解释器支持的函数引用和外部引用类型。
func (r *meterReader) referenceType() byte {
	value := r.next()
	if value != 0x70 && value != 0x6f {
		r.reject("unsupported WASM reference type")
	}
	return value
}

// valueType 检查声明中的数值和引用类型，排除当前计量实现未支持的向量等类型。
func (r *meterReader) valueType() {
	switch r.next() {
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x70, 0x6f:
	default:
		r.reject("unsupported WASM value type")
	}
}

// limits 核验初始值和可选最大值，最大值缺省时补上沙箱上限，显式值更小时沿用较严格的限制。
func (r *meterReader) limits(maxInitial uint32) (uint32, uint32) {
	flags := r.u32()
	if flags > 1 {
		r.reject("unsupported WASM table or memory limits")
	}
	minimum := r.count(maxInitial)
	maximum := maxInitial
	if flags == 1 {
		declared := r.u32()
		if declared < minimum {
			r.reject("WASM table or memory maximum is below its minimum")
		}
		maximum = min(declared, maxInitial)
	}
	return minimum, maximum
}

// constantExpr 识别 Core 2 支持的初始化指令及其结束标记。
// 指令类型、索引和使用位置由运行时在改写前验证。
func (r *meterReader) constantExpr() {
	switch r.next() {
	case 0x41:
		r.signed(5)
	case 0x42:
		r.signed(10)
	case 0x43:
		r.take(4)
	case 0x44:
		r.take(8)
	case 0x23, 0xd2:
		r.u32()
	case 0xd0:
		r.referenceType()
	default:
		r.reject("unsupported WASM constant expression")
	}
	if r.next() != 0x0b {
		r.reject("invalid WASM constant expression terminator")
	}
}

// meterLayout 保存待改写的标准节和原始全局变量总数，后者也是计量全局变量可用的首个索引。
type meterLayout struct {
	sections []meterSection
	globals  uint32
}

// validateMeterInput 在运行时验证原始模块前限制各结构的规模，
// 防止仅靠伪造的巨大向量计数就在执行前触发过量分配。
func validateMeterInput(module []byte) error {
	_, err := parseMeterLayout(module)
	return err
}

// parseMeterLayout 顺序预检模块结构，按节类型限制向量和函数体规模，
// 并验证每一节都被完整消费。
func parseMeterLayout(module []byte) (meterLayout, error) {
	if len(module) > meterInputBytes || !bytes.HasPrefix(module, []byte(wasmHeader)) {
		return meterLayout{}, fmt.Errorf("invalid WASM header or module exceeds %d bytes", meterInputBytes)
	}
	layout := meterLayout{}
	reader := meterReader{data: module[len(wasmHeader):]}
	var seen [wasmDataCountSection + 1]bool
	var instructions, locals uint32
	for sections := 0; len(reader.data) != 0 && reader.err == nil; sections++ {
		if sections >= 64 {
			return meterLayout{}, fmt.Errorf("too many WASM sections")
		}
		id := reader.next()
		size := reader.u32()
		body := reader.take(size)
		if reader.err != nil {
			break
		}
		// 自定义节不参与执行，其中的代码偏移可能在改写后失效，因此检查名称边界后不再转写。
		if id == 0 {
			custom := meterReader{data: body}
			custom.take(custom.count(1024))
			if custom.err != nil {
				return meterLayout{}, custom.err
			}
			continue
		}
		if id > wasmDataCountSection || seen[id] {
			return meterLayout{}, fmt.Errorf("unsupported or repeated WASM section %d", id)
		}
		seen[id] = true
		// 不允许模块在实例化阶段自动启动，宿主必须先确认计数器可访问，再调用 WASI 入口。
		if id == wasmStartSection {
			return meterLayout{}, fmt.Errorf("WASM Core start section is forbidden; export the WASI _start function")
		}
		section := meterReader{data: body}
		switch id {
		case wasmTypeSection:
			preflightTypes(&section)
		case wasmImportSection:
			preflightImports(&section)
		case wasmFunctionSection:
			for range section.count(meterFunctions) {
				section.u32()
			}
		case wasmTableSection:
			for range section.count(meterTableCount) {
				section.referenceType()
				section.limits(meterTableSize)
			}
		case wasmMemorySection:
			for range section.count(1) {
				section.limits(meterMemoryPages)
			}
		case wasmGlobalSection:
			layout.globals = section.count(meterGlobals)
			for range layout.globals {
				section.valueType()
				if section.next() > 1 {
					section.reject("unsupported WASM global mutability")
				}
				section.constantExpr()
			}
		case wasmExportSection:
			preflightExports(&section, layout.globals)
		case wasmElementSection:
			preflightElements(&section)
		case wasmCodeSection:
			preflightCode(&section, layout.globals, &instructions, &locals)
		case wasmDataSection:
			preflightData(&section)
		case wasmDataCountSection:
			section.count(meterSegments)
		}
		if err := section.finish(); err != nil {
			return meterLayout{}, fmt.Errorf("WASM section %d: %w", id, err)
		}
		layout.sections = append(layout.sections, meterSection{id: id, body: body})
	}
	if err := reader.finish(); err != nil {
		return meterLayout{}, err
	}
	return layout, nil
}

// preflightTypes 检查函数类型向量，分别限制每个签名中的参数和返回值数量。
func preflightTypes(r *meterReader) {
	for range r.count(meterTypes) {
		if r.next() != 0x60 {
			r.reject("unsupported WASM function type")
		}
		for range r.count(128) {
			r.valueType()
		}
		for range r.count(32) {
			r.valueType()
		}
	}
}

// preflightImports 限制模块名、导入名与导入数量，只允许函数导入。
// 具体宿主函数在编译原模块后另行核对。
func preflightImports(r *meterReader) {
	for range r.count(128) {
		r.take(r.count(1024))
		r.take(r.count(1024))
		if r.next() != 0 {
			r.reject("only WASM function imports are allowed")
		}
		r.u32()
	}
}

// preflightExports 禁止占用计量导出的保留名称，原模块导出的全局索引也必须处于原始范围内。
func preflightExports(r *meterReader, globals uint32) {
	for range r.count(4096) {
		name := r.take(r.count(1024))
		if bytes.Equal(name, []byte(meterFuelExport)) {
			r.reject("WASM module uses the reserved fuel export")
		}
		kind := r.next()
		if kind > 3 {
			r.reject("unsupported WASM export kind")
		}
		index := r.u32()
		if kind == 3 && index >= globals {
			r.reject("WASM global export is outside the original global space")
		}
	}
}

// preflightElements 按标志区分表索引、偏移初始化式及元素表示，跨段累计元素数量，
// 防止拆段绕开上限。
func preflightElements(r *meterReader) {
	var elements uint32
	for range r.count(meterSegments) {
		flags := r.u32()
		if flags > 7 {
			r.reject("unsupported WASM element segment")
		}
		if flags == 2 || flags == 6 {
			r.u32()
		}
		if flags&1 == 0 {
			r.constantExpr()
		}
		if flags != 0 && flags != 4 {
			if flags&4 != 0 {
				r.referenceType()
			} else if r.next() != 0 {
				r.reject("unsupported WASM element kind")
			}
		}
		count := r.count((64 << 10) - elements)
		elements += count
		for range count {
			if flags&4 == 0 {
				r.u32()
			} else {
				r.constantExpr()
			}
		}
	}
}

// preflightData 解析主动或被动数据段的索引和偏移字段，在声明的字节范围内跳过载荷。
func preflightData(r *meterReader) {
	for range r.count(meterSegments) {
		switch r.u32() {
		case 0:
			r.constantExpr()
		case 1:
		case 2:
			r.u32()
			r.constantExpr()
		default:
			r.reject("unsupported WASM data segment")
		}
		r.take(r.count(meterInputBytes))
	}
}
