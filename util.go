package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

const appVersion = "1.2.35"

// 日志级别（对应配置 server.log_level）：
//
//	debug  调试：输出最详细日志（含每次轮询探测结果、探活结果等细节），内存缓冲扩到 4000 行，
//	       用于排查问题；
//	normal 日常：只输出关键事件（开录、录制结束、压制、错误等），内存缓冲 800 行；
//	off    关闭：所有日志函数直接返回，不写文件/不打印/不占内存缓冲，最省性能。
const (
	LogLevelDebug  = "debug"
	LogLevelNormal = "normal"
	LogLevelOff    = "off"
)

// 日志文件按大小轮转：单个文件上限 logMaxBytes，超过后滚动为 liverecassistant.log.1，
// 旧文件依次后移，最多保留 logKeepFiles 个历史文件（总量上限约 6 × 30MB = 180MB）。
// 这样长时间开着 debug 日志也不会无限增长，同时出事前的历史仍可回看。
var (
	logMaxBytes  int64 = 30 << 20 // 单文件上限（变量形式便于测试时调小）
	logKeepFiles       = 5        // 轮转保留的历史文件个数
)

var (
	logMu       sync.Mutex
	logFile     *os.File
	logDir      string
	logFileSize int64
	logRing     = &ringBuffer{max: 800}
	startTZ     = time.Local
	logLevel    atomic.Value // 当前日志级别字符串，默认 normal
)

func init() {
	logLevel.Store(LogLevelNormal)
}

// SetLogLevel 设置全局日志级别；非法值按 normal 处理。
// off 时清空内存缓冲释放内存；debug 时把缓冲扩到 4000 行。
func SetLogLevel(level string) {
	switch level {
	case LogLevelDebug, LogLevelNormal, LogLevelOff:
	default:
		level = LogLevelNormal
	}
	logLevel.Store(level)
	if level == LogLevelDebug {
		logRing.SetMax(4000)
	} else {
		logRing.SetMax(800)
	}
	if level == LogLevelOff {
		logRing.Clear()
	}
}

func currentLogLevel() string {
	if v, ok := logLevel.Load().(string); ok && v != "" {
		return v
	}
	return LogLevelNormal
}

// logEnabled 判断某级别日志当前是否需要输出。
// off：全部关闭；debug：额外允许 DBG；normal：DBG 不输出，其余输出。
func logEnabled(level string) bool {
	lv := currentLogLevel()
	if lv == LogLevelOff {
		return false
	}
	if level == "DBG" {
		return lv == LogLevelDebug
	}
	return true
}

type ringBuffer struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func (r *ringBuffer) Add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, s)
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

func (r *ringBuffer) Tail(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 || n >= len(r.lines) {
		out := make([]string, len(r.lines))
		copy(out, r.lines)
		return out
	}
	out := make([]string, n)
	copy(out, r.lines[len(r.lines)-n:])
	return out
}

// SetMax 调整环形缓冲容量（切日志级别时用），缩容会丢弃最旧的行。
func (r *ringBuffer) SetMax(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 {
		n = 800
	}
	r.max = n
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

// Clear 清空缓冲（切到 off 时释放内存）。
func (r *ringBuffer) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = nil
}

func initLog(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "liverecassistant.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	logMu.Lock()
	defer logMu.Unlock()
	logFile = f
	logDir = dir
	if st, err := f.Stat(); err == nil {
		logFileSize = st.Size()
	} else {
		logFileSize = 0
	}
	return nil
}

// rotateLogLocked 在持有 logMu 时调用：把当前日志滚成 .1，.1→.2…，超出保留数的丢弃。
// 失败时保留原文件继续写，不因轮转失败而丢日志。
func rotateLogLocked() {
	if logFile == nil || logDir == "" {
		return
	}
	cur := filepath.Join(logDir, "liverecassistant.log")
	// 先删掉最旧的
	_ = os.Remove(fmt.Sprintf("%s.%d", cur, logKeepFiles))
	for i := logKeepFiles - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", cur, i), fmt.Sprintf("%s.%d", cur, i+1))
	}
	_ = logFile.Close()
	logFile = nil
	if err := os.Rename(cur, cur+".1"); err != nil {
		// rename 失败（例如 Windows 上文件被占用）：直接重新打开原文件，避免日志完全断掉
		if f, e2 := os.OpenFile(cur, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); e2 == nil {
			logFile = f
			logFileSize = fileSize(cur)
		}
		return
	}
	if f, err := os.OpenFile(cur, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		logFile = f
		logFileSize = 0
	}
}

func logLine(level, msg string) {
	if currentLogLevel() == LogLevelOff {
		return
	}
	line := fmt.Sprintf("%s %s %s", time.Now().Format("2006-01-02 15:04:05"), level, msg)
	logMu.Lock()
	fmt.Println(line)
	if logFile != nil {
		n, _ := logFile.WriteString(line + "\n")
		logFileSize += int64(n)
		if logMaxBytes > 0 && logFileSize >= logMaxBytes {
			rotateLogLocked()
		}
	}
	logMu.Unlock()
	logRing.Add(line)
}

// callerInfo 返回调用者的「文件:行号 函数名」，用于 debug 档定位日志来源代码位置。
// skip 与 runtime.Caller 语义一致：0=callerInfo 自身，1=直接调用它的函数，依此类推。
func callerInfo(skip int) string {
	pc, file, line, ok := runtime.Caller(skip)
	if !ok {
		return ""
	}
	fn := ""
	if f := runtime.FuncForPC(pc); f != nil {
		fn = f.Name()
		if i := strings.LastIndex(fn, "."); i >= 0 {
			fn = fn[i+1:]
		}
	}
	return fmt.Sprintf("%s:%d:%s", filepath.Base(file), line, fn)
}

// debugLoc 在 debug 日志级别下返回调用者位置前缀（如 "douyin.go:562:fetchDouyinRoomReal "），
// 其他级别返回空串（normal 日常日志不附带位置，避免噪音与开销）。
func debugLoc(skip int) string {
	if currentLogLevel() != LogLevelDebug {
		return ""
	}
	// +1：跳过 debugLoc 自身，与调用方传入的 skip（相对 logInf/logDebug 等）保持一致
	if c := callerInfo(skip + 1); c != "" {
		return c + " "
	}
	return ""
}

func logInf(format string, args ...any) {
	if !logEnabled("INF") {
		return
	}
	// debug 档下追加「文件:行号:函数」前缀，便于从日志直接跳到代码位置
	logLine("INF", debugLoc(2)+fmt.Sprintf(format, args...))
}
func logWrn(format string, args ...any) {
	if !logEnabled("WRN") {
		return
	}
	logLine("WRN", debugLoc(2)+fmt.Sprintf(format, args...))
}
func logErr(format string, args ...any) {
	if !logEnabled("ERR") {
		return
	}
	logLine("ERR", debugLoc(2)+fmt.Sprintf(format, args...))
}

// logDebug 仅 debug 级别输出（如轮询探测结果、探活结果等调试细节），自动附带代码位置。
func logDebug(format string, args ...any) {
	if !logEnabled("DBG") {
		return
	}
	logLine("DBG", debugLoc(2)+fmt.Sprintf(format, args...))
}

// logUI 记录界面操作事件（前端点击、确认框结果、提示等），统一以前缀 [UI] 输出到 INF，
// 日常（normal）级别就写入日志文件，便于事后按 [UI] 过滤还原用户操作过程。
// 注意：前端每次点击才上报一条，不存在轮询，不会刷屏。
func logUI(format string, args ...any) {
	if !logEnabled("INF") {
		return
	}
	logLine("INF", "[UI] "+fmt.Sprintf(format, args...))
}

// logAudit 记录接口访问审计（[API] 前缀）。与 logInf/logWrn 不同：
// 不带「文件:行号:函数」前缀（调用处永远是中间件，定位无意义，只会刷出 func10 这种噪声），
// 级别由调用方传入（INF 正常、WRN 4xx/慢请求）。
func logAudit(level, format string, args ...any) {
	if !logEnabled(level) {
		return
	}
	logLine(level, "[API] "+fmt.Sprintf(format, args...))
}

// sanitizeName 把主播名/房间名处理为合法目录与文件名，保留中文、字母、数字、空格、下划线和短横线。
func sanitizeName(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimRight(out, ". ")
	if out == "" {
		out = "直播间"
	}
	if len(out) > 60 {
		r := []rune(out)
		if len(r) > 60 {
			out = string(r[:60])
		}
	}
	return out
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func freeDiskGB(path string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return float64(st.Bavail) * float64(st.Bsize) / (1024 * 1024 * 1024), nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// runCommand 运行命令并返回输出（合并 stdout/stderr），带超时。
func runCommand(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// killProcessGraceful 给 ffmpeg 发送 SIGTERM，等待优雅收尾，超时后强杀。
func killProcessGraceful(pid int, waitCh <-chan error, grace time.Duration) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	select {
	case <-waitCh:
		return
	case <-time.After(grace):
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
	}
}

type lineWriter struct {
	prefix     string
	buf        string
	mu         sync.Mutex
	noise      map[string]int
	noiseSince time.Time
	// onLine 可选：每收到一行非空输出就回调一次（不论日志级别、不受噪声折叠影响），
	// 用于录制时实时统计「码流损坏类」错误条数。
	onLine func(string)
}

// isCodecCorruptLine 判断 ffmpeg 的某行输出是否表示「码流已损坏/编码中途切换」这类
// 不能再继续录下去的严重错误（与 fontselect 这种无害警告区分开）。
//
// 典型场景（2026-12-24 事故）：HLS 拉流中途由 H.264 切到 HEVC，-c copy 照着原来的编码方式写
// TS，ffmpeg 逐包报 PPS id out of range / Invalid NAL unit / Could not find codec parameters，
// 写出来的分段除了开头一两帧全是垃圾数据。
func isCodecCorruptLine(line string) bool {
	switch {
	case strings.Contains(line, "PPS id out of range"):
		return true
	case strings.Contains(line, "Invalid NAL unit"):
		return true
	case strings.Contains(line, "Error parsing NAL unit"):
		return true
	case strings.Contains(line, "Could not find codec parameters"):
		return true
	case strings.Contains(line, "missing picture in access unit"):
		return true
	case strings.Contains(line, "co located POCs unavailable"):
		return true
	case strings.Contains(line, "reference picture missing during reorder"):
		return true
	case strings.Contains(line, "Missing reference picture"):
		return true
	case strings.Contains(line, "mmco: unref short failure"):
		return true
	}
	return false
}

// classifyFFmpegNoise 识别 ffmpeg 的重复刷屏警告：这类行本身不影响结果，
// 但一条含生僻字的弹幕就能刷出上万行 fontselect 警告，会把运行日志面板冲掉。
// 命中时返回归类名，否则返回空串。
func classifyFFmpegNoise(line string) string {
	switch {
	case strings.Contains(line, "fontselect:"):
		return "弹幕缺字字形警告(fontselect)"
	case strings.Contains(line, "Non-monotonous DTS"):
		return "时间戳非单调修正(Non-monotonous DTS)"
	case strings.Contains(line, "Queue input is backward in time"):
		return "音频时间戳回退(Queue input is backward)"
	case strings.Contains(line, "Increasing reorder buffer"):
		return "H264 reorder buffer 提示"
	case strings.HasPrefix(line, "Last message repeated"):
		return "重复消息折叠"
	case isCodecCorruptLine(line):
		return "码流损坏错误(解码失败)"
	}
	return ""
}

func (w *lineWriter) emitLine(line string) {
	if line == "" {
		return
	}
	kind := classifyFFmpegNoise(line)
	if kind == "" {
		w.flushNoiseLocked()
		logLine("FFM", w.prefix+line)
		return
	}
	if w.noise == nil {
		w.noise = map[string]int{}
		w.noiseSince = time.Now()
	}
	w.noise[kind]++
	// 同类首次出现才原样打印，后续交给汇总
	if w.noise[kind] == 1 {
		logLine("FFM", w.prefix+line)
	}
	// 长时间只有噪声行时，也定期输出一次汇总
	if time.Since(w.noiseSince) > 30*time.Second {
		w.flushNoiseLocked()
		w.noiseSince = time.Now()
	}
}

func (w *lineWriter) flushNoiseLocked() {
	if len(w.noise) == 0 {
		return
	}
	for kind, n := range w.noise {
		if n > 1 {
			logLine("FFM", fmt.Sprintf("%s[已折叠 %d 条重复警告: %s]", w.prefix, n, kind))
		}
	}
	w.noise = nil
	w.noiseSince = time.Time{}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	// 日志关闭且没有 onLine 回调时，直接丢弃 ffmpeg 输出，不做行拆分与噪声归类，最省性能。
	// 注意：有 onLine 回调（录制时统计码流损坏）时仍要按行解析——这是功能判断，不是日志。
	if currentLogLevel() == LogLevelOff && w.onLine == nil {
		return len(p), nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf += string(p)
	for {
		i := strings.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(w.buf[:i])
		w.buf = w.buf[i+1:]
		if w.onLine != nil && line != "" {
			w.onLine(line)
		}
		if currentLogLevel() != LogLevelOff {
			w.emitLine(line)
		}
	}
	if len(w.buf) > 8192 {
		w.buf = w.buf[len(w.buf)-1024:]
	}
	return len(p), nil
}

func newScanner(r interface{ Read([]byte) (int, error) }) *bufio.Scanner {
	return bufio.NewScanner(r)
}
