package cmakeproject

import (
	"fmt"
	"strconv"
	"strings"
)

type conditional struct {
	start                         command
	parent, current, taken, ended bool
}

func active(stack []conditional) bool { return len(stack) == 0 || stack[len(stack)-1].current }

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

type expression struct {
	args   []argument
	lookup func(string) (string, bool)
	pos    int
}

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

func (e *expression) at(key string) bool {
	return e.pos < len(e.args) && e.args[e.pos].kind == 0 && e.args[e.pos].text == key
}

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
