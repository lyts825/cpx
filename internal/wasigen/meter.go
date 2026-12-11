package wasigen

import "fmt"

const (
	meterFuelExport    = "__cpx_wasi_fuel_v1"
	fuelExhaustedValue = ^uint64(0)
)

type meterState struct {
	fuelGlobal string
}

// instrumentModule must receive the original module validated by the runtime.
// Appending two defined globals preserves every existing index. Guest code
// never receives the fuel export or a reference to the new globals.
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

func appendWasmU32(out []byte, value uint32) []byte {
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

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

func appendMeterSection(out []byte, id byte, body []byte) []byte {
	out = appendWasmU32(append(out, id), uint32(len(body)))
	return append(out, body...)
}

func incrementWasmVector(original []byte, extra uint32) []byte {
	if len(original) == 0 {
		return appendWasmU32(nil, extra)
	}
	r := meterReader{data: original}
	count := r.u32()
	out := appendWasmU32(make([]byte, 0, len(original)+32), count+extra)
	return append(out, r.data...)
}

func appendMeterGlobals(original []byte, budget uint64) []byte {
	out := incrementWasmVector(original, 2)
	out = append(out, 0x7e, 0x01, 0x42) // mutable i64, i64.const
	out = appendWasmI64(out, int64(budget))
	// End the fuel initializer and add the mutable i32 bulk operand.
	return append(out, 0x0b, 0x7f, 0x01, 0x41, 0, 0x0b)
}

func appendMeterExport(original []byte, index uint32) []byte {
	out := appendWasmU32(incrementWasmVector(original, 1), uint32(len(meterFuelExport)))
	out = append(out, meterFuelExport...)
	return appendWasmU32(append(out, 3), index) // global export
}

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

type meterCode struct {
	index uint32
	fuel  [meterTableEntries + 1][]byte
}

func newMeterCode(index uint32) meterCode {
	m := meterCode{index: index}
	readFuel := appendWasmU32([]byte{0x23}, index) // global.get
	writeFuel := appendWasmU32([]byte{0x24}, index)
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
			// One additional unit per started 64 bytes.
			size = append(size, 0x42, 0x3f, 0x7c, 0x42, 0x06, 0x88) // (size + 63) >> 6
		case meterMemoryGrow:
			// One additional unit per 64 bytes of 64 KiB pages.
			size = append(size, 0x42, 0x0a, 0x86) // size << 10
		case meterTableEntries:
			// One additional unit per table entry.
		}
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
