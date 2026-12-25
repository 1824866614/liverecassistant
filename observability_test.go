package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withTempLog 把全局日志文件临时指向一个临时目录，测试结束后恢复原状。
func withTempLog(t *testing.T) string {
	t.Helper()
	oldFile, oldDir, oldSize := logFile, logDir, logFileSize
	oldMax, oldKeep := logMaxBytes, logKeepFiles
	oldRing := logRing
	oldLevel := currentLogLevel()
	dir := t.TempDir()
	logRing = &ringBuffer{max: 800}
	SetLogLevel(LogLevelNormal)
	if err := initLog(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		logMu.Lock()
		if logFile != nil {
			_ = logFile.Close()
		}
		logFile, logDir, logFileSize = oldFile, oldDir, oldSize
		logMu.Unlock()
		logMaxBytes, logKeepFiles = oldMax, oldKeep
		logRing = oldRing
		SetLogLevel(oldLevel)
	})
	return dir
}

// TestLogRotation 验证日志文件按大小轮转：超过上限滚成 .1，旧的继续后移，最多保留 keep 个。
func TestLogRotation(t *testing.T) {
	dir := withTempLog(t)
	logMaxBytes = 200 // 调小上限，方便触发
	logKeepFiles = 2

	// 写足够多行触发多次轮转
	for i := 0; i < 40; i++ {
		logInf("rotation-test-line-%03d padding padding padding", i)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, en := range entries {
		names[en.Name()] = true
	}
	// 必须有当前文件与 .1；.2 可以有（保留 2 个历史）；.3 不允许存在
	if !names["liverecassistant.log"] {
		t.Fatalf("轮转后缺少当前日志文件，目录内容: %v", names)
	}
	if !names["liverecassistant.log.1"] {
		t.Fatalf("轮转后缺少 liverecassistant.log.1，目录内容: %v", names)
	}
	if names["liverecassistant.log.3"] {
		t.Fatalf("保留 2 个历史时不应出现 .3，目录内容: %v", names)
	}
	// 当前文件大小应小于阈值（轮转后从头写）
	st, err := os.Stat(filepath.Join(dir, "liverecassistant.log"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > logMaxBytes+200 {
		t.Fatalf("轮转后当前文件仍过大: %d", st.Size())
	}
}

// TestUILogEndpoint 验证 /api/ui-log 把前端点击写进 [UI] 日志，且空 action 被拒。
func TestUILogEndpoint(t *testing.T) {
	dir := withTempLog(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()
	// 默认配置的 log_level 是 off，这里显式打开日志用于断言 [UI] 行
	SetLogLevel(LogLevelNormal)
	defer SetLogLevel(LogLevelOff)

	// 正常上报（与前端实际发送的格式一致：「点击 按钮「...」」）
	body, _ := json.Marshal(map[string]string{"action": "点击 按钮「清理失效」", "detail": "#pruneHistBtn pruneHistory()"})
	resp, err := http.Post(srv.URL+"/api/ui-log", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("ui-log 应返回 200，实际 %d", resp.StatusCode)
	}
	lines := logRing.Tail(50)
	found := false
	for _, l := range lines {
		if strings.Contains(l, "[UI] 点击 按钮「清理失效」") && strings.Contains(l, "#pruneHistBtn") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("日志里找不到 [UI] 点击记录，实际: %v", lines)
	}
	// 文件里也应有该行
	data, _ := os.ReadFile(filepath.Join(dir, "liverecassistant.log"))
	if !strings.Contains(string(data), "[UI] 点击 按钮「清理失效」") {
		t.Fatalf("日志文件里找不到 [UI] 记录: %s", string(data))
	}

	// 缺 action 应 400
	resp2, err := http.Post(srv.URL+"/api/ui-log", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 400 {
		t.Fatalf("空 action 应返回 400，实际 %d", resp2.StatusCode)
	}
	// GET 应 405
	resp3, err := http.Get(srv.URL + "/api/ui-log")
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 405 {
		t.Fatalf("GET ui-log 应返回 405，实际 %d", resp3.StatusCode)
	}
}

// TestAPIAuditMiddleware 验证：
//   - 轮询接口（GET /api/status、/api/logs、/api/history、/api/encode-history）不写审计日志；
//   - 其他接口（DELETE /api/history?id=）写一条 [API] 审计；
//   - 4xx 记为 WRN，含状态码。
func TestAPIAuditMiddleware(t *testing.T) {
	withTempLog(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()
	// 默认配置的 log_level 是 off，这里显式打开日志用于断言审计行
	SetLogLevel(LogLevelNormal)
	defer SetLogLevel(LogLevelOff)

	logRing.Clear()
	// 轮询接口：不应产生 [API] 行
	for _, p := range []string{"/api/status", "/api/logs?n=200", "/api/history", "/api/encode-history", "/api/rooms"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	joined := strings.Join(logRing.Tail(200), "\n")
	if strings.Contains(joined, "[API]") {
		t.Fatalf("轮询接口不应写审计日志，实际: %s", joined)
	}

	logRing.Clear()
	// 非轮询接口：DELETE /api/history?id=nope → 404，应写 WRN [API]
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/history?id=nope", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	joined = strings.Join(logRing.Tail(200), "\n")
	if !strings.Contains(joined, "WRN [API] DELETE /api/history") || !strings.Contains(joined, "-> 404") {
		t.Fatalf("应记录一条 WRN [API] 404 审计日志，实际: %s", joined)
	}

	logRing.Clear()
	// 正常 POST /api/rooms（合法输入）→ INF [API]
	body, _ := json.Marshal(map[string]string{"input": "https://live.douyin.com/12345678"})
	resp2, err := http.Post(srv.URL+"/api/rooms", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	joined = strings.Join(logRing.Tail(200), "\n")
	if !strings.Contains(joined, "INF [API] POST /api/rooms -> 200") {
		t.Fatalf("应记录一条 INF [API] 200 审计日志，实际: %s", joined)
	}
}

// TestAuditDisabledWhenLogOff 验证日志级别为 off 时审计彻底关闭：
//   - 非轮询接口（POST /api/rooms）不产生任何 [API] 日志；
//   - /api/ui-log 直接回 {"ok":true}，连非法请求体也不报 400（不解析、不记日志）；
//   - 内存缓冲与日志文件都不新增内容。
func TestAuditDisabledWhenLogOff(t *testing.T) {
	dir := withTempLog(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()

	SetLogLevel(LogLevelOff)
	defer SetLogLevel(LogLevelNormal)

	// 非轮询接口：不应产生审计日志（off 下中间件直接放行）
	body, _ := json.Marshal(map[string]string{"input": "https://live.douyin.com/12345678"})
	resp, err := http.Post(srv.URL+"/api/rooms", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/rooms 应 200，实际 %d", resp.StatusCode)
	}

	// /api/ui-log：off 下不解析请求体，非法 JSON 也直接成功
	resp2, err := http.Post(srv.URL+"/api/ui-log", "application/json", strings.NewReader("{bad json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || !strings.Contains(string(b), `"ok":true`) {
		t.Fatalf("off 下 ui-log 应直接回 ok，实际 %d %s", resp2.StatusCode, string(b))
	}

	// 空 action 在 off 下也不应返回 400（不解析）
	resp3, err := http.Post(srv.URL+"/api/ui-log", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Fatalf("off 下空 action 应直接回 200，实际 %d", resp3.StatusCode)
	}

	if lines := logRing.Tail(100); len(lines) != 0 {
		t.Fatalf("off 级别不应产生任何日志，实际: %v", lines)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "liverecassistant.log"))
	if strings.Contains(string(data), "[API]") || strings.Contains(string(data), "[UI]") {
		t.Fatalf("off 下日志文件不应出现 [API]/[UI]: %s", string(data))
	}
}

// TestLogSnapshot 验证状态快照：含 [快照] 前缀、房间信息、内存/磁盘/压制字段。
func TestLogSnapshot(t *testing.T) {
	withTempLog(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddRoom("https://live.douyin.com/12345678"); err != nil {
		t.Fatal(err)
	}
	// 默认配置的 log_level 是 off，这里显式打开日志用于断言快照
	SetLogLevel(LogLevelNormal)
	defer SetLogLevel(LogLevelOff)
	logRing.Clear()
	e.logSnapshot("测试")
	joined := strings.Join(logRing.Tail(50), "\n")
	for _, want := range []string{"[快照] 测试", "uptime=", "rss=", "disk=", "enc=", "12345678:", "未探测"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("快照缺少 %q，实际: %s", want, joined)
		}
	}
}
