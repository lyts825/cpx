package wasirun

import "fmt"

// instruction advances over one validated Core 2 + threads instruction.
// Immediates (notably constants, SIMD payloads and branch tables) may contain
// the same bytes as a wait opcode and must never be searched as raw bytes.
func (s *section) instruction() (waitSite, error) {
	op := (*s)[0]
	*s = (*s)[1:]
	var site waitSite
	var err error
	read := func() uint32 {
		if err != nil {
			return 0
		}
		var n uint32
		n, err = s.number()
		return n
	}
	skip := func(n uint32) {
		if err == nil {
			_, err = s.take(n)
		}
	}
	switch {
	case op <= 1 || op == 5 || op == 0xb || op == 0xf || op == 0x1a || op == 0x1b || op >= 0x45 && op <= 0xc4 || op == 0xd1:
	case op >= 2 && op <= 4 || op == 0x41 || op == 0x42:
		// signed block type, i32.const or i64.const
		for i := 0; ; i++ {
			if i == 10 || len(*s) == 0 {
				return site, malformed
			}
			b := (*s)[0]
			*s = (*s)[1:]
			if b&0x80 == 0 {
				break
			}
		}
	case op == 0xc || op == 0xd || op == 0x10 || op >= 0x20 && op <= 0x26 || op == 0x3f || op == 0x40 || op == 0xd2:
		read()
	case op == 0xe: // br_table
		n := read()
		if uint64(n) > uint64(len(*s)) {
			return site, malformed
		}
		for range n {
			read()
		}
		read()
	case op == 0x11 || op >= 0x28 && op <= 0x3e:
		read()
		read()
	case op == 0x1c:
		skip(read())
	case op == 0x43:
		skip(4)
	case op == 0x44:
		skip(8)
	case op == 0xd0:
		skip(1)
	case op == 0xfc:
		switch sub := read(); sub {
		case 0, 1, 2, 3, 4, 5, 6, 7:
		case 8, 10, 12, 14:
			read()
			read()
		case 9, 11, 13, 15, 16, 17:
			read()
		default:
			return site, malformed
		}
	case op == 0xfd:
		sub := read()
		switch {
		case sub <= 11 || sub == 0x5c || sub == 0x5d:
			read()
			read()
		case sub == 12 || sub == 13:
			skip(16)
		case sub >= 0x15 && sub <= 0x22:
			skip(1)
		case sub >= 0x54 && sub <= 0x5b:
			read()
			read()
			skip(1)
		}
	case op == 0xfe:
		sub := read()
		if sub == 3 { // atomic.fence
			skip(1)
		} else {
			read()
			offset := read()
			if sub == 1 || sub == 2 {
				site = waitSite{kind: byte(sub), offset: offset}
			}
		}
	default:
		return site, fmt.Errorf("unexpected opcode 0x%02x", op)
	}
	return site, err
}
