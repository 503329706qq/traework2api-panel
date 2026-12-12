// models_legacy_test.go 上代（Legacy）条目的两个视图：
//   - 面板（h.Models）要看得见，带 legacy 标记，供「显示上代」开关与运维核对；
//   - 对外 /v1/models 不列，避免客户端选到已被上游下架的模型（2026-12-12 现网实测
//     15 个上代里 6 个回 solo 4001，带 __dev 绕过 Max 后同样 4001）。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"traework2api/internal/upstream"
)

func modelIDs(list []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, m := range list {
		if id, ok := m["id"].(string); ok {
			out[id] = m
		}
	}
	return out
}

func TestPanelListKeepsLegacyButPublicModelsHideIt(t *testing.T) {
	maxInfo := maxModel()
	legacy := upstream.ModelInfo{
		ID: "glm-5", Name: "GLM-5", Function: "solo_coder",
		ContextWindow: 200000, Legacy: true, LegacyWhy: "客户端标记不可见",
	}
	installCatalog(t, maxInfo, legacy)

	h := NewHandler(Config{Pool: testPoolWith(), Upstream: &upstream.Client{}})

	// 面板视图：上代仍在，且带标记与原因（否则页面上没法解释为什么默认藏起来）
	panel := modelIDs(h.Models())
	got, ok := panel["cn:glm-5.2"]
	if !ok {
		t.Fatalf("面板列表缺基名模型 glm-5.2")
	}
	if _, has := got["legacy"]; has {
		t.Errorf("非上代模型不该带 legacy 标记: %v", got["legacy"])
	}
	leg, ok := panel["cn:glm-5"]
	if !ok {
		t.Fatal("面板列表应保留上代条目（h.Models 是全量视图）")
	}
	if leg["legacy"] != true || leg["legacy_reason"] == "" {
		t.Errorf("上代条目缺标记/原因: legacy=%v reason=%v", leg["legacy"], leg["legacy_reason"])
	}

	// 对外接口：上代不出现
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	public := modelIDs(resp.Data)
	if _, listed := public["cn:glm-5"]; listed {
		t.Error("/v1/models 不该列上代模型 cn:glm-5")
	}
	if _, listed := public["cn:glm-5.2"]; !listed {
		t.Errorf("/v1/models 少了正常模型 glm-5.2")
	}
}

// TestPublicModelsReportEffectiveContext Max 默认开后，对外 context_length 必须是**生效**口径
// （能开 1M 的报 1M），否则按该字段算截断点的客户端会把请求白白截到 200K；默认档另存
// context_length_dev，面板仍拿 __dev 口径自己渲染。
func TestPublicModelsReportEffectiveContext(t *testing.T) {
	installCatalog(t, maxModel())
	h := NewHandler(Config{Pool: testPoolWith(), Upstream: &upstream.Client{}})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	pub, ok := modelIDs(resp.Data)["cn:glm-5.2"]
	if !ok {
		t.Fatal("/v1/models 缺 cn:glm-5.2")
	}
	if got, _ := pub["context_length"].(float64); got != 1000000 {
		t.Errorf("对外 context_length 应报生效口径 1000000，实际 %v", pub["context_length"])
	}
	if got, _ := pub["context_length_dev"].(float64); got != 116000 {
		t.Errorf("默认档应留在 context_length_dev=116000，实际 %v", pub["context_length_dev"])
	}
	if got, _ := pub["context_length_max"].(float64); got != 1000000 {
		t.Errorf("context_length_max 应保持 1000000，实际 %v", pub["context_length_max"])
	}

	// 面板视图保持 __dev 口径：模型页自己按 max_available 决定显示哪一档（tooltip 里写默认档）。
	panel, ok := modelIDs(h.Models())["cn:glm-5.2"]
	if !ok {
		t.Fatal("面板视图缺 cn:glm-5.2")
	}
	if got := modelInt(panel["context_length"]); got != 116000 {
		t.Errorf("面板 context_length 应保持 __dev 口径 116000，实际 %v", panel["context_length"])
	}
}
