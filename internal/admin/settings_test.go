package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// settingsAdmin 在 archiveAdmin 的基础上接上运行时回调，
// 用来断言"改设置后组件真的收到了新值"，而不只是落库成功。
func settingsAdmin(t *testing.T) (*Admin, *[]string, *slog.LevelVar) {
	t.Helper()
	a := archiveAdmin(t)
	lv := new(slog.LevelVar)
	lv.Set(slog.LevelInfo)
	a.LevelVar = lv
	regions := new([]string)
	a.SetRegion = func(v string) { *regions = append(*regions, v) }
	return a, regions, lv
}

func patchSettings(t *testing.T, a *Admin, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/api/settings", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Trim-Username", "admin")
	req.Header.Set("X-Trim-Userid", "1000")
	req.Header.Set("X-Trim-Isadmin", "true")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

type runtimeView struct {
	Runtime map[string]struct {
		Value  string `json:"value"`
		Source string `json:"source"`
	} `json:"runtime"`
}

// 后台改 region / 日志级别 / 删除模式必须立即生效：
// 只落库不推给组件，用户会看到"保存成功但没变化"。
func TestRuntimeSettingsHotApply(t *testing.T) {
	a, regions, lv := settingsAdmin(t)

	rec := patchSettings(t, a, map[string]any{
		"region":     "cn-north-1",
		"logLevel":   "debug",
		"deleteMode": "trash",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 状态 = %d，body = %s", rec.Code, rec.Body.String())
	}

	if len(*regions) != 1 || (*regions)[0] != "cn-north-1" {
		t.Fatalf("SetRegion 收到 %v，期望 [cn-north-1]", *regions)
	}
	if got := lv.Level(); got != slog.LevelDebug {
		t.Fatalf("日志级别 = %v，期望 debug", got)
	}

	s, err := a.Store.Settings()
	if err != nil {
		t.Fatalf("读设置: %v", err)
	}
	if s.Region != "cn-north-1" || s.LogLevel != "debug" || s.DeleteMode != "trash" {
		t.Fatalf("落库值不对: %+v", s)
	}

	// GET 要把"值来自后台还是环境变量"告诉前端，否则界面没法解释回落。
	rec = adminGet(t, a, "/api/settings")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 状态 = %d", rec.Code)
	}
	var view runtimeView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v（body %s）", err, rec.Body.String())
	}
	for _, k := range []string{"region", "logLevel", "deleteMode"} {
		if got := view.Runtime[k].Source; got != "settings" {
			t.Fatalf("%s 的 source = %q，期望 settings", k, got)
		}
	}
	if view.Runtime["region"].Value != "cn-north-1" {
		t.Fatalf("runtime.region = %q", view.Runtime["region"].Value)
	}
}

// 非法值必须在落库之前拒绝：先写后校验会留下半成品配置，
// 而半成品配置会在下次启动时把服务带进未知状态。
func TestRuntimeSettingsValidation(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"大写 region", map[string]any{"region": "US-East-1"}},
		{"region 带空格", map[string]any{"region": "us east 1"}},
		{"未知日志级别", map[string]any{"logLevel": "verbose"}},
		{"未知删除模式", map[string]any{"deleteMode": "shred"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, regions, _ := settingsAdmin(t)
			rec := patchSettings(t, a, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态 = %d，期望 400，body = %s", rec.Code, rec.Body.String())
			}
			s, err := a.Store.Settings()
			if err != nil {
				t.Fatalf("读设置: %v", err)
			}
			if s.Region != "" || s.LogLevel != "" || s.DeleteMode != "" {
				t.Fatalf("校验失败却落库了: %+v", s)
			}
			if len(*regions) != 0 {
				t.Fatalf("校验失败却改了 region: %v", *regions)
			}
		})
	}
}

// 空串语义是"清除后台覆盖，回落到环境变量"，不是"设成空值"。
// 这两者混淆会让用户没法把控制权交回 env。
func TestRuntimeSettingsClearFallsBackToEnv(t *testing.T) {
	a, regions, _ := settingsAdmin(t)
	if rec := patchSettings(t, a, map[string]any{"region": "cn-north-1"}); rec.Code != http.StatusOK {
		t.Fatalf("首次 PATCH 失败: %s", rec.Body.String())
	}
	if rec := patchSettings(t, a, map[string]any{"region": ""}); rec.Code != http.StatusOK {
		t.Fatalf("清除 PATCH 失败: %s", rec.Body.String())
	}

	s, err := a.Store.Settings()
	if err != nil {
		t.Fatalf("读设置: %v", err)
	}
	if s.Region != "" {
		t.Fatalf("清除后 DB 里仍有 region = %q", s.Region)
	}
	if got := (*regions)[len(*regions)-1]; got != a.Cfg.Region {
		t.Fatalf("清除后 SetRegion 收到 %q，期望回落到 env 的 %q", got, a.Cfg.Region)
	}

	rec := adminGet(t, a, "/api/settings")
	var view runtimeView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := view.Runtime["region"].Source; got != "env" {
		t.Fatalf("source = %q，期望 env", got)
	}
	if view.Runtime["region"].Value != a.Cfg.Region {
		t.Fatalf("value = %q，期望 %q", view.Runtime["region"].Value, a.Cfg.Region)
	}
}
