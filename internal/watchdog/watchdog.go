// Package watchdog 上游模型目录改版监控（口径搬自 workbuddy2api-panel 的同名能力）。
//
// 为什么本仓需要它：上游的模型表是**运行时下发**的，改动没有任何通知。2026-12-12 当天就
// 连撞两次——`glm-5.2` 被下架（请求直接 400 `unknown model`）、`DeepSeek-V4-Flash` 变
// 4001 `param is invalid`；两次都是客户端先报错我们才知道。这条监控每小时对 /v1/models
// 取一次指纹，模型增删或关键属性（窗口 / Max 变体 / 通道 / 订阅档 / 上代标记 / 倍率）变了
// 就推一条 webhook。
//
// 三条设计约束：
//   - **首次不吵**：开机第一次只落基线不推送，否则每次重启都像上游改了一次；
//   - **落盘基线**：重启后接着上次比（默认 data/watchdog.json），避免重启即重播；
//   - **只比属性表里那几项**：`created` 之类的噪声字段不进指纹，否则天天报「变了」。
package watchdog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"traework2api/internal/safefile"
)

const (
	defaultInterval  = time.Hour
	defaultMaxDetail = 8
	stateVersion     = 1
)

// Notifier 事件通知出口（由 internal/alert 的 Monitor 实现；接口化便于单测）。
type Notifier interface {
	Notify(message string)
}

// Lister 取当前模型列表（现网用的是 Handler.Models()：全量视图，含上代与 Max 元数据）。
type Lister func() []map[string]any

type Config struct {
	Interval  time.Duration
	File      string // 基线落盘路径；空 = 只存内存（重启后重新落基线）
	MaxDetail int    // 单类（新增/下线/变动）最多列几条，默认 8
}

type state struct {
	Version int               `json:"version"`
	Hash    string            `json:"hash"`
	Entries map[string]string `json:"entries"`
}

type Monitor struct {
	cfg    Config
	list   Lister
	notify Notifier

	mu   sync.Mutex
	prev map[string]string
	hash string
	stop chan struct{}
	once sync.Once
}

func New(cfg Config, list Lister, n Notifier) *Monitor {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.MaxDetail <= 0 {
		cfg.MaxDetail = defaultMaxDetail
	}
	m := &Monitor{cfg: cfg, list: list, notify: n}
	m.load()
	return m
}

func (m *Monitor) Run(ctx context.Context) {
	if m == nil || m.list == nil {
		return
	}
	m.mu.Lock()
	if m.stop != nil {
		m.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	m.stop = stop
	m.mu.Unlock()

	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	// 启动 15 秒后再采第一轮：让域名发现/模型表首次拉取先完成，别拿空表当基线。
	first := time.NewTimer(15 * time.Second)
	defer first.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-first.C:
			m.Tick(time.Now())
		case <-t.C:
			m.Tick(time.Now())
		}
	}
}

func (m *Monitor) Stop() {
	if m == nil {
		return
	}
	m.once.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stop != nil {
			close(m.stop)
			m.stop = nil
		}
	})
}

// Tick 采一次指纹；有变化就推一条通知。基线为空（首次）时只落盘不推送。
func (m *Monitor) Tick(now time.Time) {
	if m == nil || m.list == nil {
		return
	}
	entries, listErr := m.snapshot()
	if listErr != nil {
		// 拉表失败不该被当成「模型全下线」：只记一行日志，不动基线。
		log.Printf("WARN: [watchdog] 取模型表失败，本轮跳过：%v", listErr)
		return
	}
	hash := digest(entries)

	m.mu.Lock()
	prev, prevHash := m.prev, m.hash
	m.mu.Unlock()

	if prevHash == "" || len(prev) == 0 {
		m.store(entries, hash)
		log.Printf("[watchdog] 已落模型目录基线：%d 条（首次不告警）", len(entries))
		return
	}
	if hash == prevHash {
		return
	}

	added, removed, changed := diff(prev, entries)
	msg := m.describe(added, removed, changed)
	log.Printf("[watchdog] 上游模型目录变动：%s", msg)
	if m.notify != nil {
		m.notify.Notify("上游模型目录变动（" + now.Format("2006-01-02 15:04") + "）：" + msg)
	}
	m.store(entries, hash)
}

// snapshot 取「模型 ID → 关键属性」表。属性集只留会改变客户端行为的那几项：
// 窗口 / Max 变体 / 是否订阅专享 / 是否上代 / 通道 / 基准倍率。
func (m *Monitor) snapshot() (map[string]string, error) {
	list := m.list()
	if list == nil {
		return nil, fmt.Errorf("模型表为空（上游未返回）")
	}
	out := make(map[string]string, len(list))
	for _, e := range list {
		id, _ := e["id"].(string)
		if id == "" {
			continue
		}
		out[id] = fmt.Sprintf("ctx=%v max=%v maxmodel=%v paid=%v legacy=%v fn=%v rate=%v",
			e["context_length"], e["context_length_max"], e["max_model"],
			e["paid_only"], e["legacy"], e["function"], e["credit_rate"])
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("模型表解析后为空")
	}
	return out, nil
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func digest(entries map[string]string) string {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('|')
		b.WriteString(entries[k])
		b.WriteByte('\n')
	}
	return hashString(b.String())
}

func diff(prev, cur map[string]string) (added, removed []string, changed []string) {
	for k, v := range cur {
		old, ok := prev[k]
		if !ok {
			added = append(added, k)
			continue
		}
		if old != v {
			changed = append(changed, k+"（"+shortAttrDiff(old, v)+"）")
		}
	}
	for k := range prev {
		if _, ok := cur[k]; !ok {
			removed = append(removed, k)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	return
}

// shortAttrDiff 把两条属性串压成「哪些字段变了」的人话，避免把整串塞进通知。
func shortAttrDiff(old, cur string) string {
	ol := strings.Fields(old)
	cl := strings.Fields(cur)
	var out []string
	for i := 0; i < len(ol) && i < len(cl); i++ {
		if ol[i] == cl[i] {
			continue
		}
		k, ov, _ := strings.Cut(ol[i], "=")
		_, cv, _ := strings.Cut(cl[i], "=")
		out = append(out, k+" "+ov+"→"+cv)
	}
	if len(out) == 0 {
		return "属性变动"
	}
	return strings.Join(out, "，")
}

func (m *Monitor) describe(added, removed, changed []string) string {
	parts := []string{fmt.Sprintf("新增 %d / 下线 %d / 属性变动 %d", len(added), len(removed), len(changed))}
	add := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		shown := items
		more := ""
		if len(shown) > m.cfg.MaxDetail {
			shown = shown[:m.cfg.MaxDetail]
			more = fmt.Sprintf(" 等 %d 个", len(items))
		}
		parts = append(parts, label+"："+strings.Join(shown, "、")+more)
	}
	add("新增", added)
	add("下线", removed)
	add("变动", changed)
	return strings.Join(parts, "；")
}

// ---------------------------------------------------------------------------
// 基线落盘

func (m *Monitor) load() {
	if m.cfg.File == "" {
		return
	}
	raw, err := safefile.Read(m.cfg.File, func(b []byte) bool {
		var s state
		return json.Unmarshal(b, &s) == nil && s.Version == stateVersion && s.Entries != nil
	})
	if err != nil {
		// 没有基线是正常首启；损坏也当没有——重新落一次，不拦启动。
		if !os.IsNotExist(err) {
			log.Printf("WARN: [watchdog] 基线读取失败（按首启处理）：%v", err)
		}
		return
	}
	var s state
	if err := json.Unmarshal(raw, &s); err != nil {
		return
	}
	m.prev, m.hash = s.Entries, s.Hash
}

func (m *Monitor) store(entries map[string]string, hash string) {
	m.mu.Lock()
	m.prev, m.hash = entries, hash
	m.mu.Unlock()
	if m.cfg.File == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.File), 0o755); err != nil {
		log.Printf("WARN: [watchdog] 建基线目录失败：%v", err)
		return
	}
	body, err := json.Marshal(state{Version: stateVersion, Hash: hash, Entries: entries})
	if err != nil {
		return
	}
	if err := safefile.Write(m.cfg.File, body, 0o600); err != nil {
		log.Printf("WARN: [watchdog] 基线落盘失败：%v", err)
	}
}
