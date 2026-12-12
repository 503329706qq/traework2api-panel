// alert_test.go 告警规则的语义钉死：两 tick 确认、恢复要清 tick、启动宽限、Notify 与
// Enabled 解耦（目录监控要在规则告警关着时也能推）。
package alert

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeSource struct {
	healthy map[string]int
	breaker int
}

func (f *fakeSource) Health(realm string) Health {
	h := Health{Total: 3, Healthy: f.healthy[realm], Cooling: 1}
	h.Breaker = f.breaker
	return h
}

type capture struct {
	mu   sync.Mutex
	msgs []Payload
}

func (c *capture) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p Payload
		_ = json.NewDecoder(r.Body).Decode(&p)
		c.mu.Lock()
		c.msgs = append(c.msgs, p)
		c.mu.Unlock()
		w.WriteHeader(200)
	}))
}

func (c *capture) events() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.msgs))
	for _, p := range c.msgs {
		out = append(out, p.Event+"/"+p.Rule)
	}
	return out
}

func newTestMonitor(t *testing.T, cfg Config) (*Monitor, *capture, func()) {
	t.Helper()
	cap := &capture{}
	srv := cap.server()
	cfg.WebhookURL = srv.URL
	cfg.Interval = time.Second
	cfg.Timeout = 2 * time.Second
	cfg.StartupGrace = time.Millisecond
	cfg.MinHealthyCN = 2
	cfg.RecoverHealthy = 2
	cfg.ForTicks = 2
	cfg.ClearTicks = 2
	m := New(cfg, &fakeSource{healthy: map[string]int{"cn": 2}})
	m.startedAt = time.Now().Add(-time.Minute) // 跳过启动宽限
	return m, cap, srv.Close
}

// 单轮不健康不告警，连续两轮才发；恢复也要连续两轮才发 resolve。
func TestAlertNeedsForTicksAndClearTicks(t *testing.T) {
	cap := &capture{}
	srv := cap.server()
	defer srv.Close()
	src := &fakeSource{healthy: map[string]int{"cn": 2}}
	m := New(Config{Enabled: true, WebhookURL: srv.URL, MinHealthyCN: 2, RecoverHealthy: 2,
		ForTicks: 2, ClearTicks: 2, StartupGrace: time.Millisecond, SendResolve: true}, src)
	m.startedAt = time.Now().Add(-time.Minute)
	now := time.Now()

	m.Tick(now)
	m.Tick(now)
	if got := cap.events(); len(got) != 0 {
		t.Fatalf("健康达标时不该告警: %v", got)
	}

	src.healthy["cn"] = 1 // 掉到阈值以下
	m.Tick(now)
	if got := cap.events(); len(got) != 0 {
		t.Fatalf("单轮不健康不该立刻告警（等 ForTicks）: %v", got)
	}
	m.Tick(now)
	if got := cap.events(); len(got) != 1 || got[0] != "alert/realm_healthy_low" {
		t.Fatalf("连续两轮不健康应告警一次: %v", got)
	}
	m.Tick(now) // 仍在 firing：不该重复发
	if got := cap.events(); len(got) != 1 {
		t.Fatalf("firing 期间不该重复告警: %v", got)
	}

	src.healthy["cn"] = 2 // 恢复
	m.Tick(now)
	if got := cap.events(); len(got) != 1 {
		t.Fatalf("恢复单轮还不够 clear_ticks: %v", got)
	}
	m.Tick(now)
	if got := cap.events(); len(got) != 2 || got[1] != "resolve/realm_healthy_low" {
		t.Fatalf("连续两轮恢复应发 resolve: %v", got)
	}
}

// 启动宽限内不采样：进程刚起来账号还没探活。
func TestAlertStartupGrace(t *testing.T) {
	cap := &capture{}
	srv := cap.server()
	defer srv.Close()
	src := &fakeSource{healthy: map[string]int{"cn": 0}}
	m := New(Config{Enabled: true, WebhookURL: srv.URL, MinHealthyCN: 1, RecoverHealthy: 1,
		ForTicks: 1, StartupGrace: time.Hour}, src)
	m.Tick(time.Now())
	m.Tick(time.Now())
	if got := cap.events(); len(got) != 0 {
		t.Fatalf("启动宽限内不该告警: %v", got)
	}
}

// Notify 只要配了 webhook 就发，不看 Enabled（目录监控独立于阈值规则）。
func TestNotifyIgnoresEnabled(t *testing.T) {
	cap := &capture{}
	srv := cap.server()
	defer srv.Close()
	m := New(Config{Enabled: false, WebhookURL: srv.URL}, &fakeSource{healthy: map[string]int{"cn": 1}})
	m.Notify("上游模型目录变动：x")
	if got := cap.events(); len(got) != 1 || got[0] != "notify/notify" {
		t.Fatalf("Notify 应无视 Enabled 直接推送: %v", got)
	}

	// 没配 webhook 时静默（不能 panic，也不能阻塞调用方）。
	silent := New(Config{}, &fakeSource{healthy: map[string]int{"cn": 1}})
	silent.Notify("没人收")
}

// 恢复阈值低于告警下限时必须被夹住：否则同一个故障会在阈值两侧反复「告警→恢复」刷屏
// （2026-12-12 本地联调实测：min=99 / recover=1，36 秒推了 6 条重复告警）。
func TestRecoverClampedToMin(t *testing.T) {
	cap := &capture{}
	srv := cap.server()
	defer srv.Close()
	src := &fakeSource{healthy: map[string]int{"cn": 3}}
	m := New(Config{Enabled: true, WebhookURL: srv.URL, MinHealthyCN: 99, RecoverHealthy: 1,
		ForTicks: 1, ClearTicks: 1, StartupGrace: time.Millisecond}, src)
	if m.cfg.RecoverHealthy != 99 {
		t.Fatalf("RecoverHealthy 应被夹到 99，实际 %d", m.cfg.RecoverHealthy)
	}
	m.startedAt = time.Now().Add(-time.Minute)
	now := time.Now()
	m.Tick(now)
	m.Tick(now)
	m.Tick(now)
	if got := cap.events(); len(got) != 1 {
		t.Fatalf("持续不健康应只告警一次: %v", got)
	}
}
