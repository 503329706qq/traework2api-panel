package panel

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"traework2api/internal/balance"
	"traework2api/internal/pool"
)

// 余额趋势接口的门禁：
//   - 没接 store（未配置/单测环境）→ 501，而不是空数组假装有数据；
//   - 接了 store → 只回窗口内的点，带上 range_days / last_sample / save_error；
//   - range 只认 7d/30d/90d，别的值按 30d（前端只发这三个，多一个猜测没必要）。
func TestBalancesEndpoint(t *testing.T) {
	p := New(Config{Pool: pool.New(""), APIKey: "k", AuthDir: t.TempDir()})
	rec := doOps(t, p, http.MethodGet, "/panel/api/balances?range=7d", "")
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未接 store 应 501，实际 %d", rec.Code)
	}

	st := balance.New("")
	now := time.Now()
	_ = st.Sample("cn", balance.Point{T: now.Add(-2 * time.Hour).Unix(), Credits: 100, CreditsTotal: 200})
	_ = st.Sample("cn", balance.Point{T: now.Add(-10 * 24 * time.Hour).Unix(), Credits: 50, CreditsTotal: 200})
	_ = st.Sample("intl", balance.Point{T: now.Add(-1 * time.Hour).Unix(), USDUsed: 0.5, USDLimit: 1})

	p2 := New(Config{Pool: pool.New(""), APIKey: "k", AuthDir: t.TempDir(), Balances: st})
	rec = doOps(t, p2, http.MethodGet, "/panel/api/balances?range=7d", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Series    map[string][]balance.Point `json:"series"`
		RangeDays int                        `json:"range_days"`
		LastSample int64                     `json:"last_sample"`
		SaveError string                     `json:"save_error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if out.RangeDays != 7 {
		t.Errorf("range_days=%d，应为 7", out.RangeDays)
	}
	if len(out.Series["cn"]) != 1 {
		t.Errorf("7 天窗口应只剩 1 个 cn 点，实际 %d", len(out.Series["cn"]))
	}
	if len(out.Series["intl"]) != 1 {
		t.Errorf("intl 应 1 个点，实际 %d", len(out.Series["intl"]))
	}
	if out.LastSample == 0 {
		t.Error("last_sample 应被回填")
	}

	// 别的 range 值按 30 天（这里 10 天前的点就应出现）。
	rec = doOps(t, p2, http.MethodGet, "/panel/api/balances?range=bogus", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if out.RangeDays != 30 || len(out.Series["cn"]) != 2 {
		t.Errorf("非法 range 应回落 30 天：days=%d cn=%d", out.RangeDays, len(out.Series["cn"]))
	}
}

// 图表渲染用 node 真跑：两条线各画一条、失败点画空心、空数据给提示。
func TestBalanceChartRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("没有 node，跳过图表渲染用例")
	}
	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	fn := extractTopFunc(t, string(app), "function balChartSVG(")

	script := fn + `
const now = 1797062400;
const series = {
  cn: [
    { t: now - 7200, credits: 1200, credits_total: 2000, accounts_total: 13, accounts_healthy: 11, granularity: 'hour' },
    { t: now - 3600, credits: 1100, credits_total: 2000, accounts_total: 13, accounts_healthy: 11, granularity: 'hour' },
    { t: now - 1800, failed: true, accounts_total: 13, granularity: 'hour' },
    { t: now, credits: 1000, credits_total: 2000, accounts_total: 13, accounts_healthy: 12, granularity: 'hour' },
  ],
  intl: [
    { t: now - 7200, usd_used: 0.1, usd_limit: 1, granularity: 'hour' },
    { t: now, usd_used: 0.2, usd_limit: 1, granularity: 'hour' },
  ],
};
const svg = balChartSVG(series);
console.log('HAS_CN=' + (svg.includes('class="ln-cn"') ? 1 : 0));
console.log('HAS_INTL=' + (svg.includes('class="ln-intl"') ? 1 : 0));
console.log('HAS_FAIL=' + (svg.includes('class="dt-fail"') ? 1 : 0));
console.log('HAS_TIP=' + (svg.includes('刷新失败') ? 1 : 0));
console.log('EMPTY=' + (balChartSVG({}).includes('还没有采样点') ? 1 : 0));
console.log('CN_LABEL=' + (svg.includes('1,200') ? 1 : 0));
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node 执行 balChartSVG 失败: %v", err)
	}
	text := string(out)
	for _, want := range []string{
		"HAS_CN=1", "HAS_INTL=1", "HAS_FAIL=1", "HAS_TIP=1", "EMPTY=1", "CN_LABEL=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("图表渲染缺 %s\n%s", want, text)
		}
	}
}
