package wasigen

import "fmt"

type meterCost uint8

const (
	meterStructural meterCost = iota
	meterUnit
	meterMemoryBytes
	meterMemoryGrow
	meterTableEntries
)

func readMeterLocals(r *meterReader) uint32 {
	var total uint32
	for range r.count(meterLocalCount) {
		total += r.count(meterLocalCount - total)
		r.valueType()
	}
	return total
}

func preflightCode(section *meterReader, globals uint32, instructions, locals *uint32) {
	for range section.count(meterFunctions) {
		body := meterReader{data: section.take(section.count(meterCodeBytes))}
		*locals += readMeterLocals(&body)
		if *locals > meterLocalTotal {
			section.reject("WASM function locals exceed the module limit")
			return
		}
		err := walkMeterInstructions(&body, globals, func(_ []byte, cost meterCost) error {
			if cost != meterStructural {
				*instructions++
				if *instructions > meterOps {
					return fmt.Errorf("WASM executable instruction count exceeds %d", meterOps)
				}
			}
			return nil
		})
		if err != nil {
			section.reject(err.Error())
			return
		}
	}
}

func walkMeterInstructions(r *meterReader, globals uint32, visit func([]byte, meterCost) error) error {
	depth := 1
	for depth > 0 && r.err == nil {
		remaining := r.data
		op := r.next()
		cost := r.meterInstruction(op, globals)
		if r.err != nil {
			return r.err
		}
		switch op {
		case 0x02, 0x03, 0x04:
			depth++
			if depth > 1024 {
				return fmt.Errorf("WASM control nesting exceeds the sandbox limit")
			}
		case 0x0b:
			depth--
		}
		if err := visit(remaining[:len(remaining)-len(r.data)], cost); err != nil {
			return err
		}
	}
	return r.finish()
}

func (r *meterReader) meterMemoryIndex() {
	if r.u32() != 0 {
		r.reject("only the default WASM memory is allowed")
	}
}

func (r *meterReader) meterInstruction(op byte, globals uint32) meterCost {
	switch {
	case op == 0x05 || op == 0x0b: // else, end
		return meterStructural
	case op == 0x00 || op == 0x01 || op == 0x0f || op == 0x1a || op == 0x1b || op == 0xd1:
		// unreachable, nop, return, drop, select, ref.is_null
	case op >= 0x02 && op <= 0x04: // block, loop, if
		r.signed(5)
	case op == 0x0c || op == 0x0d || op == 0x10: // br, br_if, call
		r.u32()
	case op == 0x0e: // br_table
		for range r.count(4096) {
			r.u32()
		}
		r.u32()
	case op == 0x11: // call_indirect
		r.u32()
		r.u32()
	case op == 0x1c: // typed select
		for range r.count(1) {
			r.valueType()
		}
	case op >= 0x20 && op <= 0x22 || op == 0x25 || op == 0x26 || op == 0xd2:
		// local.get, local.set, local.tee, table.get, table.set, ref.func
		r.u32()
	case op == 0x23 || op == 0x24: // global.get, global.set
		if r.u32() >= globals {
			r.reject("WASM global access is outside the original global space")
		}
	case op >= 0x28 && op <= 0x3e: // scalar loads and stores
		if r.u32() > 3 {
			r.reject("unsupported WASM memory alignment")
		}
		r.u32()
	case op == 0x3f: // memory.size
		r.meterMemoryIndex()
	case op == 0x40: // memory.grow
		r.meterMemoryIndex()
		return meterMemoryGrow
	case op == 0x41: // i32.const
		r.signed(5)
	case op == 0x42: // i64.const
		r.signed(10)
	case op == 0x43: // f32.const
		r.take(4)
	case op == 0x44: // f64.const
		r.take(8)
	case op >= 0x45 && op <= 0xc4: // numeric Core 2 instructions
	case op == 0xd0: // ref.null
		r.referenceType()
	case op == 0xfc:
		return r.meterMiscInstruction()
	default:
		r.reject(fmt.Sprintf("unsupported WASM opcode 0x%02x", op))
	}
	return meterUnit
}

func (r *meterReader) meterMiscInstruction() meterCost {
	switch op := r.u32(); op {
	case 0, 1, 2, 3, 4, 5, 6, 7: // saturating numeric conversions
	case 8: // memory.init
		r.u32()
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 9, 13, 16: // data.drop, elem.drop, table.size
		r.u32()
	case 10: // memory.copy
		r.meterMemoryIndex()
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 11: // memory.fill
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 12, 14: // table.init, table.copy
		r.u32()
		r.u32()
		return meterTableEntries
	case 15, 17: // table.grow, table.fill
		r.u32()
		return meterTableEntries
	default:
		r.reject(fmt.Sprintf("unsupported WASM 0xfc instruction %d", op))
	}
	return meterUnit
}
