// Package alert 账号池可用性阈值告警（口径搬自 workbuddy2api-panel 的同名包）。
//
// 为什么本仓需要它：2026-12-11 起上游把整池 13 个号的对话请求全判 4011，用量台账显示
// 当天 132 个请求 132 个错、0 token——但没有任何人收到通知，是隔天才发现的。池子「悄悄
// 挂掉」这件事只靠人盯面板必然漏。
//
// 设计取舍（与 workbuddy 一致，都是踩过的坑）：
//   - **两 tick 确认**：单次采样不告警，连续 ForTicks 轮不健康才发，避免上游抖一下就吵；
//   - **恢复也要两 tick**：ClearTicks 轮连续达标才发 resolve，防止在阈值附近来回横跳刷屏；
//   - **启动宽限**：进程刚起来账号还没探活，StartupGrace 内不采样；
//   - **旁路**：webhook 失败只记一行日志，绝不重试、绝不阻塞主链路；
//   - 签名是 HMAC-SHA256（Secret 非空才发），接收方可以据此拒伪造。
package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

const (
	defaultInterval     = 30 * time.Second
	defaultTimeout      = 5 * time.Second
	defaultForTicks     = 2
	defaultClearTicks   = 2
	defaultStartupGrace = 30 * time.Second
	defaultRecover      = 1
	defaultServiceName  = "traework2api"
)

// Health 单个地区的池子健康快照（由调用方从 pool.Status 聚合）。
type Health struct {
	Total, Healthy, Cooling, Disabled, Breaker, Degraded, InFlight int
}

// Source 告警采样源。realm 取 "cn" / "intl"。
type Source interface {
	Health(realm string) Health
}

type Config struct {
	Enabled          bool
	WebhookURL       string
	Secret           string
	Interval         time.Duration
	Timeout          time.Duration
	StartupGrace     time.Duration
	MinHealthyCN     int
	MinHealthyIntl   int
	RecoverHealthy   int
	BreakerThreshold int
	ForTicks         int
	ClearTicks       int
	SendResolve      bool
	ServiceName      string
}

func (c *Config) normalize() {
	if c.Interval <= 0 {
		c.Interval = defaultInterval
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.StartupGrace <= 0 {
		c.StartupGrace = defaultStartupGrace
	}
	if c.ForTicks <= 0 {
		c.ForTicks = defaultForTicks
	}
	if c.ClearTicks <= 0 {
		c.ClearTicks = defaultClearTicks
	}
	if c.RecoverHealthy <= 0 {
		c.RecoverHealthy = defaultRecover
	}
	// 恢复阈值必须不低于告警下限，否则「恢复」条件永远成立：每次 tick 都是
	// 不健康→告警、下一个 tick 又达标→静默恢复→再告警，webhook 会被同一件事刷屏。
	// 2026-12-12 本地联调时真踩到（min=99 / recover=1，36 秒内推了 6 条一模一样的告警）。
	if floor := max(c.MinHealthyCN, c.MinHealthyIntl); floor > 0 && c.RecoverHealthy < floor {
		log.Printf("WARN: [alert] recover_healthy(%d) 低于 min_healthy(%d)，已按 %d 处理（否则会在阈值两侧反复告警）",
			c.RecoverHealthy, floor, floor)
		c.RecoverHealthy = floor
	}
	if c.ServiceName == "" {
		c.ServiceName = defaultServiceName
	}
}

type ruleState int

const (
	stateOK ruleState = iota
	statePending
	stateFiring
)

type rule struct {
	id, severity, realm string
	sample              func(Source) (value float64, bad, recovered bool, threshold float64, msg string)
	state               ruleState
	badTicks            int
	clearCount          int
	since               time.Time
}

type event int

const (
	eventNone event = iota
	eventAlert
	eventResolve
)

func (r *rule) step(now time.Time, src Source, forTicks, clearTicks int) (event, float64, float64, string) {
	v, bad, recovered, th, msg := r.sample(src)
	switch r.state {
	case stateOK:
		if !bad {
			return eventNone, 0, 0, ""
		}
		r.state = statePending
		r.badTicks = 0
		fallthrough
	case statePending:
		if !bad {
			r.state = stateOK
			r.badTicks = 0
			return eventNone, 0, 0, ""
		}
		r.badTicks++
		if r.badTicks >= forTicks {
			r.state = stateFiring
			r.since = now
			r.clearCount = 0
			return eventAlert, v, th, msg
		}
	case stateFiring:
		if recovered {
			r.clearCount++
			if r.clearCount >= clearTicks {
				r.state = stateOK
				r.badTicks = 0
				r.clearCount = 0
				return eventResolve, v, th, msg
			}
		} else {
			r.clearCount = 0
		}
	}
	return eventNone, 0, 0, ""
}

func newRules(cfg Config) []*rule {
	var rs []*rule
	for _, rc := range []struct {
		realm string
		min   int
	}{{"cn", cfg.MinHealthyCN}, {"intl", cfg.MinHealthyIntl}} {
		if rc.min <= 0 {
			continue
		}
		realm, min := rc.realm, rc.min
		rs = append(rs, &rule{
			id: "realm_healthy_low", severity: "critical", realm: realm,
			sample: func(src Source) (float64, bool, bool, float64, string) {
				h := src.Health(realm)
				v := float64(h.Healthy)
				bad := v < float64(min)
				return v, bad, v >= float64(cfg.RecoverHealthy), float64(min),
					fmt.Sprintf("%s 地区健康账号 %d 个，低于阈值 %d（总 %d / 冷却 %d / 禁用 %d）",
						realm, int(v), min, h.Total, h.Cooling, h.Disabled)
			},
		})
	}
	if cfg.BreakerThreshold > 0 {
		th := cfg.BreakerThreshold
		rs = append(rs, &rule{
			id: "breaker_high", severity: "warning",
			sample: func(src Source) (float64, bool, bool, float64, string) {
				v := float64(src.Health("cn").Breaker + src.Health("intl").Breaker)
				return v, v >= float64(th), v < float64(th), float64(th),
					fmt.Sprintf("熔断中的账号 %d 个，达到阈值 %d", int(v), th)
			},
		})
	}
	return rs
}

type RealmSnapshot struct {
	Total    int `json:"total"`
	Healthy  int `json:"healthy"`
	Cooling  int `json:"cooling"`
	Disabled int `json:"disabled"`
	Breaker  int `json:"breaker"`
	Degraded int `json:"degraded"`
	InFlight int `json:"in_flight"`
}

type Snapshot struct {
	CN   RealmSnapshot `json:"cn"`
	Intl RealmSnapshot `json:"intl"`
}

type Payload struct {
	Version   int       `json:"version"`
	Event     string    `json:"event"`
	Service   string    `json:"service"`
	Rule      string    `json:"rule"`
	Severity  string    `json:"severity"`
	Realm     string    `json:"realm,omitempty"`
	Value     float64   `json:"value"`
	Threshold float64   `json:"threshold"`
	Message   string    `json:"message"`
	Since     time.Time `json:"since"`
	FiredAt   time.Time `json:"fired_at"`
	Snapshot  Snapshot  `json:"snapshot"`
}

type Monitor struct {
	cfg       Config
	src       Source
	rules     []*rule
	client    *http.Client
	startedAt time.Time
	mu        sync.Mutex
	stop      chan struct{}
	stopOnce  sync.Once
}

func New(cfg Config, src Source) *Monitor {
	cfg.normalize()
	return &Monitor{
		cfg: cfg, src: src, rules: newRules(cfg), startedAt: time.Now(),
		client: &http.Client{
			Timeout: cfg.Timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 2 {
					return fmt.Errorf("too many redirects")
				}
				if req.URL.Host != via[0].URL.Host {
					return fmt.Errorf("cross-host redirect refused")
				}
				return nil
			},
		},
	}
}

func (m *Monitor) Run(ctx context.Context) {
	if !m.cfg.Enabled || m.src == nil {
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
	m.Tick(time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
			m.Tick(time.Now())
		}
	}
}

func (m *Monitor) Stop() {
	m.stopOnce.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stop != nil {
			close(m.stop)
			m.stop = nil
		}
	})
}

func (m *Monitor) Tick(now time.Time) {
	if !m.cfg.Enabled || m.src == nil {
		return
	}
	if now.Sub(m.startedAt) < m.cfg.StartupGrace {
		return
	}
	for _, r := range m.rules {
		ev, value, threshold, msg := r.step(now, m.src, m.cfg.ForTicks, m.cfg.ClearTicks)
		switch ev {
		case eventAlert:
			m.send("alert", r, now, value, threshold, msg)
		case eventResolve:
			if m.cfg.SendResolve {
				m.send("resolve", r, now, value, threshold, msg)
			}
		}
	}
}

func (m *Monitor) snapshot() Snapshot {
	to := func(h Health) RealmSnapshot {
		return RealmSnapshot{Total: h.Total, Healthy: h.Healthy, Cooling: h.Cooling, Disabled: h.Disabled,
			Breaker: h.Breaker, Degraded: h.Degraded, InFlight: h.InFlight}
	}
	var s Snapshot
	if m.src != nil {
		s.CN = to(m.src.Health("cn"))
		s.Intl = to(m.src.Health("intl"))
	}
	return s
}

func (m *Monitor) send(eventName string, r *rule, now time.Time, value, threshold float64, msg string) {
	m.post(Payload{
		Version: 1, Event: eventName, Service: m.cfg.ServiceName, Rule: r.id, Severity: r.severity,
		Realm: r.realm, Value: value, Threshold: threshold, Message: msg, Since: r.since, FiredAt: now,
		Snapshot: m.snapshot(),
	}, r.id)
}

// Notify 推一条无阈值语义的通知（上游模型目录变动这类事件型消息）。
//
// 只要配了 webhook 就发——**不看 Enabled**：Enabled 管的是池子阈值规则，运维可能只想收
// 「上游目录变了」而暂时关掉健康告警。没配 webhook 或队列侧静默，绝不影响主链路。
func (m *Monitor) Notify(message string) {
	if m == nil || m.cfg.WebhookURL == "" {
		return
	}
	m.post(Payload{
		Version: 1, Event: "notify", Service: m.cfg.ServiceName, Rule: "notify", Severity: "info",
		Message: message, FiredAt: time.Now(), Snapshot: m.snapshot(),
	}, "notify")
}

// Enabled 是否真的会往 webhook 发东西（面板/启动日志用来说人话）。
func (m *Monitor) Enabled() bool { return m != nil && m.cfg.Enabled && m.cfg.WebhookURL != "" }

// post 发 payload 到 webhook（HMAC 签名同规则事件；失败只记日志，不重试）。
func (m *Monitor) post(p Payload, tag string) {
	if m.cfg.WebhookURL == "" {
		return
	}
	body, err := json.Marshal(p)
	if err != nil {
		log.Printf("WARN: [alert] marshal payload rule=%s: %v", tag, err)
		return
	}
	req, err := http.NewRequest(http.MethodPost, m.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("WARN: [alert] build request rule=%s: %v", tag, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "traework2api-alert/1")
	if m.cfg.Secret != "" {
		mac := hmac.New(sha256.New, []byte(m.cfg.Secret))
		mac.Write(body)
		req.Header.Set("X-TW2A-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := m.client.Do(req)
	if err != nil {
		log.Printf("WARN: [alert] webhook post failed rule=%s: %v", tag, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		log.Printf("WARN: [alert] webhook returned %d rule=%s", resp.StatusCode, tag)
	}
}
