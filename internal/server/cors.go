// cors.go 入站访问控制：本地页面跨域 + IP 黑名单（口径搬自 workbuddy2api-panel 的
// security.ip_blacklist 与 applyCORS）。
//
// 为什么本仓需要：7864 一直对 0.0.0.0/0 开放、key 还是短的共享串，被扫是必然的。
// 这里给两件**最便宜**的止血工具：
//   - 黑名单：把扫得起劲的 IP/CIDR 直接 403，且拦在鉴权与请求日志之前——被拦的流量
//     不选号、不写台账（记下来正是要被清掉的那类噪音）；
//   - CORS：只给「本机页面」（file:// / app:// / null / localhost / 127.0.0.1 / ::1）
//     回 CORS 头，远端网页拿不到，浏览器就读不到响应体。不引入 `*`：本网关只有一把
//     管理员密钥，通配等于让任意网页借浏览器读带密钥的响应。
package server

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// localOriginHosts 只认这三个主机名（含 https://localhost，与上游口径一致）。
var localOriginHosts = map[string]struct{}{
	"127.0.0.1": {},
	"localhost": {},
	"::1":       {},
}

// isLocalOrigin 判断 Origin 是否来自本机页面。
//
// authRequired = 网关配了 API Key。没配时浏览器无法区分「本机文件页」与别人的沙箱
// iframe——两者 Origin 都是 "null"，file:// / app:// 同理，于是回 CORS 头等于让任意
// 网页读一个不鉴权的网关。这几种来源只在启用鉴权后放行。
func isLocalOrigin(origin string, authRequired bool) bool {
	if origin == "" {
		return false
	}
	if origin == "null" || strings.HasPrefix(origin, "file://") || strings.HasPrefix(origin, "app://") {
		return authRequired
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	_, ok := localOriginHosts[u.Hostname()] // Hostname() 会去掉 IPv6 的方括号
	return ok
}

// applyCORS 在响应头上写跨域许可；非本地来源不写任何头并返回 false。
// 必须在 WriteHeader 之前调用（ServeHTTP 里就是第一件事）。
//
// Allow-Headers 除 Authorization / Content-Type / X-Api-Key 外还要带 Anthropic 那一族：
// withAnthropicAuth 靠 anthropic-version 识别客户端，预检不放行它，浏览器里的
// Anthropic 客户端会在预检阶段就被挡掉。
func applyCORS(h http.Header, origin string, authRequired bool) bool {
	if !isLocalOrigin(origin, authRequired) {
		return false
	}
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Access-Control-Allow-Headers",
		"Authorization, Content-Type, X-Api-Key, Anthropic-Version, Anthropic-Beta, anthropic-dangerous-direct-browser-access")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Max-Age", "600")
	h.Add("Vary", "Origin") // 响应随 Origin 变化，避免被共享缓存串用
	return true
}

// ipBlacklist 归一化后的入站 IP 黑名单。零值安全：nil 的 Blocks 返回 false。
//
// 单个 IP 与 CIDR 混写：裸 IP 存成 /32（v4）或 /128（v6），CIDR 原样但 Masked 掉主机位
// ——写 1.2.3.4/24 时按 1.2.3.0/24 判，避免「以为只封一个地址」。
type ipBlacklist []netip.Prefix

// normalizeIPBlacklist 把配置里的原始条目归一化；非法条目跳过（宁可少拦，不因此启动失败）。
// 返回跳过的条目数，供启动日志提醒改写错的那条。
func normalizeIPBlacklist(in []string) (ipBlacklist, []string) {
	var out ipBlacklist
	var bad []string
	for _, entry := range in {
		s := strings.TrimSpace(entry)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		bad = append(bad, s)
	}
	return out, bad
}

// Blocks 报告 addr 是否命中黑名单。空 addr / 解析失败 → 不拦
// （宁可放行也不因为取不到 IP 就把流量全挡掉）。
func (b ipBlacklist) Blocks(addr string) bool {
	if len(b) == 0 || addr == "" {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range b {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientIPForPolicy 取用于黑名单判定的客户端 IP。
//
// X-Forwarded-For 只在**可信来源**才采信：直连对端是回环，或对端落在
// security.trusted_proxies 里（自己放的反代）。为什么不能见到私网就信：
// docker 的 userland-proxy（缺省开）让所有外部请求的对端都变成 172.17.0.1——
// 那是**代理本身**，而它并不写 XFF，于是请求里出现的 XFF 全是客户端自己编的。
// 「私网就信」在这种部署下等于把黑名单交给攻击者（随便填个干净 IP 就绕过了）。
func clientIPForPolicy(r *http.Request, trusted ipBlacklist) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		peer = host
	}
	trust := false
	if p, err := netip.ParseAddr(peer); err == nil {
		p = p.Unmap()
		trust = p.IsLoopback() || trusted.Blocks(peer)
	}
	if trust {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if i := strings.IndexByte(xff, ','); i >= 0 {
				return strings.TrimSpace(xff[:i])
			}
			return xff
		}
	}
	return peer
}

// SetInboundPolicy 热替换入站策略（黑名单 + 可信代理）：启动时 NewHandler 调一次，
// 面板保存配置后再调一次。无法解析的条目跳过并留一行 WARN——写错一条不该让网关起不来。
func (h *Handler) SetInboundPolicy(blacklist, trusted []string) {
	norm, bad := normalizeIPBlacklist(blacklist)
	trust, badT := normalizeIPBlacklist(trusted)
	h.ipBlockMu.Lock()
	h.ipBlock = norm
	h.trustedProxies = trust
	h.ipBlockMu.Unlock()
	if len(bad) > 0 {
		log.Printf("WARN: [security] ip_blacklist 跳过 %d 条无法解析的条目：%v", len(bad), bad)
	}
	if len(badT) > 0 {
		log.Printf("WARN: [security] trusted_proxies 跳过 %d 条无法解析的条目：%v", len(badT), badT)
	}
}

// ipBlocked 报告入站请求是否命中黑名单。读侧只取一次快照，不持锁走判定。
func (h *Handler) ipBlocked(r *http.Request) bool {
	h.ipBlockMu.RLock()
	list, trusted := h.ipBlock, h.trustedProxies
	h.ipBlockMu.RUnlock()
	return list.Blocks(clientIPForPolicy(r, trusted))
}
