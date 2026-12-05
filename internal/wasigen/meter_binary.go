package wasigen

import (
	"bytes"
	"errors"
	"fmt"
)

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

const wasmHeader = "\x00asm\x01\x00\x00\x00"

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

type meterSection struct {
	id   byte
	body []byte
}

type meterReader struct {
	data []byte
	err  error
}

func (r *meterReader) reject(reason string) {
	if r.err == nil {
		r.err = errors.New(reason)
	}
}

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

func (r *meterReader) next() byte {
	if data := r.take(1); data != nil {
		return data[0]
	}
	return 0
}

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

func (r *meterReader) signed(maxBytes int) {
	for range maxBytes {
		if r.next() < 0x80 {
			return
		}
	}
	r.reject("invalid WASM signed integer encoding")
}

func (r *meterReader) count(limit uint32) uint32 {
	value := r.u32()
	if value > limit {
		r.reject("WASM vector exceeds the sandbox limit")
		return 0
	}
	return value
}

func (r *meterReader) finish() error {
	if r.err == nil && len(r.data) != 0 {
		r.reject("unexpected trailing WASM section or function bytes")
	}
	return r.err
}

func (r *meterReader) referenceType() byte {
	value := r.next()
	if value != 0x70 && value != 0x6f {
		r.reject("unsupported WASM reference type")
	}
	return value
}

func (r *meterReader) valueType() {
	switch r.next() {
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x70, 0x6f:
	default:
		r.reject("unsupported WASM value type")
	}
}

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

// constantExpr accepts the Core 2 initializer instructions. The runtime
// validates their types, indices and applicability before instrumentation.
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

type meterLayout struct {
	sections []meterSection
	globals  uint32
}

// validateMeterInput bounds input structures before the original module is
// validated by the runtime. In particular vectors cannot claim huge counts
// and trigger runtime allocations before running any code.
func validateMeterInput(module []byte) error {
	_, err := parseMeterLayout(module)
	return err
}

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
		// Custom metadata does not participate in execution and is omitted
		// after instrumentation since code offsets have changed.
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
