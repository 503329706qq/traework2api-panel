package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 客户端接入页的门禁：这块页面唯一的产物是「给别人复制的文本」，没有任何服务端状态。
// 所以钉三件事：
//  1. 导航/视图/输入框 id 都在（否则点进去是空白，且不报错）；
//  2. 片段覆盖三种真实协议（OpenAI 兼容 / Anthropic 兼容 / Codex），并且
//     Claude Code 那一条用的是 ANTHROPIC_AUTH_TOKEN —— 网关只认 Authorization: Bearer，
//     写成 ANTHROPIC_API_KEY 会让 Claude Code 发 x-api-key，直接被判未鉴权；
//  3. 粘贴进 <pre> 的文本必须转义（密钥里可能有 & < > "），否则页面被注入。
func TestConnectViewWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("读 index.html: %v", err)
	}
	page := string(html)
	for _, want := range []string{
		`id="view-connect"`,
		`href="#connect" data-view="connect"`,
		`id="cnBase"`,
		`id="cnKey"`,
		`id="cnModel"`,
		`id="cnSnippets"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html 缺 %q（客户端接入页点进去会是空白）", want)
		}
	}

	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	js := string(app)
	for _, want := range []string{
		"function connectSnippets(",
		"function escapeAttr(",
		"escapeAttr(s.title)",
		"escapeAttr(s.code)",
		"ANTHROPIC_AUTH_TOKEN",
		`wire_api = "chat"`,
		"if (v === 'connect') loadConnect();",
		"data-copy",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js 缺 %q", want)
		}
	}
	// 反向门禁：Claude Code 只能用 ANTHROPIC_AUTH_TOKEN，别把 x-api-key 那条路写进片段。
	if strings.Contains(js, "ANTHROPIC_API_KEY=") {
		t.Error("片段里出现了 ANTHROPIC_API_KEY：网关不认 x-api-key，用户照抄会 401")
	}
}

// TestConnectSnippetsRender 用 node 真跑 connectSnippets：改输入即改文本、特殊字符要转义。
func TestConnectSnippetsRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("没有 node，跳过片段渲染用例")
	}
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	src := string(app)
	fn := extractTopFunc(t, src, "function connectSnippets(")
	esc := extractTopFunc(t, src, "function escapeAttr(")

	script := fn + "\n" + esc + `
const out = connectSnippets('http://h:7864//', 'sk-a"b<&c', 'cn:Doubao-Seed-2.1-Turbo');
const esc = escapeAttr('a"b<&c');
out.forEach(s => console.log('###' + s.id + '\n' + s.code));
console.log('ESC ' + esc);
`

	cmd := exec.Command(node, "-e", script)
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("node 执行 connectSnippets 失败: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`http://h:7864/v1/chat/completions`, // 尾斜杠归一：不能拼出 //v1
		`sk-a`, `&c`,                        // 密钥原样带进文本，转义交给 escapeAttr 做
		`cn:Doubao-Seed-2.1-Turbo`,
		`export ANTHROPIC_BASE_URL="http://h:7864"`,
		`env_key = "TW2A_API_KEY"`,
		`a&quot;b&lt;&amp;c`,                 // escapeAttr 必须把 " < & 转义掉
	} {
		if !strings.Contains(got, want) {
			t.Errorf("片段渲染缺 %q\n实际：%s", want, got)
		}
	}
}

// extractTopFunc 抠出顶层函数（按大括号配平，字符串里的花括号不计数）。
func extractTopFunc(t *testing.T, src, decl string) string {
	t.Helper()
	i := strings.Index(src, decl)
	if i < 0 {
		t.Fatalf("找不到 %q", decl)
	}
	depth := 0
	for j := i; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[i : j+1]
			}
		}
	}
	t.Fatalf("%q 的大括号没配平", decl)
	return ""
}
