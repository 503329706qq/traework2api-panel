// Package balance 记录「池子还剩多少」的水位时间序列。
//
// 为什么需要它（2026-12-12，借鉴 workbuddy2api-panel 的 balance / credithist）：
// internal/usage 记的是**流量**（每次调用花掉多少 token），而面板一直答不出
// 「池子还剩多少、照这个速度还能撑几天」——积分刷新每 5 分钟拉一次，但只保留
// 「最近一次的值」，一刷新就覆盖，历史不可回溯。
//
// 设计取舍（详见 docs/balance-trends-design.md）：
//   - 采样点按 **小时折叠**（同一小时只留最后一个点），一条曲线 30 天 = 720 点；
//   - 超过 30 天的小时点折叠成**日点**（每天最后一个）再保留 365 天；
//   - 按 realm（cn / intl）分两条序列，**不按账号存**（账号上下线会让序列不可比）；
//   - 积分与美元不可换算，两者并存、各画一条轴，绝不相加；
//   - 刷新失败的那一轮**也记点**（Failed=true 画空心），否则图上会把「没采到」
//     画成「掉到 0」，比缺数据更误导。
package balance

import (
	"encoding/json"
	"os"
	"sort"
	"sync"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/pool"
	"traework2api/internal/safefile"
)

// FileVersion 落盘格式版本。读不了/对不上就按空库重建——历史是可再生的观测，
// 不值得为它让进程起不来。
const FileVersion = 1

const (
	// hourlyKeep 小时粒度保留 30 天，之后折叠成日粒度。
	hourlyKeep = 30 * 24 * time.Hour
	// dailyKeep 日粒度保留 365 天（折上折没有意义，直接淘汰）。
	dailyKeep = 365 * 24 * time.Hour
	// hourAlign 小时折叠的边界（本地整点）。
	hourAlign = time.Hour
)

// Point 一个采样点。积分与美元两套口径并存：cn 账号只有前者，intl 账号只有后者。
type Point struct {
	T int64 `json:"t"`

	// Credits / CreditsTotal 国内账号的剩余积分与总额（CreditUnit=credit）。
	Credits      int64 `json:"credits,omitempty"`
	CreditsTotal int64 `json:"credits_total,omitempty"`
	// USDUsed / USDLimit 国际账号的已用美元与总额（CreditUnit=usd）。
	USDUsed  float64 `json:"usd_used,omitempty"`
	USDLimit float64 `json:"usd_limit,omitempty"`

	// AccountsTotal / AccountsHealthy 同一时刻的账号数：只剩 2 个健康号时余额再高
	// 也没用，这两条要与水位对得上。
	AccountsTotal   int `json:"accounts_total,omitempty"`
	AccountsHealthy int `json:"accounts_healthy,omitempty"`

	// Failed 该轮采样失败（刷新没成功）：图上画空心点，衔接处断开。
	Failed bool `json:"failed,omitempty"`

	// Granularity hour / day，只出现在 Range 的输出里（落盘时按所在切片隐含）。
	Granularity string `json:"granularity,omitempty"`
}

type series struct {
	Hourly []Point `json:"hourly,omitempty"`
	Daily  []Point `json:"daily,omitempty"`
}

type diskFile struct {
	Version int                `json:"version"`
	Series  map[string]*series `json:"series"`
}

// Store 水位序列的存储。写入只在**采样方**（一个 goroutine）发生，
// 读取来自面板 HTTP，用一把互斥锁足够。
type Store struct {
	mu   sync.Mutex
	path string
	now  func() time.Time
	data diskFile

	lastSample time.Time
	saveErr    string
}

// New 建一个空库；path 为空表示不落盘（只读用，测试里方便）。
func New(path string) *Store {
	return &Store{path: path, now: time.Now, data: diskFile{Version: FileVersion, Series: map[string]*series{}}}
}

// Load 读盘。坏文件/版本不符一律当空库，并把解析问题留在 SaveError 里让面板显式提示。
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	raw, err := safefile.Read(s.path, validFile)
	if err != nil {
		// 文件坏了 / 主备都不合法：按空库重建（历史是可再生的观测，
		// 不值得为它让进程起不来），但必须把原因留在 SaveError 里让面板看得见。
		if !os.IsNotExist(err) {
			s.saveErr = "读取 " + s.path + " 失败，按空库重建：" + err.Error()
		}
		return nil
	}
	var f diskFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != FileVersion {
		s.saveErr = "balances.json 格式不认识，按空库重建"
		return nil
	}
	if f.Series == nil {
		f.Series = map[string]*series{}
	}
	for realm, sc := range f.Series {
		sortPoints(sc.Hourly)
		sortPoints(sc.Daily)
		f.Series[realm] = sc
	}
	s.data = f
	for _, sc := range f.Series {
		for _, p := range sc.Hourly {
			if t := time.Unix(p.T, 0); t.After(s.lastSample) {
				s.lastSample = t
			}
		}
	}
	return nil
}

// Sample 记一个采样点：同一小时只保留最后一个（后到的覆盖先到的）。
func (s *Store) Sample(realm string, p Point) error {
	if realm == "" {
		realm = "cn"
	}
	if p.T == 0 {
		p.T = s.now().Unix()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.data.Series[realm]
	if sc == nil {
		sc = &series{}
		s.data.Series[realm] = sc
	}
	t := time.Unix(p.T, 0)
	hStart := t.Truncate(hourAlign).Unix()
	if n := len(sc.Hourly); n > 0 && sc.Hourly[n-1].T >= hStart && sc.Hourly[n-1].T < hStart+int64(hourAlign/time.Second) {
		sc.Hourly[n-1] = p // 同一小时内：最后一个说了算
	} else {
		sc.Hourly = append(sc.Hourly, p)
	}
	s.lastSample = time.Unix(p.T, 0)
	s.foldLocked(sc)
	return s.saveLocked()
}

// foldLocked 把超出 hourlyKeep 的点折叠成日点（每天最后一个），并淘汰过期日点。
func (s *Store) foldLocked(sc *series) {
	cutoff := s.now().Add(-hourlyKeep).Unix()
	keep := sc.Hourly[:0]
	var fold []Point
	for _, p := range sc.Hourly {
		if p.T < cutoff {
			fold = append(fold, p)
			continue
		}
		keep = append(keep, p)
	}
	sc.Hourly = keep
	for _, p := range fold {
		day := time.Unix(p.T, 0).Truncate(24 * time.Hour).Unix()
		p.T = day
		if n := len(sc.Daily); n > 0 && sc.Daily[n-1].T == day {
			sc.Daily[n-1] = p
			continue
		}
		sc.Daily = append(sc.Daily, p)
	}
	// 折叠顺序不保证按天升序（先采到的老点可能晚折进来），排序 + 同天去重后
	// 才能靠「从头删」正确淘汰历史上限。
	if len(sc.Daily) > 1 {
		sortPoints(sc.Daily)
		dedup := sc.Daily[:0]
		for i, p := range sc.Daily {
			if i > 0 && p.T == dedup[len(dedup)-1].T {
				dedup[len(dedup)-1] = p // 同一天保留最后一个
				continue
			}
			dedup = append(dedup, p)
		}
		sc.Daily = dedup
	}
	// 日点淘汰：只留 dailyKeep 内的。
	dCut := s.now().Add(-dailyKeep).Unix()
	if len(sc.Daily) > 0 {
		i := 0
		for i < len(sc.Daily) && sc.Daily[i].T < dCut {
			i++
		}
		if i > 0 {
			sc.Daily = append(sc.Daily[:0], sc.Daily[i:]...)
		}
	}
}

// saveLocked 落盘。失败只记 saveErr（不 panic、不重试）：采样是旁路观测，
// 写不进去不该让进程或刷新循环挂掉。
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		s.saveErr = "序列化 balances 失败：" + err.Error()
		return err
	}
	if err := safefile.Write(s.path, raw, 0o644); err != nil {
		s.saveErr = "写 " + s.path + " 失败：" + err.Error()
		return err
	}
	s.saveErr = ""
	return nil
}

// Range 取 since 之后的序列（日点只取 since 之前的尾部，避免 7 天窗口里冒出一年前的点）。
func (s *Store) Range(since time.Time, now time.Time) map[string][]Point {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]Point, len(s.data.Series))
	cut := since.Unix()
	for realm, sc := range s.data.Series {
		pts := make([]Point, 0, len(sc.Daily)+len(sc.Hourly))
		for _, p := range sc.Daily {
			if p.T < cut {
				continue
			}
			p.Granularity = "day"
			pts = append(pts, p)
		}
		for _, p := range sc.Hourly {
			if p.T < cut {
				continue
			}
			p.Granularity = "hour"
			pts = append(pts, p)
		}
		sort.Slice(pts, func(i, j int) bool { return pts[i].T < pts[j].T })
		out[realm] = pts
	}
	return out
}

// LastSample 最近一次采样时刻（零值 = 还没采过）。
func (s *Store) LastSample() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSample
}

// SaveError 最近一次落盘/读取错误（空 = 一切正常）。面板显式展示，别静默。
func (s *Store) SaveError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveErr
}

// Aggregate 把「当前池子状态」按 realm 聚合成一个采样点。
//
// 只读 pool.Status，不碰上游：采样时刻的余额就是池子里已经刷出来的那份，
// 再次请求上游只会让「余额刷新」与「趋势采样」两条链路互相拖慢。
func Aggregate(list []pool.Status) map[string]Point {
	out := map[string]Point{}
	for _, st := range list {
		realm := st.Realm
		if realm == "" {
			realm = auth.RealmCN
		}
		p := out[realm]
		p.AccountsTotal++
		if !st.Disabled && !st.Cooling {
			p.AccountsHealthy++
		}
		if st.CreditUnit == "usd" {
			p.USDUsed += st.UsedUSD
			p.USDLimit += st.LimitUSD
		} else {
			p.Credits += st.Credits
			p.CreditsTotal += st.CreditsTotal
		}
		out[realm] = p
	}
	return out
}

func validFile(b []byte) bool {
	var f diskFile
	// 只要能解成 JSON 就算「文件没坏」：真正的版本/结构判定交给 Load。
	return json.Unmarshal(b, &f) == nil
}

func sortPoints(ps []Point) {
	sort.Slice(ps, func(i, j int) bool { return ps[i].T < ps[j].T })
}
