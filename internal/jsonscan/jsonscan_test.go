package jsonscan

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// 张表的语义基准是 encoding/json：凡两边都能解析的，取值必须一字不差。
func TestPeekMatchesEncodingJSON(t *testing.T) {
	cases := []string{
		`{}`,
		` { "stream" : true , "model" : "glm-5.2" } `,
		`{"model":"cn:Doubao-Seed-2.1-Turbo","stream":false,"max_context":true}`,
		// 字符串里出现花括号/方括号/逗号/冒号，不能被当成结构
		`{"model":"a{b}[c],d:e","stream":true}`,
		// 嵌套对象与会话历史（真正的热路径形状）
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"[]{}"}],"tools":[{"a":1},{"b":2}]}`,
		// 转义
		`{"model":"a\"b\\c\/d\n\t\u00e9\u4e2d"}`,
		// 代理对（emoji）
		`{"model":"\ud83d\ude00"}`,
		// 数字各种写法
		`{"temperature":-0.75e-3,"n":12,"stream":true}`,
		// 重复键：以最后一个为准
		`{"model":"first","model":"second"}`,
		// null / 布尔
		`{"stream":null,"max_context":true}`,
	}
	keys := []string{"stream", "model", "max_context", "tools"}
	for _, src := range cases {
		raw, err := Peek([]byte(src), keys...)
		if err != nil {
			t.Errorf("Peek(%s) 报错: %v", src, err)
			continue
		}
		var std map[string]any
		if err := json.Unmarshal([]byte(src), &std); err != nil {
			t.Errorf("基准解析失败（用例本身不合法）: %s", src)
			continue
		}
		// 字符串字段
		if _, has := raw["model"]; has != (std["model"] != nil) {
			t.Errorf("%s: model 出现与否不一致", src)
		} else if has {
			got, ok := Str(raw["model"])
			want, wok := std["model"].(string)
			if ok != wok || got != want {
				t.Errorf("%s: model=%q(%v)，基准 %q(%v)", src, got, ok, want, wok)
			}
		}
		// 布尔字段
		for _, k := range []string{"stream", "max_context"} {
			if _, has := raw[k]; has {
				got, ok := Bool(raw[k])
				want, wok := std[k].(bool)
				if ok != wok || got != want {
					t.Errorf("%s: %s=%v(%v)，基准 %v(%v)", src, k, got, ok, want, wok)
				}
			}
		}
		// 数组长度
		if _, has := raw["tools"]; has {
			got, ok := ArrayLen(raw["tools"])
			if !ok {
				t.Errorf("%s: tools 数不出来", src)
			} else if want, wok := std["tools"].([]any); wok && got != len(want) {
				t.Errorf("%s: tools=%d，基准 %d", src, got, len(want))
			}
		}
	}
}

// 非法 body 必须报错（调用方据此回退 encoding/json），不能把垃圾当合法。
func TestPeekRejectsBadJSON(t *testing.T) {
	cases := []string{
		``, `{`, `{"a":}`, `{"a":1,}`, `{"a" 1}`, `[]`, `"x"`, `1`, `null`,
		`{"a":1} junk`, `{"a":1}{}`, `{"a":tru}`, `{"a":1e}`, `{"a":01}`, `{,}`,
		`{"a":"unterminated}`, `{"a":[1,2,]}`, `{"a":{"b":}}`,
	}
	for _, src := range cases {
		if _, err := Peek([]byte(src), "a"); err == nil {
			var v any
			if json.Unmarshal([]byte(src), &v) == nil {
				t.Errorf("%s: 基准能解析，我们却不该报错——用例选错了", src)
				continue
			}
			t.Errorf("Peek(%q) 没报错，但它不是合法 JSON", src)
		}
	}
}

// TestPeekZeroCopy 值是 b 的子切片：大 body 上不允许按字段长度分配。
func TestPeekZeroCopy(t *testing.T) {
	body := []byte(`{"model":"glm-5.2","stream":true,"messages":[]}`)
	m, err := Peek(body, "model", "stream")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(m["model"]), `"glm-5.2"`; got != want {
		t.Errorf("model 原始值 = %s", got)
	}
	if !sharesBacking(body, m["model"]) {
		t.Error("model 的值不是 body 的子切片（有额外分配）")
	}
}

// sharesBacking 用 uintptr 比较底层数组区间（slice 头比较在 Go 里非法）。
func sharesBacking(base, sub []byte) bool {
	if len(sub) == 0 || len(base) == 0 {
		return false
	}
	bp := uintptr(unsafe.Pointer(&base[0]))
	sp := uintptr(unsafe.Pointer(&sub[0]))
	return sp >= bp && sp < bp+uintptr(len(base))
}

// BenchmarkPeekLargeBody 模拟 1.6MB 会话历史：只解四个顶层字段 vs 全树 Unmarshal。
func BenchmarkPeekLargeBody(b *testing.B) {
	body := buildLargeBody(1_600_000)
	var peek struct {
		Stream     bool            `json:"stream"`
		Model      string          `json:"model"`
		MaxContext bool            `json:"max_context"`
		Tools      []json.RawMessage `json:"tools"`
	}
	b.Run("jsonscan.Peek", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		for i := 0; i < b.N; i++ {
			m, err := Peek(body, "stream", "model", "max_context", "tools")
			if err != nil {
				b.Fatal(err)
			}
			if _, ok := Bool(m["stream"]); !ok {
				b.Fatal("stream 缺失")
			}
		}
	})
	b.Run("encoding/json.Unmarshal", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		for i := 0; i < b.N; i++ {
			var p = peek
			if err := json.Unmarshal(body, &p); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func buildLargeBody(target int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"model":"cn:Doubao-Seed-2.1-Turbo","stream":true,"max_context":true,"messages":[`)
	for i := 0; sb.Len() < target; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"role":"user","content":"这是第 %d 段历史，用来把 body 撑到 MB 级：%s"}`, i, strings.Repeat("填充", 20))
	}
	sb.WriteString(`],"tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]}`)
	return []byte(sb.String())
}
