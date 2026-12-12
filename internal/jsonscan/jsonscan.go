// Package jsonscan 只解「一次请求里真正要用的那几个顶层字段」。
//
// 为什么不用 encoding/json：聊天请求的 body 里有整个会话历史，动辄几 MB，而网关自己
// 只关心四个顶层字段（stream / model / max_context / tools 的个数）。json.Unmarshal
// 会把整棵数组树都解进 map 和切片，历史越长越慢、GC 越忙；实测 1.6MB 的 body
// 能省掉约 90% 的解析时间（见 jsonscan_test.go 的 Benchmark）。
//
// 取舍：Peek 只做**字节级扫描**，不做类型强制转换——它把顶层字段的原始字节交出去，
// 由调用方用 Str / Bool / ArrayLen 取值。任何语法错误、或调用方发现字段类型不对，
// 都必须回退到 encoding/json：语义以那边为准，这里只负责快。
package jsonscan

import (
	"errors"
	"unicode/utf16"
	"unicode/utf8"
)

// ErrSyntax 表示 body 不是合法的 JSON 对象（与 json 包同一口径：语法层失败）。
var ErrSyntax = errors.New("jsonscan: invalid JSON")

// Peek 一遍扫完整个对象：验证语法，并按 keys 收集**顶层**字段的原始值。
//
// 返回的 map 只含实际出现过的键；值是 b 的子切片（零拷贝），生命周期同 b。
// 重复键取最后一个（与 encoding/json 一致）。
func Peek(b []byte, keys ...string) (map[string][]byte, error) {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	out := make(map[string][]byte, len(keys))

	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, ErrSyntax
	}
	i++
	i = skipSpace(b, i)
	if i < len(b) && b[i] == '}' { // 空对象
		if end := skipSpace(b, i+1); end != len(b) {
			return nil, ErrSyntax
		}
		return out, nil
	}
	for {
		i = skipSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return nil, ErrSyntax
		}
		keyRaw, next, err := scanString(b, i)
		if err != nil {
			return nil, err
		}
		key, err := unquote(keyRaw)
		if err != nil {
			return nil, ErrSyntax
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return nil, ErrSyntax
		}
		i = skipSpace(b, i+1)
		valStart := i
		i, err = skipValue(b, i)
		if err != nil {
			return nil, err
		}
		if want[key] {
			out[key] = b[valStart:i]
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return nil, ErrSyntax
		}
		switch b[i] {
		case ',':
			i++
		case '}':
			if end := skipSpace(b, i+1); end != len(b) {
				return nil, ErrSyntax
			}
			return out, nil
		default:
			return nil, ErrSyntax
		}
	}
}

// Str 把 string 字段的原始值解成字符串（处理 \uXXXX 与代理对）。非字符串返回 ok=false。
func Str(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	s, err := unquote(raw)
	return s, err == nil
}

// Bool 把布尔字段的原始值解成 bool。非布尔返回 ok=false。
func Bool(raw []byte) (bool, bool) {
	switch string(raw) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// ArrayLen 数数组的顶层元素个数（字符串里的 [ ] 不算）。非数组返回 ok=false。
func ArrayLen(raw []byte) (int, bool) {
	if len(raw) == 0 || raw[0] != '[' {
		return 0, false
	}
	i := skipSpace(raw, 1)
	if i < len(raw) && raw[i] == ']' {
		return 0, true
	}
	n := 0
	for {
		var err error
		i, err = skipValue(raw, i)
		if err != nil {
			return 0, false
		}
		n++
		i = skipSpace(raw, i)
		if i >= len(raw) {
			return 0, false
		}
		switch raw[i] {
		case ',':
			i++
		case ']':
			return n, true
		default:
			return 0, false
		}
	}
}

func skipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanString 从 b[i]=='"' 开始扫一个字符串，返回 [i, 结束引号后一位)。
func scanString(b []byte, i int) (raw []byte, next int, err error) {
	start := i
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			i += 2
			if i > len(b) {
				return nil, 0, ErrSyntax
			}
		case '"':
			return b[start : i+1], i + 1, nil
		default:
			i++
		}
	}
	return nil, 0, ErrSyntax
}

// skipValue 跳过一个任意 JSON 值（含嵌套），返回下一字节位置。
func skipValue(b []byte, i int) (int, error) {
	if i >= len(b) {
		return 0, ErrSyntax
	}
	switch b[i] {
	case '"':
		_, next, err := scanString(b, i)
		return next, err
	case '{':
		return skipObject(b, i)
	case '[':
		return skipArray(b, i)
	case 't':
		return expectLit(b, i, "true")
	case 'f':
		return expectLit(b, i, "false")
	case 'n':
		return expectLit(b, i, "null")
	default:
		return skipNumber(b, i)
	}
}

func expectLit(b []byte, i int, lit string) (int, error) {
	if i+len(lit) > len(b) || string(b[i:i+len(lit)]) != lit {
		return 0, ErrSyntax
	}
	return i + len(lit), nil
}

func skipNumber(b []byte, i int) (int, error) {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	if i >= len(b) {
		return 0, ErrSyntax
	}
	if b[i] == '-' {
		i++
	}
	if i >= len(b) || !isDigit(b[i]) {
		return 0, ErrSyntax
	}
	if b[i] == '0' {
		i++
		if i < len(b) && isDigit(b[i]) { // 01 / 00 不是合法 JSON
			return 0, ErrSyntax
		}
	} else {
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || !isDigit(b[i]) { // 1. 不合法
			return 0, ErrSyntax
		}
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '-' || b[i] == '+') {
			i++
		}
		if i >= len(b) || !isDigit(b[i]) {
			return 0, ErrSyntax
		}
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	}
	return i, nil
}

func skipObject(b []byte, i int) (int, error) {
	i++
	i = skipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		i = skipSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return 0, ErrSyntax
		}
		_, next, err := scanString(b, i)
		if err != nil {
			return 0, err
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return 0, ErrSyntax
		}
		i = skipSpace(b, i+1)
		if i, err = skipValue(b, i); err != nil {
			return 0, err
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return 0, ErrSyntax
		}
		switch b[i] {
		case ',':
			i++
		case '}':
			return i + 1, nil
		default:
			return 0, ErrSyntax
		}
	}
}

func skipArray(b []byte, i int) (int, error) {
	i++
	i = skipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil
	}
	for {
		i = skipSpace(b, i)
		var err error
		if i, err = skipValue(b, i); err != nil {
			return 0, err
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return 0, ErrSyntax
		}
		switch b[i] {
		case ',':
			i++
		case ']':
			return i + 1, nil
		default:
			return 0, ErrSyntax
		}
	}
}

// unquote 解开一个 JSON 字符串字面量（含引号）。
func unquote(raw []byte) (string, error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", ErrSyntax
	}
	body := raw[1 : len(raw)-1]
	simple := true
	for _, c := range body {
		if c == '\\' {
			simple = false
			break
		}
	}
	if simple {
		if !utf8.Valid(body) {
			return "", ErrSyntax
		}
		return string(body), nil
	}

	buf := make([]byte, 0, len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			buf = append(buf, c)
			continue
		}
		i++
		if i >= len(body) {
			return "", ErrSyntax
		}
		switch body[i] {
		case '"', '\\', '/':
			buf = append(buf, body[i])
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'u':
			r, next, ok := decodeU4(body, i+1)
			if !ok {
				return "", ErrSyntax
			}
			i = next - 1
			if utf16.IsSurrogate(r) && i+6 < len(body) && body[i+1] == '\\' && body[i+2] == 'u' {
				r2, next2, ok2 := decodeU4(body, i+3)
				if ok2 {
					if dec := utf16.DecodeRune(r, r2); dec != utf8.RuneError {
						buf = utf8.AppendRune(buf, dec)
						i = next2 - 1
						continue
					}
				}
			}
			buf = utf8.AppendRune(buf, r)
		default:
			return "", ErrSyntax
		}
	}
	return string(buf), nil
}

// decodeU4 解 \uXXXX 的四位十六进制（i 指向第一位）。
func decodeU4(b []byte, i int) (rune, int, bool) {
	if i+4 > len(b) {
		return 0, 0, false
	}
	var v rune
	for k := 0; k < 4; k++ {
		c := b[i+k]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, 0, false
		}
		v = v<<4 | d
	}
	return v, i + 4, true
}
