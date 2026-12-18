package cmakeproject

import (
	"fmt"
	"strconv"
	"strings"
)

// conditional 保存一层条件分支的开头、外层是否活动、当前是否执行、此前是否命中以及是否已进入 else。
type conditional struct {
	start                         command
	parent, current, taken, ended bool
}

// active 由最内层分支判断是否执行普通命令。进入条件时已合并父层状态，空栈表示无条件执行。
func active(stack []conditional) bool { return len(stack) == 0 || stack[len(stack)-1].current }

// condition 维护 if 到 endif 的嵌套。未选中的分支仍检查结构，
// 只有父层启用且尚未命中时才求值下一条件。
func (p *project) condition(c command, stack []conditional, scope map[string]string) ([]conditional, error) {
	if c.name == "if" {
		frame := conditional{start: c, parent: active(stack)}
		if frame.parent {
			value, err := p.test(c, scope)
			if err != nil {
				return nil, err
			}
			frame.taken, frame.current = value, value
		}
		return append(stack, frame), nil
	}
	if len(stack) == 0 {
		return nil, c.invalid("缺少配对的 if()")
	}
	frame := &stack[len(stack)-1]
	if c.name != "elseif" && len(c.args) != 0 {
		return nil, c.unsupported("请省略 %s 的参数", c.name)
	}
	if c.name == "endif" {
		return stack[:len(stack)-1], nil
	}
	if frame.ended {
		return nil, c.invalid("已出现 else()")
	}
	frame.ended = c.name == "else"
	frame.current = false
	if frame.parent && !frame.taken {
		value := true
		if !frame.ended {
			var err error
			value, err = p.test(c, scope)
			if err != nil {
				return nil, err
			}
		}
		frame.taken, frame.current = value, value
	}
	return stack, nil
}

// expression 在已展开的参数上解析条件，用位置游标记录已消费的词，
// 并从当前项目作用域查找变量。
type expression struct {
	args   []argument
	lookup func(string) (string, bool)
	pos    int
}

// test 限制条件展开后的长度，要求整个参数序列都能被解释，防止只计算前缀而忽略未知语法。
func (p *project) test(c command, scope map[string]string) (bool, error) {
	args, err := p.expand(c, scope)
	if err != nil {
		return false, err
	}
	if len(args) > 128 {
		return false, c.unsupported("条件过长")
	}
	e := expression{args: args, lookup: func(key string) (string, bool) { return p.lookup(scope, key) }}
	value, err := e.logic()
	if err == nil && e.pos != len(e.args) {
		err = fmt.Errorf("无法解释条件关键字 %q", e.args[e.pos].text)
	}
	if err != nil {
		return false, c.unsupported("%s", err)
	}
	return value, nil
}

// at 只将未引用的参数识别为运算符或括号，带引号的同名文本保留字面含义。
func (e *expression) at(key string) bool {
	return e.pos < len(e.args) && e.args[e.pos].kind == 0 && e.args[e.pos].text == key
}

// logic 在这一层按从左到右的顺序合并 AND 和 OR。每一项都要解析，以推进游标并发现语法错误。
func (e *expression) logic() (bool, error) {
	value, err := e.term()
	for err == nil && (e.at("AND") || e.at("OR")) {
		and := e.at("AND")
		e.pos++
		var next bool
		next, err = e.term()
		value = and && value && next || !and && (value || next)
	}
	return value, err
}

// term 处理取反、分组、变量存在性、字符串比较和单项真值判断，
// 括号内部重新进入逻辑表达式解析。
func (e *expression) term() (bool, error) {
	if e.at("NOT") {
		e.pos++
		value, err := e.term()
		return !value, err
	}
	if e.at("(") {
		e.pos++
		value, err := e.logic()
		if err != nil {
			return false, err
		}
		if !e.at(")") {
			return false, fmt.Errorf("缺少条件右括号")
		}
		e.pos++
		return value, nil
	}
	if e.at("DEFINED") {
		e.pos++
		if e.pos == len(e.args) || !variableName(e.args[e.pos].text) {
			return false, fmt.Errorf("DEFINED 需要变量名")
		}
		_, value := e.lookup(e.args[e.pos].text)
		e.pos++
		return value, nil
	}
	left, isVariable, err := e.operand()
	if err != nil {
		return false, err
	}
	if e.at("STREQUAL") {
		e.pos++
		right, _, err := e.operand()
		return left == right, err
	}
	if isVariable {
		return truth(left), nil
	}
	if n, err := strconv.ParseFloat(left, 64); err == nil {
		return n != 0, nil
	}
	switch strings.ToUpper(left) {
	case "ON", "YES", "TRUE", "Y":
		return true, nil
	}
	return false, nil
}

// operand 读取操作数并标明是否来自变量。无引号名称优先查找变量，
// 未知的 CMake 内置变量不能按普通文本处理。
func (e *expression) operand() (string, bool, error) {
	if e.pos == len(e.args) || e.at(")") {
		return "", false, fmt.Errorf("条件缺少参数")
	}
	a := e.args[e.pos]
	e.pos++
	if a.kind == 0 {
		if value, exists := e.lookup(a.text); exists {
			return value, true, nil
		}
		if strings.HasPrefix(a.text, "CMAKE_") {
			return "", false, fmt.Errorf("内置变量 %s", a.text)
		}
	}
	return a.text, false, nil
}
