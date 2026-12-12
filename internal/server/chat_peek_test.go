package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// peekChatRequest 的语义基准是 encoding/json：只要是合法 JSON，快慢两条路必须解出
// 完全一样的结果；不合法或类型不对时也必须与旧行为一致（部分字段已解出、其余为零值）。
func TestPeekChatRequestParity(t *testing.T) {
	big := `{"model":"cn:Doubao-Seed-2.1-Turbo","stream":true,"max_context":true,"messages":[` +
		strings.Repeat(`{"role":"user","content":"`+strings.Repeat("历史", 400)+`"},`, 40) +
		`{"role":"assistant","content":"ok"}],"tools":[{"type":"function"},{"type":"function"}]}`

	cases := []struct{ name, body string }{
		{"小 body", `{"model":"glm-5.2","stream":true}`},
		{"大 body 快路径", big},
		{"空 body", ``},
		{"非法 JSON", `{"model":"m",`},
		{"stream 类型错", `{"model":"m","stream":"true","messages":[]}` + strings.Repeat(" ", 5000)},
		{"tools 非数组", `{"model":"m","tools":{"a":1}}` + strings.Repeat(" ", 5000)},
		{"重复键", `{"model":"a","model":"b"}` + strings.Repeat(" ", 4100)},
		{"unicode 转义", `{"model":"\u4e2d\u6587","stream":false}` + strings.Repeat(" ", 4100)},
	}
	for _, c := range cases {
		var want chatRequest
		_ = json.Unmarshal([]byte(c.body), &want)
		got := peekChatRequest([]byte(c.body))
		if got.Stream != want.Stream || got.Model != want.Model ||
			got.MaxContext != want.MaxContext || len(got.Tools) != len(want.Tools) {
			t.Errorf("%s: 快路径 %+v（tools=%d）与 encoding/json %+v（tools=%d）不一致",
				c.name, got, len(got.Tools), want, len(want.Tools))
		}
	}
}

// TestPeekChatRequestFastPath 确认大 body 真的走了快路径（没有因为回退而悄悄变慢）。
func TestPeekChatRequestFastPath(t *testing.T) {
	if testing.Short() {
		t.Skip("短模式跳过分配观测")
	}
	body := []byte(`{"model":"m","stream":true,"messages":[` +
		strings.Repeat(`{"role":"user","content":"`+strings.Repeat("x", 2000)+`"},`, 20) + `{}]}`)
	allocs := testing.AllocsPerRun(20, func() { _ = peekChatRequest(body) })
	if allocs > 12 {
		t.Errorf("快路径分配了 %.0f 次，疑似回退到了 encoding/json", allocs)
	}
}
