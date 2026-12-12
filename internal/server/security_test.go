// security_test.go 入站访问控制的两条闸：IP 黑名单（403 ip_blocked，/healthz 与 /panel/ 豁免，
// 只在直连对端是回环/私网时才信 XFF）与 CORS（只给本机页面，且 file:// / null 仅在启用鉴权后放行）。
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"traework2api/internal/auth"
	"traework2api/internal/upstream"
)

func securedHandler(t *testing.T, apiKey string, blacklist ...string) *Handler {
	t.Helper()
	return NewHandler(Config{
		Pool:        testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:    upstream.New(),
		APIKey:      apiKey,
		IPBlacklist: blacklist,
	})
}

func securedHandlerTrusted(t *testing.T, trusted []string, blacklist ...string) *Handler {
	t.Helper()
	return NewHandler(Config{
		Pool:           testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:       upstream.New(),
		IPBlacklist:    blacklist,
		TrustedProxies: trusted,
	})
}

func TestIPBlacklistBlocksBeforeAuth(t *testing.T) {
	h := securedHandler(t, "k", "203.0.113.7", "198.51.100.0/24")
	cases := []struct {
		name   string
		remote string
		path   string
		method string
		code   int
	}{
		{"裸 IP 命中", "203.0.113.7:5555", "/v1/chat/completions", http.MethodPost, http.StatusForbidden},
		{"CIDR 命中", "198.51.100.42:1234", "/v1/models", http.MethodGet, http.StatusForbidden},
		{"/healthz 豁免", "203.0.113.7:5555", "/healthz", http.MethodGet, http.StatusOK},
		{"未命中照常走鉴权", "192.0.2.9:1111", "/v1/models", http.MethodGet, http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, nil)
			req.RemoteAddr = c.remote
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.code {
				t.Fatalf("code=%d want %d body=%s", rec.Code, c.code, rec.Body)
			}
		})
	}
}

// XFF 只在「可信来源」才作数：公网对端写什么头都不算；docker 那种私网网关
// （172.17.0.1）在缺省配置下也不算——它自己不写 XFF，请求里出现的 XFF 全是客户端
// 自己编的，信它等于把黑名单交给攻击者。
func TestIPBlacklistTrustsXFFOnlyFromTrustedPeer(t *testing.T) {
	h := securedHandler(t, "", "1.2.3.4")

	// 公网对端 + 伪造 XFF(1.2.3.4)：不该命中（头是客户端自己写的）。
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "203.0.113.9:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("公网对端的 XFF 不该被采信（code=%d）", rec.Code)
	}

	// 回环对端（本机反代）+ XFF：该命中。
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 10.0.0.5")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("回环对端的 XFF 首段应被采信（code=%d）", rec.Code)
	}

	// docker 网桥对端（172.17.0.1，私网但不是回环、也不在 trusted_proxies）：不采信。
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "172.17.0.1:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatal("未登记的可信代理不该采信 XFF（否则随便填个干净 IP 就能绕过黑名单）")
	}

	// 同一请求，把 172.17.0.1 登记成可信代理后就该采信并命中。
	h2 := securedHandlerTrusted(t, []string{"172.17.0.1/32"}, "1.2.3.4")
	req.RemoteAddr = "172.17.0.1:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("登记为可信代理后应采信 XFF（code=%d）", rec.Code)
	}
}

// 黑名单是热项：面板保存后替换整份表，下一次请求立即按新规则判。
func TestIPBlacklistHotSwap(t *testing.T) {
	h := securedHandler(t, "")
	req := func() int {
		r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		r.RemoteAddr = "203.0.113.7:1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if got := req(); got == http.StatusForbidden {
		t.Fatalf("初始不该拦: %d", got)
	}
	h.SetInboundPolicy([]string{"203.0.113.7"}, nil)
	if got := req(); got != http.StatusForbidden {
		t.Fatalf("热加后应拦: %d", got)
	}
	h.SetInboundPolicy(nil, nil)
	if got := req(); got == http.StatusForbidden {
		t.Fatalf("热清后应放行: %d", got)
	}
}

func TestCORSOnlyLocalOrigins(t *testing.T) {
	h := securedHandler(t, "k")
	do := func(origin, method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/models", nil)
		req.RemoteAddr = "127.0.0.1:1"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	local := do("http://localhost:5173", http.MethodGet)
	if got := local.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Errorf("本机来源应回 CORS 头，实际 %q", got)
	}

	remote := do("https://evil.example", http.MethodGet)
	if got := remote.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("远端来源不该回 CORS 头，实际 %q", got)
	}

	// 预检：本机来源 204 且带 Allow-Headers（含 Anthropic 族）。
	pre := do("http://127.0.0.1:8080", http.MethodOptions)
	if pre.Code != http.StatusNoContent {
		t.Errorf("预检应 204，实际 %d", pre.Code)
	}
	if ah := pre.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(ah, "Anthropic-Version") {
		t.Errorf("预检 Allow-Headers 缺 Anthropic 族：%q", ah)
	}
}

// file:// 与 null 这类来源：没启用鉴权时浏览器区分不了「本机文件页」与别人的沙箱 iframe，
// 回 CORS 头等于让任意网页读一个不鉴权的网关。
func TestCORSNullOriginNeedsAuth(t *testing.T) {
	open := securedHandler(t, "") // 无 API key
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Origin", "null")
	rec := httptest.NewRecorder()
	open.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("未启用鉴权时不该给 null 来源 CORS 头，实际 %q", got)
	}

	locked := securedHandler(t, "k")
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Origin", "null")
	rec = httptest.NewRecorder()
	locked.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "null" {
		t.Errorf("启用鉴权后 null 来源应放行，实际 %q", got)
	}
}
