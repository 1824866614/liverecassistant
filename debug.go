package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// 调试类接口：只监听在同一个 18080 HTTP 端口上，方便通过局域网 HTTP 直接排查。
// 仅做只读诊断 + 受限的运行时更新/重启，不提供任意命令执行。

type DebugInfo struct {
	Version      string   `json:"version"`
	GoVersion    string   `json:"go_version"`
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	PID          int      `json:"pid"`
	Executable   string   `json:"executable"`
	DataDir      string   `json:"data_dir"`
	LogLevel     string   `json:"log_level"`
	SavePath     string   `json:"save_path"`
	Ffmpeg       string   `json:"ffmpeg_version"`
	Ffprobe      string   `json:"ffprobe_version"`
	Fonts        []string `json:"fonts"`
	FontCount    int      `json:"font_count"`
	DriPresent   bool     `json:"dri_present"`
	DriFiles     []string `json:"dri_files"`
	HW           string   `json:"hw"`
	HWDetail     map[string]bool `json:"hw_detail"`
	HWProbeLog   string   `json:"hw_probe_log,omitempty"`
	HWRenderDev  string   `json:"hw_render_dev,omitempty"`
	DiskFreeGB   float64  `json:"disk_free_gb"`
	UptimeSec    int      `json:"uptime_sec"`
	RoomsCount   int      `json:"rooms_count"`
	ActiveRecs   int      `json:"active_recordings"`
	EncodeQueue  int      `json:"encode_queue"`
	Encoding     bool     `json:"encoding"`
	Memory       MemoryInfo `json:"memory"`
	Time         string   `json:"time"`
	Timezone     string   `json:"timezone"`
	TimezoneOff  string   `json:"timezone_offset"`
}

func (e *Engine) buildDebugInfo() DebugInfo {
	info := DebugInfo{
		Version:    appVersion,
		GoVersion:  runtime.Version(),
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		PID:        os.Getpid(),
		DataDir:    e.dataDir,
		LogLevel:   currentLogLevel(),
		SavePath:   e.Config().Recording.SavePath,
		Time:       time.Now().Format(time.RFC3339),
		Timezone:   time.Local.String(),
		UptimeSec:  int(time.Since(e.startedAt).Seconds()),
		EncodeQueue: len(e.encQueue),
	}
	if exe, err := os.Executable(); err == nil {
		info.Executable = exe
	}
	if out, err := runCommand(8*time.Second, "ffmpeg", "-version"); err == nil {
		if idx := strings.IndexByte(out, '\n'); idx > 0 {
			out = out[:idx]
		}
		info.Ffmpeg = strings.TrimSpace(out)
	} else {
		info.Ffmpeg = "ERR: " + err.Error()
	}
	if out, err := runCommand(8*time.Second, "ffprobe", "-version"); err == nil {
		if idx := strings.IndexByte(out, '\n'); idx > 0 {
			out = out[:idx]
		}
		info.Ffprobe = strings.TrimSpace(out)
	} else {
		info.Ffprobe = "ERR: " + err.Error()
	}
	if out, err := runCommand(8*time.Second, "fc-list", ":lang=zh", "family"); err == nil {
		seen := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			family := strings.TrimSpace(strings.Split(line, ",")[0])
			if family != "" && !seen[family] {
				seen[family] = true
				info.Fonts = append(info.Fonts, family)
			}
		}
		sort.Strings(info.Fonts)
		info.FontCount = len(info.Fonts)
	}
	if entries, err := os.ReadDir("/dev/dri"); err == nil {
		info.DriPresent = true
		for _, en := range entries {
			info.DriFiles = append(info.DriFiles, en.Name())
		}
	}
	if e.hw != nil {
		info.HW = e.hw.Describe()
		info.HWDetail = map[string]bool{
			"qsv":   e.hw.VideoQSV,
			"vaapi": e.hw.VideoVAAPI,
			"use_qsv":   e.hw.UseQSV,
			"use_vaapi": e.hw.UseVAAPI,
		}
		info.HWProbeLog = e.hw.ProbeLog
		info.HWRenderDev = e.hw.RenderDev
	}
	if free, err := freeDiskGB(e.Config().Recording.SavePath); err == nil {
		info.DiskFreeGB = free
	}
	e.mu.Lock()
	info.RoomsCount = len(e.rooms)
	info.Encoding = e.encRunning
	for _, r := range e.rooms {
		if r.session != nil {
			info.ActiveRecs++
		}
	}
	e.mu.Unlock()
	if name, offset := time.Now().Zone(); true {
		info.TimezoneOff = fmt.Sprintf("%s %+ds", name, offset)
	}
	info.Memory = readMemoryInfo()
	return info
}

// DebugRoomResult 对某个直播间做一次实时探测（不落库、不启动录制），用于排查拉流问题。
type DebugRoomResult struct {
	Platform   string   `json:"platform"`
	WebRID     string   `json:"web_rid"`
	IsLive     bool     `json:"is_live"`
	RoomID     string   `json:"room_id"`
	Nickname   string   `json:"nickname"`
	Title      string   `json:"title"`
	FlvURL     string   `json:"flv_url"`
	HLSURL     string   `json:"hls_url"`
	StreamURL  string   `json:"stream_url"`
	QualityKey []string `json:"quality_keys"`
	Error      string   `json:"error,omitempty"`
	ElapsedMS  int64    `json:"elapsed_ms"`
	FlvProbe   string   `json:"flv_probe,omitempty"`
	HlsProbe   string   `json:"hls_probe,omitempty"`
}

func (e *Engine) debugRoom(webRID string, probe bool) DebugRoomResult {
	start := time.Now()
	cfg := e.Config()
	platform, rid := ParseRoomInput(webRID)
	if i := strings.Index(webRID, ":"); i > 0 {
		platform = webRID[:i]
		rid = webRID[i+1:]
	}
	if rid == "" {
		rid = webRID
	}
	st, err := fetchRoomState(platform, rid, cfg.platformCookie(platform))
	res := DebugRoomResult{WebRID: rid, Platform: platform}
	if st != nil {
		res.IsLive = st.IsLive
		res.RoomID = st.RoomID
		res.Nickname = st.Nickname
		res.Title = st.Title
		res.FlvURL = st.FlvURL
		res.HLSURL = st.HLSURL
		res.StreamURL = st.StreamURL
		res.QualityKey = st.QualityKeys
	}
	if err != nil {
		res.Error = err.Error()
	}
	if probe {
		if res.FlvURL != "" {
			res.FlvProbe = ffprobeSummaryWith(platform, res.FlvURL)
		}
		if res.HLSURL != "" {
			res.HlsProbe = ffprobeSummaryWith(platform, res.HLSURL)
		}
	}
	res.ElapsedMS = time.Since(start).Milliseconds()
	logDebug("[调试探测] room=%s platform=%s live=%v 耗时=%dms err=%v", rid, platform, res.IsLive, res.ElapsedMS, res.Error)
	return res
}

// ffprobeSummary 用 ffprobe 对 URL 做一次约 8 秒的探测并返回可读结果。
func ffprobeSummary(url string) string {
	return ffprobeSummaryWith("douyin", url)
}

func ffprobeSummaryWith(platform, url string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error",
		"-headers", "Referer: "+streamReferer(platform)+"\r\n",
		"-user_agent", streamUA(platform),
		"-rw_timeout", "8000000",
		"-show_entries", "stream=codec_type,codec_name,width,height",
		"-of", "json", url)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	res := strings.TrimSpace(out.String())
	if err != nil {
		if res == "" {
			return "ERR: " + err.Error()
		}
		return "ERR: " + err.Error() + " output=" + res
	}
	return res
}

// RecordingFile 录像目录中的文件信息（供调试列表/下载）。
type RecordingFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Mod  string `json:"modified"`
}

func (e *Engine) listRecordings(limit int) ([]RecordingFile, error) {
	root := e.Config().Recording.SavePath
	if _, err := os.Stat(root); err != nil {
		return nil, err
	}
	var files []RecordingFile
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if limit > 0 && len(files) >= limit {
			return io.EOF
		}
		fi, e2 := d.Info()
		if e2 != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		files = append(files, RecordingFile{
			Path: filepath.ToSlash(rel),
			Size: fi.Size(),
			Mod:  fi.ModTime().Format(time.RFC3339),
		})
		return nil
	})
	if err != nil && err != io.EOF {
		return files, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Mod > files[j].Mod })
	return files, nil
}

// resolveRecordingPath 将相对路径限制在录像根目录之内，防止目录穿越。
func (e *Engine) resolveRecordingPath(rel string) (string, error) {
	root := e.Config().Recording.SavePath
	cleanRoot := filepath.Clean(root)
	full := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(strings.TrimPrefix(rel, "/"))))
	if full != cleanRoot && !strings.HasPrefix(full, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径超出录像目录: %s", rel)
	}
	return full, nil
}

func (e *Engine) tailLogFile(n int) []string {
	path := filepath.Join(e.dataDir, "logs", "liverecassistant.log")
	f, err := os.Open(path)
	if err != nil {
		return logRing.Tail(n)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return logRing.Tail(n)
	}
	const maxBack = 2 << 20 // 只读末尾 2MB
	size := st.Size()
	offset := int64(0)
	if size > maxBack {
		offset = size - maxBack
	}
	_, _ = f.Seek(offset, io.SeekStart)
	data, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// registerDebugRoutes 在 mux 上注册 /api/debug/* 与 /api/system/* 调试接口。
func registerDebugRoutes(mux *http.ServeMux, e *Engine) {
	{
		mux.HandleFunc("/api/debug/info", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, e.buildDebugInfo())
		})
		mux.HandleFunc("/api/debug/room", func(w http.ResponseWriter, r *http.Request) {
			rid := r.URL.Query().Get("rid")
			if rid == "" {
				writeErr(w, 400, "缺少 rid 参数")
				return
			}
			platform, id := ParseRoomInput(rid)
			if id == "" {
				writeErr(w, 400, "无效的直播间标识")
				return
			}
			probe := r.URL.Query().Get("probe") == "1"
			writeJSON(w, e.debugRoom(roomKey(platform, id), probe))
		})
		mux.HandleFunc("/api/debug/recordings", func(w http.ResponseWriter, r *http.Request) {
			limit := 0
			fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit)
			files, err := e.listRecordings(limit)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			writeJSON(w, map[string]any{"root": e.Config().Recording.SavePath, "files": files})
		})
		mux.HandleFunc("/api/debug/file", func(w http.ResponseWriter, r *http.Request) {
			rel := r.URL.Query().Get("path")
			if rel == "" {
				writeErr(w, 400, "缺少 path 参数")
				return
			}
			full, err := e.resolveRecordingPath(rel)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			if st, err := os.Stat(full); err != nil || st.IsDir() {
				writeErr(w, 404, "文件不存在")
				return
			}
			http.ServeFile(w, r, full)
		})
		mux.HandleFunc("/api/debug/logfile", func(w http.ResponseWriter, r *http.Request) {
			n := 500
			fmt.Sscanf(r.URL.Query().Get("n"), "%d", &n)
			if n <= 0 || n > 5000 {
				n = 500
			}
			writeJSON(w, map[string]any{"lines": e.tailLogFile(n)})
		})
		mux.HandleFunc("/api/debug/health", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"ok": true, "version": appVersion, "time": time.Now().Format(time.RFC3339)})
		})
		mux.HandleFunc("/api/system/restart", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				writeErr(w, 405, "method not allowed")
				return
			}
			writeJSON(w, map[string]any{"ok": true, "message": "正在重启"})
			go func() {
				time.Sleep(300 * time.Millisecond)
				restartSelf()
			}()
		})
		mux.HandleFunc("/api/system/update", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				writeErr(w, 405, "method not allowed")
				return
			}
			// 上传新的可执行文件（x86_64 ELF），覆盖当前程序后自重启。
			// 支持两种形式：multipart 的 file 字段，或裸 body（application/octet-stream）。
			err := r.ParseMultipartForm(8 << 20)
			var src io.Reader = r.Body
			if err == nil && r.MultipartForm != nil {
				fhs := r.MultipartForm.File["file"]
				if len(fhs) > 0 {
					f, e2 := fhs[0].Open()
					if e2 != nil {
						writeErr(w, 400, e2.Error())
						return
					}
					defer f.Close()
					src = f
				}
			}
			updateDir := filepath.Join(e.dataDir, "update")
			if mkErr := os.MkdirAll(updateDir, 0o755); mkErr != nil {
				writeErr(w, 500, mkErr.Error())
				return
			}
			tmpPath := filepath.Join(updateDir, "liverecassistant.new")
			tmpFile, createErr := os.Create(tmpPath)
			if createErr != nil {
				writeErr(w, 500, createErr.Error())
				return
			}
			n, copyErr := io.Copy(tmpFile, io.LimitReader(src, 200<<20))
			tmpFile.Close()
			if copyErr != nil {
				writeErr(w, 500, "接收失败: "+copyErr.Error())
				return
			}
			if n < 1<<20 {
				writeErr(w, 400, fmt.Sprintf("文件过小（%d 字节），拒绝更新", n))
				return
			}
			head := make([]byte, 4)
			if f, e2 := os.Open(tmpPath); e2 == nil {
				_, _ = f.Read(head)
				f.Close()
			}
			if !(head[0] == 0x7f && head[1] == 'E' && head[2] == 'L' && head[3] == 'F') {
				writeErr(w, 400, "不是 ELF 可执行文件，拒绝更新")
				return
			}
			_ = os.Chmod(tmpPath, 0o755)
			target := ""
			if exe, e2 := os.Executable(); e2 == nil {
				if e3 := os.Rename(tmpPath, exe); e3 == nil {
					target = exe
				}
			}
			if target == "" {
				// 当前可执行文件不可替换时，写到数据目录并从那里启动
				alt := filepath.Join(e.dataDir, "bin", "liverecassistant")
				_ = os.MkdirAll(filepath.Dir(alt), 0o755)
				if e3 := os.Rename(tmpPath, alt); e3 != nil {
					// 跨挂载点 rename 失败时改为复制
					data, _ := os.ReadFile(tmpPath)
					if e4 := os.WriteFile(alt, data, 0o755); e4 != nil {
						writeErr(w, 500, "写入新版本失败: "+e4.Error())
						return
					}
				}
				target = alt
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "bytes": n, "target": target, "message": "更新完成，正在重启",
			})
			go func() {
				time.Sleep(300 * time.Millisecond)
				reExec(target)
			}()
		})
	}
}

// restartSelf 用当前可执行文件重新加载自己（同一进程空间，保持 PID）。
func restartSelf() {
	exe, err := os.Executable()
	if err != nil {
		_ = syscall.Exec(os.Args[0], os.Args, os.Environ())
		return
	}
	reExec(exe)
}

func reExec(path string) {
	args := os.Args
	args[0] = path
	_ = syscall.Exec(path, args, os.Environ())
	// 如果 Exec 失败，退回退出让容器重启策略拉起
	os.Exit(1)
}
