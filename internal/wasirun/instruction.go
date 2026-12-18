package wasirun

import "fmt"

// instruction 从已验证的 Core 2 加线程扩展指令流中消费一条指令，
// 只有原子等待会返回非零 kind。常量、SIMD 数据和分支表都可能包含与等待操作码相同的字节，
// 必须跳过完整立即数。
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
		// 块类型、i32.const 和 i64.const 使用有符号变长编码。这里只需要找到结束字节，
		// 无需还原数值。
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
		// 分支向量之后还有一个默认目标，不计入前面的元素个数。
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
			// 先跳过对齐指数，再取静态偏移量。只有 wait32 和 wait64 需要记录等待点。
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
