// watchdog_test.go 目录监控的语义：首轮只落基线不推送、增删改分类正确、无变化不推送、
// 基线文件能跨重启接上（重启不该把同一份目录再报一次）。
package watchdog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recorder) Notify(s string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, s)
	r.mu.Unlock()
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func model(id string, ctx int, extra map[string]any) map[string]any {
	m := map[string]any{"id": id, "context_length": ctx, "function": "solo_work_lite", "credit_rate": 0.1}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestFirstTickIsSilentBaseline(t *testing.T) {
	rec := &recorder{}
	list := func() []map[string]any { return []map[string]any{model("cn:a", 200000, nil)} }
	m := New(Config{}, list, rec)
	m.Tick(time.Now())
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("首轮应只落基线: %v", got)
	}
	m.Tick(time.Now())
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("目录没变不该推送: %v", got)
	}
}

func TestDetectsAddRemoveAndAttrChange(t *testing.T) {
	rec := &recorder{}
	cur := []map[string]any{model("cn:a", 200000, nil), model("cn:b", 116000, nil)}
	list := func() []map[string]any { return cur }
	m := New(Config{}, list, rec)
	m.Tick(time.Now()) // 基线

	cur = []map[string]any{
		model("cn:a", 1000000, map[string]any{"max_available": true, "max_model": "a__max"}),
		model("cn:c", 256000, nil),
	}
	m.Tick(time.Now())
	msgs := rec.all()
	if len(msgs) != 1 {
		t.Fatalf("应推一条变动通知: %v", msgs)
	}
	msg := msgs[0]
	for _, want := range []string{"新增 1", "下线 1", "属性变动 1", "cn:c", "cn:b", "cn:a"} {
		if !strings.Contains(msg, want) {
			t.Errorf("通知里应有 %q: %s", want, msg)
		}
	}
	if !strings.Contains(msg, "ctx 200000→1000000") {
		t.Errorf("属性变动要说清哪个字段变了: %s", msg)
	}
}

func TestPersistenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "watchdog.json")
	list := func() []map[string]any { return []map[string]any{model("cn:a", 200000, nil)} }

	rec1 := &recorder{}
	m1 := New(Config{File: file}, list, rec1)
	m1.Tick(time.Now())
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("基线应落盘: %v", err)
	}

	// 重启：同一份目录不该再报一次。
	rec2 := &recorder{}
	m2 := New(Config{File: file}, list, rec2)
	m2.Tick(time.Now())
	if got := rec2.all(); len(got) != 0 {
		t.Fatalf("重启后同目录不该重复告警: %v", got)
	}

	// 变了要报。
	list2 := func() []map[string]any { return []map[string]any{model("cn:a", 200000, nil), model("cn:b", 1, nil)} }
	rec3 := &recorder{}
	m3 := New(Config{File: file}, list2, rec3)
	m3.Tick(time.Now())
	if got := rec3.all(); len(got) != 1 || !strings.Contains(got[0], "新增 1") {
		t.Fatalf("新增模型应告警: %v", got)
	}
}

// Run 的首轮有 15s 延迟（等域名发现/首次拉表），这里只验证 ctx 取消能干净退出。
func TestRunStopsOnContextCancel(t *testing.T) {
	rec := &recorder{}
	m := New(Config{Interval: time.Millisecond}, func() []map[string]any {
		return []map[string]any{model("cn:a", 1, nil)}
	}, rec)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run 没在 ctx 取消后退出")
	}
}
