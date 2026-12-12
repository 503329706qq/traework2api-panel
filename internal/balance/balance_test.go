package balance

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
)

// fixedClock 让「现在」可推进，用来测小时折叠与保留期淘汰。
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestStore(t *testing.T) (*Store, *fixedClock) {
	t.Helper()
	clk := &fixedClock{t: time.Date(2026, 12, 12, 10, 7, 0, 0, time.Local)}
	s := New(filepath.Join(t.TempDir(), "balances.json"))
	s.now = clk.now
	return s, clk
}

// 同一小时只留最后一个点：5 分钟一次的刷新不该把曲线撑成 12 倍。
func TestSampleFoldsWithinHour(t *testing.T) {
	s, clk := newTestStore(t)
	_ = s.Sample("cn", Point{Credits: 100, CreditsTotal: 1000, AccountsTotal: 3, AccountsHealthy: 3})
	clk.advance(35 * time.Minute)
	_ = s.Sample("cn", Point{Credits: 90, CreditsTotal: 1000, AccountsTotal: 3, AccountsHealthy: 2})

	pts := s.Range(clk.now().Add(-24*time.Hour), clk.now())["cn"]
	if len(pts) != 1 {
		t.Fatalf("同一小时应折叠成 1 个点，实际 %d", len(pts))
	}
	if pts[0].Credits != 90 || pts[0].AccountsHealthy != 2 {
		t.Errorf("同一小时应保留最后一个值，实际 %+v", pts[0])
	}
	if pts[0].Granularity != "hour" {
		t.Errorf("granularity=%q，应为 hour", pts[0].Granularity)
	}
}

func TestSampleNewHourAppends(t *testing.T) {
	s, clk := newTestStore(t)
	_ = s.Sample("cn", Point{Credits: 100})
	clk.advance(55 * time.Minute) // 11:02，确实跨到下一个整点
	_ = s.Sample("cn", Point{Credits: 80})
	pts := s.Range(clk.now().Add(-24*time.Hour), clk.now())["cn"]
	if len(pts) != 2 {
		t.Fatalf("跨小时应两个点，实际 %d: %+v", len(pts), pts)
	}
	if pts[1].Credits != 80 {
		t.Errorf("第二个点 credits=%d，应为 80", pts[1].Credits)
	}
}

// 超过 30 天的小时点折成日点，且同一天只留最后一个；365 天外的日点被淘汰。
func TestFoldAndPrune(t *testing.T) {
	s, clk := newTestStore(t)
	base := clk.now()
	// 40 天前的同一天两个点（模拟小时点）→ 应折成 1 个日点，取后者。
	d := base.Add(-40 * 24 * time.Hour)
	_ = s.Sample("cn", Point{T: d.Unix(), Credits: 500})
	_ = s.Sample("cn", Point{T: d.Add(2 * time.Hour).Unix(), Credits: 450})
	// 400 天前的点：早就该淘汰。
	_ = s.Sample("cn", Point{T: base.Add(-400 * 24 * time.Hour).Unix(), Credits: 999})
	// 今天的点：留在小时序列。
	_ = s.Sample("cn", Point{Credits: 300})

	pts := s.Range(base.Add(-400*24*time.Hour-24*time.Hour), base)["cn"]
	var days, hours int
	for _, p := range pts {
		if p.Granularity == "day" {
			days++
			if p.Credits != 450 {
				t.Errorf("日点应取当天最后一个（450），实际 %d", p.Credits)
			}
		} else {
			hours++
		}
	}
	if days != 1 || hours != 1 {
		t.Fatalf("折叠后应有 1 个日点 + 1 个小时点，实际 day=%d hour=%d（%+v）", days, hours, pts)
	}

	// 365 天外的点必须消失（连窗口都取不到）。
	old := s.Range(base.Add(-500*24*time.Hour), base.Add(-399*24*time.Hour))["cn"]
	for _, p := range old {
		if p.Credits == 999 {
			t.Fatal("400 天前的日点没有被淘汰")
		}
	}
}

// 落盘-重载要保住序列（进程重启后曲线不该断）。
func TestPersistAndLoad(t *testing.T) {
	s, clk := newTestStore(t)
	_ = s.Sample("cn", Point{Credits: 1234, CreditsTotal: 2000, AccountsTotal: 5, AccountsHealthy: 4})
	_ = s.Sample("intl", Point{USDUsed: 0.25, USDLimit: 1, AccountsTotal: 1, AccountsHealthy: 1})

	s2 := New(s.path)
	s2.now = clk.now
	if err := s2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := s2.Range(clk.now().Add(-24*time.Hour), clk.now())
	if len(got["cn"]) != 1 || got["cn"][0].Credits != 1234 {
		t.Errorf("cn 序列没保住：%+v", got["cn"])
	}
	if len(got["intl"]) != 1 || got["intl"][0].USDLimit != 1 {
		t.Errorf("intl 序列没保住：%+v", got["intl"])
	}
	if !s2.LastSample().Equal(time.Unix(got["intl"][0].T, 0)) {
		t.Errorf("LastSample=%v，应为最后一个点", s2.LastSample())
	}
}

// 坏文件不能把进程带崩，也不能把错误吞掉（面板要显式提示）。
func TestLoadBrokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "balances.json")
	if err := os.WriteFile(path, []byte("not json at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(path)
	if err := s.Load(); err != nil {
		t.Fatalf("坏文件应降级为空库而不是报错：%v", err)
	}
	if s.SaveError() == "" {
		t.Error("坏文件必须留下 SaveError 让面板看得见")
	}
	// 之后还能正常采、正常写。
	if err := s.Sample("cn", Point{Credits: 1}); err != nil {
		t.Fatalf("坏文件之后的采样不应失败：%v", err)
	}
}

// Range 窗口只返回窗口内的点，且日/小时点都带 granularity。
func TestRangeWindow(t *testing.T) {
	s, clk := newTestStore(t)
	base := clk.now()
	_ = s.Sample("cn", Point{T: base.Add(-10 * 24 * time.Hour).Unix(), Credits: 10})
	_ = s.Sample("cn", Point{T: base.Add(-2 * 24 * time.Hour).Unix(), Credits: 20})
	_ = s.Sample("cn", Point{Credits: 30})

	if got := s.Range(base.Add(-7*24*time.Hour), base)["cn"]; len(got) != 2 {
		t.Fatalf("7 天窗口应剩 2 个点，实际 %d: %+v", len(got), got)
	}
	if got := s.Range(base.Add(-30*24*time.Hour), base)["cn"]; len(got) != 3 {
		t.Fatalf("30 天窗口应 3 个点，实际 %d", len(got))
	}
}

// Aggregate：按 realm 汇总，失败/禁用号只计入 total，不算 healthy。
func TestAggregate(t *testing.T) {
	list := []pool.Status{
		{Realm: auth.RealmCN, Credits: 100, CreditsTotal: 1000},
		{Realm: "", Credits: 50, CreditsTotal: 500}, // 老数据没 realm → 当 cn
		{Realm: auth.RealmCN, Credits: 999, Disabled: true},
		{Realm: auth.RealmCN, Credits: 999, Cooling: true},
		{Realm: auth.RealmIntl, CreditUnit: "usd", UsedUSD: 0.25, LimitUSD: 1},
	}
	got := Aggregate(list)
	cn := got[auth.RealmCN]
	// 余额要把禁用/冷却号也算进去：它们的积分同样在过期，只是不参与选号。
	if cn.Credits != 2148 || cn.CreditsTotal != 1500 {
		t.Errorf("cn 汇总 credits=%d/%d，应为 2148/1500", cn.Credits, cn.CreditsTotal)
	}
	if cn.AccountsTotal != 4 || cn.AccountsHealthy != 2 {
		t.Errorf("cn 账号数 total=%d healthy=%d，应为 4/2", cn.AccountsTotal, cn.AccountsHealthy)
	}
	intl := got[auth.RealmIntl]
	if intl.USDLimit != 1 || intl.USDUsed != 0.25 {
		t.Errorf("intl 美元汇总不对：%+v", intl)
	}
	if intl.Credits != 0 {
		t.Errorf("美元口径不应混进积分：%+v", intl)
	}
}
