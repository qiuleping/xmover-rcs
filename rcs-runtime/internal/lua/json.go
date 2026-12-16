package lua

// JSON ↔ Lua 值转换（沙箱数据桥）。检查点、输入与已确认事件以
// google.protobuf.Struct 到达运行器，转成 Lua 表供脚本读写；脚本
// 产生的检查点与参数再转回 Struct。仅支持脚本所需结构，无泛化需求。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	lua "github.com/yuin/gopher-lua"
)

// jsonToLua 把 JSON 文本解析为 Lua 值：对象/数组映射为表，字符串、数字、
// 布尔与 null 直接映射；非法 JSON 返回错误（宿主注入的数据，正常不会出现）。
func jsonToLua(L *lua.LState, raw []byte) (lua.LValue, error) {
	p := &jsonParser{L: L, src: raw}
	return p.value()
}

// luaToJSON 把 Lua 值编码为 JSON 文本：数字键从 1 连续的表按数组编码，
// 其余按对象编码（数字键转字符串）；函数等不可编码值及循环引用报错。
func luaToJSON(L *lua.LState, v lua.LValue, seen map[*lua.LTable]bool) ([]byte, error) {
	switch t := v.(type) {
	case *lua.LNilType:
		return []byte("null"), nil
	case lua.LBool:
		if bool(t) {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	case lua.LNumber:
		return encodeNumber(float64(t)), nil
	case lua.LString:
		return json.Marshal(string(t))
	case *lua.LTable:
		if seen[t] {
			return nil, fmt.Errorf("循环引用表")
		}
		seen[t] = true
		defer delete(seen, t)
		return luaTableToJSON(L, t, seen)
	default:
		return nil, fmt.Errorf("值类型 %s 无法编码为 JSON", v.Type())
	}
}

// luaTableToJSON 按"连续整数键从 1 起"判定数组；对象键统一转字符串。
func luaTableToJSON(L *lua.LState, t *lua.LTable, seen map[*lua.LTable]bool) ([]byte, error) {
	keys := make([]lua.LValue, 0, t.Len())
	t.ForEach(func(k, _ lua.LValue) { keys = append(keys, k) })
	if isArrayKeys(keys, t.Len()) {
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i := 1; i <= t.Len(); i++ {
			item, err := luaToJSON(L, t.RawGetInt(i), seen)
			if err != nil {
				return nil, err
			}
			if i > 1 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		buf.WriteByte(']')
		return buf.Bytes(), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for _, k := range keys {
		key, ok := objectKey(k)
		if !ok {
			continue // 布尔键等非常规键跳过
		}
		val, err := luaToJSON(L, t.RawGet(k), seen)
		if err != nil {
			return nil, err
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		kq, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		buf.Write(kq)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// isArrayKeys 判断键集合是否为 1..n 的连续整数。
func isArrayKeys(keys []lua.LValue, n int) bool {
	if n == 0 {
		// 空表按对象编码（空对象），避免空数组歧义。
		return false
	}
	for _, k := range keys {
		num, ok := k.(lua.LNumber)
		if !ok {
			return false
		}
		iv := int(num)
		if float64(iv) != float64(num) || iv < 1 || iv > n {
			return false
		}
	}
	// 连续整数 1..n 全部出现（键数等于 n 且无重复）。
	return len(keys) == n
}

// objectKey 把 Lua 键转成 JSON 对象键（字符串或整数转字符串）。
func objectKey(k lua.LValue) (string, bool) {
	switch t := k.(type) {
	case lua.LString:
		return string(t), true
	case lua.LNumber:
		// 仅接受整数键，避免浮点键歧义。
		if float64(int(t)) == float64(t) {
			return strconv.Itoa(int(t)), true
		}
	}
	return "", false
}

// encodeNumber 编码数字：整数不带小数点，其余用最短表示。
func encodeNumber(f float64) []byte {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return []byte(strconv.FormatInt(int64(f), 10))
	}
	b, _ := json.Marshal(f)
	return b
}

// jsonParser 轻量 JSON 解析器（宿主侧数据，不支持转义高级形式如 \u）。
type jsonParser struct {
	L   *lua.LState
	src []byte
	pos int
}

func (p *jsonParser) value() (lua.LValue, error) {
	p.skipSpace()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("JSON 意外结尾")
	}
	switch c := p.src[p.pos]; {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"':
		return p.string()
	case c == 't':
		return p.literal("true", lua.LTrue)
	case c == 'f':
		return p.literal("false", lua.LFalse)
	case c == 'n':
		return p.literal("null", lua.LNil)
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number()
	default:
		return nil, fmt.Errorf("JSON 非法字符 %q", c)
	}
}

func (p *jsonParser) skipSpace() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) literal(word string, val lua.LValue) (lua.LValue, error) {
	if len(p.src)-p.pos >= len(word) && string(p.src[p.pos:p.pos+len(word)]) == word {
		p.pos += len(word)
		return val, nil
	}
	return nil, fmt.Errorf("JSON 字面量非法")
}

func (p *jsonParser) string() (lua.LValue, error) {
	p.pos++ // 跳过开引号
	var buf bytes.Buffer
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		switch c {
		case '"':
			p.pos++
			return lua.LString(buf.String()), nil
		case '\\':
			p.pos++
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("JSON 转义结尾")
			}
			buf.WriteByte(p.src[p.pos])
			p.pos++
		default:
			buf.WriteByte(c)
			p.pos++
		}
	}
	return nil, fmt.Errorf("JSON 字符串未闭合")
}

func (p *jsonParser) number() (lua.LValue, error) {
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' || (c >= '0' && c <= '9') {
			p.pos++
			continue
		}
		break
	}
	f, err := strconv.ParseFloat(string(p.src[start:p.pos]), 64)
	if err != nil {
		return nil, err
	}
	return lua.LNumber(f), nil
}

func (p *jsonParser) array() (lua.LValue, error) {
	p.pos++ // '['
	t := p.L.NewTable()
	i := 1
	p.skipSpace()
	for {
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("JSON 数组未闭合")
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return t, nil
		}
		if i > 1 {
			p.skipSpace()
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("JSON 数组未闭合")
			}
			if p.src[p.pos] != ',' {
				return nil, fmt.Errorf("JSON 数组缺少逗号")
			}
			p.pos++
		}
		p.skipSpace()
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		t.RawSetInt(i, v)
		i++
		p.skipSpace()
	}
}

func (p *jsonParser) object() (lua.LValue, error) {
	p.pos++ // '{'
	t := p.L.NewTable()
	first := true
	p.skipSpace()
	for {
		if p.pos >= len(p.src) {
			return nil, fmt.Errorf("JSON 对象未闭合")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return t, nil
		}
		if !first {
			p.skipSpace()
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("JSON 对象未闭合")
			}
			if p.src[p.pos] != ',' {
				return nil, fmt.Errorf("JSON 对象缺少逗号")
			}
			p.pos++
		}
		first = false
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return nil, fmt.Errorf("JSON 对象键必须是字符串")
		}
		keyVal, err := p.string()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("JSON 对象缺少冒号")
		}
		p.pos++
		p.skipSpace()
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		t.RawSetString(string(keyVal.(lua.LString)), v)
		p.skipSpace()
	}
}
