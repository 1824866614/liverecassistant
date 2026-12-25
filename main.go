package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed ui/*
var uiFS embed.FS

func main() {
	// 收紧 Go 运行时内存参数（默认 GOGC=50、软上限 160MiB，可由环境变量覆盖）
	initMemoryTuning()
	dataDir := flag.String("data", envOr("LIVERECASSISTANT_DATA", envOr("LIVEDANMU_DATA", "/data")), "数据目录（配置、日志）")
	cfgPath := flag.String("config", "", "配置文件路径，默认 <data>/config/config.yaml")
	port := flag.Int("port", 0, "覆盖监听端口")
	flag.Parse()

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "数据目录无效:", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(absData, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "创建数据目录失败:", err)
		os.Exit(1)
	}
	if err := initLog(filepath.Join(absData, "logs")); err != nil {
		fmt.Fprintln(os.Stderr, "初始化日志失败:", err)
	}
	if *cfgPath == "" {
		*cfgPath = filepath.Join(absData, "config", "config.yaml")
	}
	eng, err := NewEngine(absData, *cfgPath)
	if err != nil {
		logErr("引擎初始化失败: %v", err)
		os.Exit(1)
	}
	if *port > 0 {
		cfg := eng.Config()
		cfg.Server.Port = *port
	}
	// 启动前清理上次遗留的中间文件，并把旧版目录布局迁移到新版
	cleanupStale(eng.Config().Recording.SavePath)
	if n := migrateRecordings(absData, eng.Config().Recording.SavePath); n > 0 {
		logInf("已迁移 %d 个旧版录制目录到新的「原始素材/压制成品」结构", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go eng.Run(ctx)

	ui, err := fs.Sub(uiFS, "ui")
	if err != nil {
		logErr("加载内置界面失败: %v", err)
		os.Exit(1)
	}
	srv := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", eng.Config().Server.Host, eng.Config().Server.Port),
		Handler: newRouter(eng, http.FS(ui)),
	}
	go func() {
		logInf("直播回放弹幕录制助手 Docker版 Web 服务已启动 http://%s", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logErr("HTTP 服务异常: %v", err)
			cancel()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logInf("收到信号 %v，正在优雅退出...", sig)
	case <-ctx.Done():
	}
	eng.Stop()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	// 等待当前录制会话收尾
	waitForSessions(eng, 25*time.Second)
	logDebug("优雅退出完成：HTTP 服务已关闭、录制会话已收尾")
	logInf("直播回放弹幕录制助手 Docker版 已退出")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// cleanupStale 清理上次异常退出遗留的中间文件（.tmp），不动成品与源素材。
func cleanupStale(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".part") {
			_ = os.Remove(path)
		}
		return nil
	})
}

func waitForSessions(e *Engine, max time.Duration) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		active := 0
		for _, r := range e.rooms {
			if r.session != nil {
				r.session.Stop("程序退出")
				active++
			}
		}
		enc := e.encRunning
		e.mu.Unlock()
		if active == 0 && !enc {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func newRouter(e *Engine, ui http.FileSystem) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(ui))
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, e.Status())
	})
	// 界面事件上报：前端把用户点击/确认框结果发到这里，写进 [UI] 日志，
	// 事后按 [UI] 过滤即可还原用户操作过程（每次点击一条，不会刷屏）。
	mux.HandleFunc("/api/ui-log", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, "method not allowed")
			return
		}
		// 日志级别为 off 时直接回 ok：不解析请求体、不格式化、不写盘（前端也会主动停发）。
		if currentLogLevel() == LogLevelOff {
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		var body struct {
			Action string `json:"action"`
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
			writeErr(w, 400, "请求格式错误")
			return
		}
		act := strings.TrimSpace(body.Action)
		if act == "" {
			writeErr(w, 400, "缺少 action")
			return
		}
		if len([]rune(act)) > 120 {
			act = string([]rune(act)[:120])
		}
		det := strings.TrimSpace(body.Detail)
		if len([]rune(det)) > 400 {
			det = string([]rune(det)[:400])
		}
		if det != "" {
			logUI("%s | %s", act, det)
		} else {
			logUI("%s", act)
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, e.Config())
		case http.MethodPost, http.MethodPut:
			var cfg Config
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&cfg); err != nil {
				writeErr(w, 400, "配置格式错误: "+err.Error())
				return
			}
			warnings, err := e.UpdateConfig(&cfg)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			// warnings 列出被自动纠正的字段（如越界的 crf、非法的 preset），前端可据此提示用户
			writeJSON(w, map[string]any{"ok": true, "warnings": warnings})
		default:
			writeErr(w, 405, "method not allowed")
		}
	})
	mux.HandleFunc("/api/rooms", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, e.RoomsStatus())
		case http.MethodPost:
			var body struct {
				Input string `json:"input"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
				writeErr(w, 400, "请求格式错误")
				return
			}
			rc, err := e.AddRoom(body.Input)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			writeJSON(w, rc)
		default:
			writeErr(w, 405, "method not allowed")
		}
	})
	mux.HandleFunc("/api/rooms/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/rooms/")
		parts := strings.Split(rest, "/")
		rid := parts[0]
		if rid == "" {
			writeErr(w, 400, "缺少房间号")
			return
		}
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}
		switch {
		case action == "" && r.Method == http.MethodDelete:
			e.RemoveRoom(rid)
			writeJSON(w, map[string]any{"ok": true})
		case action == "enable" && r.Method == http.MethodPost:
			e.ToggleRoom(rid, true)
			writeJSON(w, map[string]any{"ok": true})
		case action == "disable" && r.Method == http.MethodPost:
			e.ToggleRoom(rid, false)
			writeJSON(w, map[string]any{"ok": true})
		case action == "check" && r.Method == http.MethodGet:
			st, err := e.CheckRoomNow(rid)
			if err != nil && st == nil {
				writeErr(w, 502, err.Error())
				return
			}
			resp := map[string]any{
				"is_live":  st != nil && st.IsLive,
				"room_id":  "",
				"title":    "",
				"nickname": "",
			}
			if st != nil {
				resp["is_live"] = st.IsLive
				resp["room_id"] = st.RoomID
				resp["title"] = st.Title
				resp["nickname"] = st.Nickname
				resp["platform"] = st.Platform
			}
			if err != nil {
				resp["error"] = err.Error()
			}
			writeJSON(w, resp)
		default:
			writeErr(w, 404, "not found")
		}
	})
	mux.HandleFunc("/api/history", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, e.History())
		case http.MethodDelete:
			// 清理失效记录：DELETE /api/history?missing=1（只 stat 一次，删掉原素材已不存在的记录）
			if r.URL.Query().Get("missing") == "1" {
				n := e.PruneMissingHistory()
				writeJSON(w, map[string]any{"ok": true, "pruned": n})
				return
			}
			// 清空全部：DELETE /api/history?all=1
			if r.URL.Query().Get("all") == "1" {
				n := e.ClearHistory()
				writeJSON(w, map[string]any{"ok": true, "cleared": n})
				return
			}
			// 删除单条：DELETE /api/history?id=<historyID>
			id := r.URL.Query().Get("id")
			if id == "" {
				writeErr(w, 400, "缺少 id 参数（或使用 ?all=1 清空全部）")
				return
			}
			if !e.DeleteHistory(id) {
				writeErr(w, 404, "历史记录不存在")
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		default:
			writeErr(w, 405, "method not allowed")
		}
	})
	// 压制历史：GET 列表；DELETE ?id= 删单条；DELETE ?all=1 清空全部（只动列表，不删文件）
	mux.HandleFunc("/api/encode-history", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, e.EncodeHistory())
		case http.MethodDelete:
			// 清理失效记录：DELETE /api/encode-history?missing=1（删掉成品 mp4 已不存在的记录）
			if r.URL.Query().Get("missing") == "1" {
				n := e.PruneMissingEncodeHistory()
				writeJSON(w, map[string]any{"ok": true, "pruned": n})
				return
			}
			// 清空全部：DELETE /api/encode-history?all=1
			if r.URL.Query().Get("all") == "1" {
				n := e.ClearEncodeHistory()
				writeJSON(w, map[string]any{"ok": true, "cleared": n})
				return
			}
			id := r.URL.Query().Get("id")
			if id == "" {
				writeErr(w, 400, "缺少 id 参数（或使用 ?all=1 清空全部）")
				return
			}
			if !e.DeleteEncodeHistory(id) {
				writeErr(w, 404, "压制历史不存在")
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		default:
			writeErr(w, 405, "method not allowed")
		}
	})
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		n := 200
		if v := r.URL.Query().Get("n"); v != "" {
			fmt.Sscanf(v, "%d", &n)
		}
		if n <= 0 || n > 800 {
			n = 200
		}
		writeJSON(w, map[string]any{"lines": logRing.Tail(n), "level": currentLogLevel()})
	})
	// 取消当前压制任务（可同时清空排队中的压制任务）。
	// 只终止 ffmpeg 并删除未写完的成品 mp4，原始素材 .ts 与 .ass 不受影响。
	mux.HandleFunc("/api/encode/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, "只需用 POST 调用")
			return
		}
		clearQueue := r.URL.Query().Get("clear_queue") == "1"
		canceled, cleared := e.CancelEncode(clearQueue)
		writeJSON(w, map[string]any{
			"ok":             true,
			"canceled":       canceled, // 是否取消了正在跑的压制
			"queue_cleared":  cleared,  // 清掉了多少个排队中的任务
		})
	})
	registerDebugRoutes(mux, e)
	return auditMiddleware(mux)
}

// 轮询接口（页面每 3~10 秒自动请求一次），不写审计日志，否则一天会刷出数万行纯噪声。
// 排除后日志里只剩「用户真正触发的接口调用」，一天通常只有几十到几百行。
func isPollingRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/status", "/api/logs", "/api/history", "/api/encode-history", "/api/rooms":
		return true
	}
	return false
}

// statusRecorder 包装 ResponseWriter，记录响应状态码与字节数（用于审计日志与慢请求判定）。
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += n
	return n, err
}

// ReadFrom 委托给底层 ResponseWriter 的 ReadFrom（若实现）或 io.Copy。
// 不实现它的话 http.ServeFile 的 sendfile 零拷贝路径会退化成用户态拷贝，下载大录像文件时多一次拷贝。
func (s *statusRecorder) ReadFrom(r io.Reader) (int64, error) {
	if s.status == 0 {
		s.status = 200
	}
	var n int64
	var err error
	if rf, ok := s.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		n, err = io.Copy(s.ResponseWriter, r)
	}
	s.bytes += int(n)
	return n, err
}

// Flush 透传 http.Flusher（若底层支持），保证流式响应不受包装影响。
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// auditMiddleware 给 /api/* 记录访问日志：
//   - 记方法、路径、状态码、响应字节数、耗时，格式 `[API] POST /api/rooms -> 200 45B 12ms`；
//   - 轮询接口跳过（见 isPollingRequest）；
//   - 耗时超过 2 秒记一条 WRN 慢请求告警；
//   - 状态码 ≥400 记为 WRN，便于按级别过滤；
//   - 日志级别为 off 时直接放行：不包装 ResponseWriter、不计时、不记日志，接近零额外开销。
func auditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if currentLogLevel() == LogLevelOff {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") || isPollingRequest(r) || r.URL.Path == "/api/ui-log" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = 200
		}
		ms := time.Since(start).Milliseconds()
		target := r.URL.Path
		if q := r.URL.RawQuery; q != "" {
			if len(q) > 120 {
				q = q[:120]
			}
			target += "?" + q
		}
		switch {
		case ms >= 2000:
			// 审计行不带代码位置前缀：调用处恒为中间件，定位无价值，只会刷出 func10 这种噪声
			logAudit("WRN", "%s %s -> %d %dB 耗时 %dms（慢）", r.Method, target, status, rec.bytes, ms)
		case status >= 400:
			logAudit("WRN", "%s %s -> %d %dB 耗时 %dms", r.Method, target, status, rec.bytes, ms)
		default:
			logAudit("INF", "%s %s -> %d %dB 耗时 %dms", r.Method, target, status, rec.bytes, ms)
		}
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
}
