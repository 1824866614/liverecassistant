package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	mustJSON      = func(v any) []byte { b, _ := json.MarshalIndent(v, "", "  "); return b }
	jsonUnmarshal = json.Unmarshal
	sigTERM       = syscall.SIGTERM
)

// HWInfo 硬件编码探测结果
type HWInfo struct {
	VideoVAAPI bool
	VideoQSV   bool
	RenderDev  string
	UseQSV     bool
	UseVAAPI   bool
	QSVArgs    []string // 探测成功时使用的 -init_hw_device 参数
	VAAPIArgs  []string
	ProbeLog   string
}

func (h *HWInfo) Describe() string {
	switch {
	case h == nil:
		return "软件编码(libx264)"
	case h.UseQSV:
		return "硬件编码(h264_qsv)"
	case h.UseVAAPI:
		return "硬件编码(h264_vaapi)"
	default:
		return "软件编码(libx264)"
	}
}

// DetectHW 检测 Intel 核显硬件编码可用性。
// 极空间 Z4 Pro（N305 / UHD Graphics）透传进容器的设备通常是 /dev/dri/renderD128。
// QSV 依赖 libmfx + iHD(i915) 驱动，VAAPI 依赖 iHD_drv_video.so；镜像里两个驱动都已安装。
// 先用实际编码测试确认可用，再按 QSV → VAAPI 的顺序选用。
func DetectHW(cfg *Config) *HWInfo {
	h := &HWInfo{}
	if cfg != nil && cfg.Encoding.Codec != "" && cfg.Encoding.Codec != "auto" {
		// 用户手动指定了编码器（libx264/hevc）时不强制硬件编码
		return h
	}
	dev := ""
	for _, cand := range []string{"/dev/dri/renderD128", "/dev/dri/renderD129", "/dev/dri/card0"} {
		if _, err := os.Stat(cand); err == nil {
			dev = cand
			break
		}
	}
	if dev == "" {
		h.ProbeLog = "未发现 /dev/dri 设备（容器未透传核显）"
		return h
	}
	h.RenderDev = dev
	var logs []string
	if h.RenderDev != "/dev/dri/card0" {
		if encodersHas("h264_qsv") {
			// 不同 ffmpeg 版本支持的 qsv 设备参数不同：优先尝试显式指定 renderD128，
			// 再回退到默认（由 libmfx/DRM 自行选择）。
			qsvVariants := [][]string{
				{"-init_hw_device", "qsv=hw,child_device=" + h.RenderDev},
				{"-init_hw_device", "qsv=hw:" + h.RenderDev},
				{"-init_hw_device", "qsv=hw"},
			}
			for _, v := range qsvVariants {
				out, ok := testEncoder("h264_qsv", v)
				if ok {
					h.VideoQSV = true
					h.QSVArgs = v
					break
				}
				logs = append(logs, "qsv("+strings.Join(v, " ")+"): "+firstLines(out, 2))
			}
		} else {
			logs = append(logs, "qsv: ffmpeg 无 h264_qsv 编码器")
		}
	}
	if encodersHas("h264_vaapi") {
		vaapiArgs := []string{"-init_hw_device", "vaapi=hw:" + h.RenderDev}
		if out, ok := testEncoder("h264_vaapi", vaapiArgs); ok {
			h.VideoVAAPI = true
			h.VAAPIArgs = vaapiArgs
		} else {
			logs = append(logs, "vaapi("+strings.Join(vaapiArgs, " ")+"): "+firstLines(out, 2))
		}
	} else {
		logs = append(logs, "vaapi: ffmpeg 无 h264_vaapi 编码器")
	}
	if h.VideoQSV {
		h.UseQSV = true
	} else if h.VideoVAAPI {
		h.UseVAAPI = true
	}
	h.ProbeLog = strings.Join(logs, " | ")
	logDebug("[硬件探测] 设备=%s 结果=%s qsv=%v vaapi=%v 日志=%s", h.RenderDev, h.Describe(), h.VideoQSV, h.VideoVAAPI, h.ProbeLog)
	return h
}

func encodersHas(name string) bool {
	out, err := runCommand(10*time.Second, "ffmpeg", "-hide_banner", "-encoders")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for _, f := range fields {
			if f == name {
				return true
			}
		}
	}
	return false
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " | ")
}

func testEncoder(encoder string, hwArgs []string) (string, bool) {
	logDebug("[硬件探测] 测试编码器 %s 参数=%s", encoder, strings.Join(hwArgs, " "))
	args := append([]string{"-hide_banner", "-loglevel", "error"}, hwArgs...)
	if encoder == "h264_qsv" {
		args = append(args, "-f", "lavfi", "-i", "testsrc2=s=320x180:r=5:d=1",
			"-vf", "format=nv12,hwupload=extra_hw_frames=64", "-c:v", "h264_qsv",
			"-global_quality", "23", "-preset", "medium", "-f", "null", "-")
	} else {
		args = append(args, "-f", "lavfi", "-i", "testsrc2=s=320x180:r=5:d=1",
			"-vf", "format=nv12,hwupload", "-c:v", "h264_vaapi",
			"-rc_mode", "CQP", "-qp", "23", "-f", "null", "-")
	}
	out, err := runCommand(25*time.Second, "ffmpeg", args...)
	if err == nil {
		// 部分驱动会在 stderr 报错但仍以 0 退出，检查关键错误
		low := strings.ToLower(out)
		if strings.Contains(low, "failed") || strings.Contains(low, "error") {
			logDebug("[硬件探测] %s 退出码 0 但输出含错误: %s", encoder, firstLines(strings.TrimSpace(out), 3))
			return strings.TrimSpace(out), false
		}
		logDebug("[硬件探测] %s 探测成功", encoder)
		return "", true
	}
	logDebug("[硬件探测] %s 探测失败: %s", encoder, firstLines(strings.TrimSpace(out), 3))
	return strings.TrimSpace(out), false
}

// ProbeInfo 视频基础信息
type ProbeInfo struct {
	Width    int
	Height   int
	Duration float64
	HasAudio bool
	HasVideo bool
	// FrameRate 源视频标称帧率（r_frame_rate 解析为小数，如 29.97、30、60）。
	// 用于「保持原帧率」时在滤镜链最前面插入 fps 滤镜，把补帧做在弹幕渲染之前。
	FrameRate float64
}

func ffprobeMedia(path string) (*ProbeInfo, error) {
	out, err := runCommand(30*time.Second, "ffprobe", "-v", "error", "-show_entries",
		"stream=codec_type,width,height,r_frame_rate,avg_frame_rate:format=duration", "-of", "json", path)
	if err != nil {
		return nil, fmt.Errorf("ffprobe 失败: %v %s", err, strings.TrimSpace(out))
	}
	var parsed struct {
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			RFrameRate   string `json:"r_frame_rate"`
			AvgFrameRate string `json:"avg_frame_rate"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, err
	}
	info := &ProbeInfo{}
	for _, s := range parsed.Streams {
		switch s.CodecType {
		case "video":
			if !info.HasVideo && s.Width > 0 {
				info.HasVideo = true
				info.Width = s.Width
				info.Height = s.Height
				// 优先用 r_frame_rate（标称帧率，直播流通常 30 或 60）；
				// 解析不出来再退回 avg_frame_rate（平均值）。
				if fr := parseFrameRate(s.RFrameRate); fr > 0 {
					info.FrameRate = fr
				} else if fr := parseFrameRate(s.AvgFrameRate); fr > 0 {
					info.FrameRate = fr
				}
			}
		case "audio":
			info.HasAudio = true
		}
	}
	info.Duration, _ = strconv.ParseFloat(parsed.Format.Duration, 64)
	if info.Duration <= 0 {
		info.Duration = 0
	}
	return info, nil
}

// snapFrameRate 把探测到的源帧率吸附到常见档位（24/25/29.97/30/50/59.94/60 ...）。
// 目的：避免 30000/1001=29.97003 这类分数在 fps 滤镜里被写成 29.97（实际差 0.00003）
// 累积成时间轴漂移；同时让常见直播流（30/60）保持整数。
func snapFrameRate(f float64) string {
	if f <= 0 {
		return ""
	}
	candidates := []struct {
		val float64
		str string
	}{
		{23.976, "24000/1001"},
		{24, "24"},
		{25, "25"},
		{29.97, "30000/1001"},
		{30, "30"},
		{48, "48"},
		{50, "50"},
		{59.94, "60000/1001"},
		{60, "60"},
		{120, "120"},
	}
	best := ""
	bestDiff := 1e9
	for _, c := range candidates {
		d := f - c.val
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			bestDiff = d
			best = c.str
		}
	}
	// 与任何常见档位都差得远时，直接用原值（保留两位小数），避免误判成别的档位
	if bestDiff > 1.5 {
		return strconv.FormatFloat(f, 'f', 2, 64)
	}
	return best
}

// probeSourceIntegrity 检查源录像 .ts 的时间戳是否连续，返回大空洞的数量与最大空洞（秒）。
//
// 为什么需要：2026-12-24 那场录像，源 .ts 在 2403s 处时间戳直接跳到 7203s（空洞 4800 秒），
// 而且 2403~7203 之间只有 1 帧视频。ffmpeg 压制时会把空洞压平（CFR），
// 成品视频轨只有约 45 分钟、音频轨却有 2 小时，播放到 45 分钟画面就卡住。
// 这种源不该硬压，应该在压制前就识别出来并给出明确提示。
//
// 判据：相邻视频包之间的 PTS 间隔 > 60 秒视为大空洞（正常直播流的帧间隔最长几秒）。
func probeSourceIntegrity(path string) (bigGaps int, maxGap float64) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time",
		"-of", "csv=p=0", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0
	}
	var first, prev float64
	seen := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(strings.Trim(line, ","))
		if line == "" || line == "N/A" {
			continue
		}
		pts, err := strconv.ParseFloat(line, 64)
		if err != nil {
			continue
		}
		if !seen {
			first, prev = pts, pts
			seen = true
			continue
		}
		if d := pts - prev; d > 60 {
			bigGaps++
			if d > maxGap {
				maxGap = d
			}
		}
		if pts > prev {
			prev = pts
		}
	}
	_ = first
	return bigGaps, maxGap
}

// parseFrameRate 把 ffprobe 的帧率字符串（"30/1"、"30000/1001"、"29.97"）解析为小数。
// 解析失败或非正数返回 0。
func parseFrameRate(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "N/A" {
		return 0
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		num, err1 := strconv.ParseFloat(s[:i], 64)
		den, err2 := strconv.ParseFloat(s[i+1:], 64)
		if err1 != nil || err2 != nil || den == 0 {
			return 0
		}
		if v := num / den; v > 0 && v < 1000 {
			return v
		}
		return 0
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil && v > 0 && v < 1000 {
		return v
	}
	return 0
}

// ===== 压制进度与取消 =====

// errEncodeCanceled 是调用方主动取消（用户在页面点“取消压制”）时的返回值标记。
var errEncodeCanceled = errors.New("压制已取消")

// EncodeProgress 当前压制任务的状态快照，供 Web 页面展示“正在压制什么、到哪了”。
// 每次 /api/status 返回的都是副本；实际写入由 encodeWorker 在锁内更新。
type EncodeProgress struct {
	SessionDir  string  `json:"session_dir"`          // 会话元数据目录（取消/排队的唯一标识）
	Dir         string  `json:"dir"`                  // 录像日期目录（分展示用）
	Name        string  `json:"name"`                 // 主播名
	Title       string  `json:"title,omitempty"`      // 直播标题
	Phase       string  `json:"phase"`                // prepare(准备/生成字幕) | encoding(压制中) | fallback(硬件失败回退软件重试)
	Encoder     string  `json:"encoder,omitempty"`    // 当前生效的编码器描述
	SourceFile  string  `json:"source_file,omitempty"`
	OutputFile  string  `json:"output_file,omitempty"`
	StartedAt   string  `json:"started_at"`           // RFC3339 开始时间
	ElapsedSec  int     `json:"elapsed_sec"`          // 已用秒数（由 Engine.Status 实时计算）
	DurationSec float64 `json:"duration_sec"`         // 源视频总时长（秒）
	OutTimeSec  float64 `json:"out_time_sec"`         // 当前处理到的视频时间点（秒）
	Percent     float64 `json:"percent"`              // 0~100
	FPS         float64 `json:"fps"`
	Speed       string  `json:"speed,omitempty"`      // ffmpeg 报告的编码速度（如 2.53x）
	OutBytes    int64   `json:"out_bytes"`            // 输出文件当前大小
	SourceBytes int64   `json:"source_bytes,omitempty"`
	Queued      int     `json:"queued"`               // 排队等待中的压制任务数
	Cancelable  bool    `json:"cancelable"`           // 是否可取消
}

// ffmpegProgress 是从 ffmpeg -progress 输出里摘出来的关键进度字段。
type ffmpegProgress struct {
	OutTimeSec float64
	TotalSize  int64
	FPS        float64
	Speed      string
}

// parseFFmpegProgress 从 ffmpeg -progress 的 key=value 集合里解析进度。
// ffmpeg 5.x 的输出形如：
//   frame=1234  fps=25.0  out_time_us=4936000  total_size=12345678  speed=2.53x  progress=continue
func parseFFmpegProgress(kv map[string]string) ffmpegProgress {
	var p ffmpegProgress
	if v := kv["out_time_us"]; v != "" && v != "N/A" {
		if us, err := strconv.ParseInt(v, 10, 64); err == nil && us >= 0 {
			p.OutTimeSec = float64(us) / 1e6
		}
	}
	if p.OutTimeSec == 0 {
		// 兜底：老版本 ffmpeg 可能只给 out_time=HH:MM:SS.micro
		if v := kv["out_time"]; v != "" && v != "N/A" {
			p.OutTimeSec = parseProgressHMS(v)
		}
	}
	if v := kv["total_size"]; v != "" && v != "N/A" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			p.TotalSize = n
		}
	}
	if v := kv["fps"]; v != "" && v != "N/A" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			p.FPS = f
		}
	}
	if v := kv["speed"]; v != "" && v != "N/A" {
		p.Speed = strings.TrimSpace(v)
	}
	return p
}

// parseProgressHMS 把 "HH:MM:SS.micro" 解析成秒。
func parseProgressHMS(s string) float64 {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0
	}
	h, e1 := strconv.ParseFloat(parts[0], 64)
	m, e2 := strconv.ParseFloat(parts[1], 64)
	sec, e3 := strconv.ParseFloat(parts[2], 64)
	if e1 != nil || e2 != nil || e3 != nil || h < 0 || m < 0 || sec < 0 {
		return 0
	}
	return h*3600 + m*60 + sec
}

// ffmpegProgressWriter 实现 io.Writer，实时解析 ffmpeg -progress pipe:1 的输出。
// 每读完一组以 progress=continue/end 结尾的键值就触发一次 on 回调。
type ffmpegProgressWriter struct {
	mu  sync.Mutex
	buf string
	kv  map[string]string
	on  func(ffmpegProgress)
}

func (w *ffmpegProgressWriter) Write(p []byte) (int, error) {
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
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if w.kv == nil {
			w.kv = map[string]string{}
		}
		w.kv[k] = strings.TrimSpace(v)
		if k == "progress" {
			if w.on != nil {
				w.on(parseFFmpegProgress(w.kv))
			}
			w.kv = map[string]string{}
		}
	}
	if len(w.buf) > 8192 {
		w.buf = w.buf[len(w.buf)-1024:]
	}
	return len(p), nil
}

// newFFmpegCmd 创建可被 context 取消的 ffmpeg 命令。
// ctx 被取消时先发 SIGTERM 让 ffmpeg 优雅退出，8 秒内不退再强杀（WaitDelay）。
func newFFmpegCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return cmd.Process.Signal(syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 8 * time.Second
	return cmd
}

// runEncodeCtx 执行一次压制任务，支持通过 ctx 取消。
//
// 参数：
//   - ctx: 取消信号。取消后会终止 ffmpeg 并删除未写完的成品文件（原始素材和 .ass 不动）。
//   - onProg: 进度更新回调（可为 nil）。回调在锁内修改传入的 EncodeProgress 副本。
//
// 流程：
//  1) 定位源素材（兼容旧数据目录布局）并 ffprobe 探尺寸/时长；
//  2) 生成 OrigDir/<name>.ass（有弹幕或开了时间戳时）；
//  3) 调硬件编码（如可用）→ 失败自动回退软件编码重试一次；
//  4) 写 meta.json。
//
// 返回 errEncodeCanceled 表示用户取消；其他 error 表示压制失败。
func runEncodeCtx(ctx context.Context, e *Engine, job *EncodeJob, onProg func(func(*EncodeProgress))) error {
	meta := job.Meta
	cfg := e.Config()
	enc := cfg.Encoding
	metaDir := job.SessionDir
	if meta.MetaDir != "" {
		metaDir = meta.MetaDir
	}
	upd := func(fn func(*EncodeProgress)) {
		if onProg != nil {
			onProg(fn)
		}
	}

	sourceFile := meta.SourceFile
	if sourceFile == "" || !fileExists(sourceFile) {
		// 兼容旧数据：会话目录直接存 source.ts / source_partNN.ts
		legacy := filepath.Join(meta.OrigDir, "source.ts")
		if fileExists(legacy) {
			sourceFile = legacy
		} else {
			matches, _ := filepath.Glob(filepath.Join(meta.OrigDir, "source_part*.ts"))
			if len(matches) > 0 {
				sourceFile = matches[0]
			}
		}
	}
	if sourceFile == "" || !fileExists(sourceFile) {
		return errors.New("找不到源素材文件")
	}
	logDebug("[压制] 源素材=%s 大小=%s", sourceFile, humanBytes(fileSize(sourceFile)))
	info, err := ffprobeMedia(sourceFile)
	if err != nil {
		return err
	}
	logDebug("[压制] 探测结果 %dx%d 时长=%.1fs 视频=%v 音频=%v", info.Width, info.Height, info.Duration, info.HasVideo, info.HasAudio)
	if info.Width == 0 || info.Height == 0 {
		return errors.New("无法探测视频尺寸")
	}
	// 压制前先检查源录像时间戳是否连续。
	// 源文件有几十秒以上的时间戳空洞时（典型：录制中途源流换编码导致大段丢帧），
	// 强行压制会把空洞压平 → 成品视频轨比音频轨短一大截，播放到中途画面卡死。
	// 这种情况直接判失败并保留原素材，不要产出误导性的成品。
	if bigGaps, maxGap := probeSourceIntegrity(sourceFile); bigGaps > 0 {
		msg := fmt.Sprintf("源录像时间戳不连续（%d 处空洞，最大 %.0f 秒），判定录制过程码流异常，已跳过压制并保留原始素材: %s",
			bigGaps, maxGap, filepath.Base(sourceFile))
		logErr("[压制] %s", msg)
		return errors.New(msg)
	}
	// 需要重新探测时把宽高写回，方便下次复用
	meta.SourceFile = sourceFile
	upd(func(p *EncodeProgress) {
		p.SourceFile = sourceFile
		p.SourceBytes = fileSize(sourceFile)
		p.DurationSec = info.Duration
		if p.DurationSec <= 0 {
			p.DurationSec = meta.DurationSec
		}
	})

	// 生成 ASS：与原始 ts 同目录、同名
	assPath := filepath.Join(filepath.Dir(sourceFile), meta.Name+".ass")
	if meta.Name == "" {
		assPath = filepath.Join(meta.OrigDir, "danmaku.ass")
	}
	dmCount := 0
	events, _ := loadDanmakuEvents(filepath.Join(metaDir, "danmaku.jsonl"))
	// 【1.2.33】分段编码拆分后，每个成品只该显示「自己那一段」的弹幕：
	// 按 DanmakuOffset/DanmakuUntil 截取窗口，并把时间轴平移到本段起点。
	if meta.DanmakuOffset > 0 || meta.DanmakuUntil > 0 {
		from, to := meta.DanmakuOffset, meta.DanmakuUntil
		if to <= 0 {
			to = math.MaxFloat64
		}
		kept := events[:0]
		for _, ev := range events {
			if ev.T < from || ev.T >= to {
				continue
			}
			ev.T -= from
			kept = append(kept, ev)
		}
		events = kept
		logDebug("[压制] 弹幕按时间窗口 %.0f~%.0fs 切片后剩 %d 条", from, to, len(events))
	}
	startT, _ := time.Parse(time.RFC3339, meta.Start)
	probeDur := info.Duration
	if probeDur <= 0 {
		probeDur = meta.DurationSec
	}
	needASS := len(events) > 0 || enc.EnableTimestamp
	logDebug("[压制] 弹幕事件=%d 需要ASS=%v 时间戳=%v", len(events), needASS, enc.EnableTimestamp)
	if needASS {
		dmCount, err = BuildASS(events, cfg.Danmaku, info.Width, info.Height, assPath, "直播回放弹幕录制助手 Danmaku", startT, enc.EnableTimestamp, probeDur)
		if err != nil {
			logWrn("生成 ASS 失败: %v", err)
			dmCount = 0
			assPath = ""
		} else {
			logInf("弹幕 ASS 生成完成 共 %d 条: %s", dmCount, assPath)
			meta.ASSFile = assPath
		}
	} else {
		assPath = ""
	}
	// 生成完字幕再看一眼是否已被取消（大弹幕量生成可能需要几秒）
	if ctx.Err() != nil {
		return errEncodeCanceled
	}

	// 输出：压制成品单独目录
	if meta.FinalDir == "" {
		meta.FinalDir = meta.OrigDir
	}
	_ = os.MkdirAll(meta.FinalDir, 0o755)
	outName := meta.Name
	if outName == "" {
		outName = fmt.Sprintf("%s_%s", sanitizeName(meta.Nickname), dirTimestamp(meta.Start))
	}
	outPath := filepath.Join(meta.FinalDir, outName+"_encoded.mp4")
	upd(func(p *EncodeProgress) { p.OutputFile = outPath })

	args := buildEncodeArgs(e, cfg, sourceFile, assPath, outPath, info)
	logInf("执行压制命令: ffmpeg %s", strings.Join(args, " "))
	logDebug("[压制] 输出=%s 编码配置 codec=%s crf=%d preset=%s resolution=%s fps=%d maxkbps=%d",
		outPath, enc.Codec, enc.CRF, enc.Preset, enc.Resolution, enc.FPS, enc.VideoMaxKbps)
	start := time.Now()
	usedHW := e.hw != nil && (e.hw.UseQSV || e.hw.UseVAAPI) && enc.Codec == "auto"
	encDesc := "软件编码(" + enc.Codec + ")"
	if enc.Codec == "auto" || enc.Codec == "" {
		encDesc = "软件编码(libx264)"
	}
	if usedHW {
		encDesc = e.hw.Describe()
	}

	// runOne 运行一次 ffmpeg，并把 -progress pipe:1 的 stdout 实时写进 EncodeProgress
	runOne := func(ffargs []string, phase, encoderDesc string) error {
		upd(func(p *EncodeProgress) {
			p.Phase = phase
			p.Encoder = encoderDesc
			p.OutTimeSec = 0
			p.Percent = 0
			p.FPS = 0
			p.Speed = ""
			p.OutBytes = 0
		})
		// -progress pipe:1 让 ffmpeg 把进度（frame/fps/out_time_us/total_size/speed）按行写到 stdout
		fullArgs := append([]string{"-progress", "pipe:1"}, ffargs...)
		cmd := newFFmpegCmd(ctx, fullArgs...)
		pw := &ffmpegProgressWriter{on: func(fp ffmpegProgress) {
			upd(func(p *EncodeProgress) {
				p.OutTimeSec = fp.OutTimeSec
				p.FPS = fp.FPS
				p.Speed = fp.Speed
				if fp.TotalSize > 0 {
					p.OutBytes = fp.TotalSize
				}
				if p.DurationSec > 0 {
					pct := fp.OutTimeSec / p.DurationSec * 100
					if pct < 0 {
						pct = 0
					}
					if pct > 100 {
						pct = 100
					}
					p.Percent = pct
				}
			})
		}}
		cmd.Stdout = pw
		cmd.Stderr = &lineWriter{prefix: "[ffmpeg-enc] "}
		return cmd.Run()
	}

	err = runOne(args, "encoding", encDesc)
	if ctx.Err() != nil {
		_ = os.Remove(outPath)
		logWrn("压制已被用户取消，已删除未写完的成品: %s", outPath)
		return errEncodeCanceled
	}
	if err != nil {
		// 若硬件编码失败，自动回退软件编码重试一次
		if usedHW {
			logWrn("硬件编码失败，回退软件编码重试: %v", err)
			_ = os.Remove(outPath)
			fallback := buildSoftwareArgs(e, cfg, sourceFile, assPath, outPath, info)
			logInf("执行软件编码命令: ffmpeg %s", strings.Join(fallback, " "))
			if err2 := runOne(fallback, "fallback", "软件编码(libx264)"); err2 != nil {
				if ctx.Err() != nil {
					_ = os.Remove(outPath)
					logWrn("压制已被用户取消，已删除未写完的成品: %s", outPath)
					return errEncodeCanceled
				}
				return fmt.Errorf("压缩失败: 硬件编码 %v；软件编码 %v", err, err2)
			}
			usedHW = false
		} else {
			return fmt.Errorf("压缩失败: %v", err)
		}
	}
	if ctx.Err() != nil {
		_ = os.Remove(outPath)
		logWrn("压制已被用户取消，已删除未写完的成品: %s", outPath)
		return errEncodeCanceled
	}
	if !fileExists(outPath) || fileSize(outPath) <= 0 {
		return fmt.Errorf("FFmpeg 未生成压制成片: %s", outPath)
	}
	logInf("压制完成 %s 用时 %.0fs 大小 %s", filepath.Base(outPath), time.Since(start).Seconds(), humanBytes(fileSize(outPath)))

	meta.EncodedBytes = fileSize(outPath)
	meta.DanmakuCount = int64(maxInt(dmCount, 0))
	if usedHW {
		meta.EncoderUsed = e.hw.Describe()
	} else if enc.Codec == "hevc" || enc.Codec == "h265" || enc.Codec == "libx265" {
		meta.EncoderUsed = "软件编码(libx265)"
	} else {
		meta.EncoderUsed = "软件编码(libx264)"
	}
	meta.EncodeError = ""
	meta.OutputFile = outPath
	meta.SourceBytes = fileSize(sourceFile)
	saveMeta(metaDir, meta)
	return nil
}

// RunEncode 对一个录制会话进行压制（不可取消版本，测试与历史调用方使用）：
//  1) 源素材 = OrigDir/<name>.ts（旧版本数据兼容：原目录下 source.ts / source_partNN.ts）
//  2) 生成 OrigDir/<name>.ass（弹幕字幕，与原始 .ts 放同一目录）
//  3) 烧录弹幕压制生成 FinalDir/<name>_encoded.mp4
//  4) 元数据写入 MetaDir/meta.json
func RunEncode(e *Engine, job *EncodeJob) error {
	return runEncodeCtx(context.Background(), e, job, nil)
}

func dirTimestamp(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return time.Now().Format("2006-01-02_15-04-05")
	}
	return t.Format("2006-01-02_15-04-05")
}

// concatParts 用 ffmpeg concat 无损合并分段（mpegts 用 concat demuxer 最稳）。
func concatParts(parts []string, out string) error {
	listFile := out + ".concat.txt"
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString("file '" + strings.ReplaceAll(p, "'", "'\\''") + "'\n")
	}
	if err := os.WriteFile(listFile, []byte(sb.String()), 0o644); err != nil {
		return err
	}
	defer os.Remove(listFile)
	_, err := runCommand(10*time.Minute, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "concat", "-safe", "0", "-i", listFile, "-c", "copy", "-f", "mpegts", "-y", out)
	if err != nil {
		return fmt.Errorf("合并分段失败: %v", err)
	}
	return nil
}

// buildEncodeArgs 构造压制参数。
// 分辨率策略：
//
//	original  保持原尺寸
//	smart1080 最长边限制到 1920；不足 1920 的横屏向上抬到 1920x1080（竖屏 1080x1920）
//	1080p     强制 1920x1080（竖屏自动转 1080x1920）
//	2160p     最长边 3840
//	720p      最长边 1280
func buildEncodeArgs(e *Engine, cfg *Config, in, assPath, out string, info *ProbeInfo) []string {
	return buildEncodeArgsWithHW(e.hw, cfg, in, assPath, out, info)
}

func buildEncodeArgsWithHW(hw *HWInfo, cfg *Config, in, assPath, out string, info *ProbeInfo) []string {
	enc := cfg.Encoding
	w, h := targetResolution(enc.Resolution, info.Width, info.Height)
	useHardware := enc.Codec == "auto" && hw != nil && (hw.UseQSV || hw.UseVAAPI)
	args := []string{"-hide_banner", "-loglevel", "warning", "-nostats", "-y"}
	// 硬件编码时关闭滤镜图重建：直播分段合并后的 .ts 可能中途切换了清晰度（分辨率变化），
	// 默认行为会在帧尺寸变化时重建滤镜图，hwupload → auto_scale 之间无法转换格式而失败
	// （2026-12-18 NAS 上 02:04 那次压制失败即此原因）。-reinit_filter 0 让滤镜继续按原图处理，
	// 配合下面固定尺寸的 scale+pad，喂给 hwupload 的帧尺寸恒定。
	if useHardware {
		args = append(args, "-reinit_filter", "0")
	}
	args = append(args, "-i", in)
	if useHardware {
		if hw.UseQSV {
			if len(hw.QSVArgs) > 0 {
				args = append(args, hw.QSVArgs...)
			} else {
				args = append(args, "-init_hw_device", "qsv=hw")
			}
			args = append(args, "-filter_hw_device", "hw")
		} else {
			if len(hw.VAAPIArgs) > 0 && hw.VAAPIArgs[0] == "-vaapi_device" {
				args = append(args, hw.VAAPIArgs...)
			} else if len(hw.VAAPIArgs) > 0 {
				args = append(args, hw.VAAPIArgs...)
				args = append(args, "-filter_hw_device", "hw")
			} else {
				args = append(args, "-init_hw_device", "vaapi=hw:"+hw.RenderDev, "-filter_hw_device", "hw")
			}
		}
	}

	// 构造 filter 链（-vf）：scale/pad -> 水印 -> ASS 烧录
	//
	// 关于分辨率中途变化（2026-12-18 修复）：
	// 直播流在录制过程中可能切换清晰度（同一 .ts 内后半段分辨率变了），
	// 硬件编码路径（hwupload → h264_vaapi/qsv）在分辨率变化时会触发滤镜图重建，
	// 报 "Impossible to convert between the formats supported by the filter 'Parsed_hwupload_x'
	// and the filter 'auto_scale_x'" 而中途失败。
	// 解决：硬件编码时始终先 scale+pad 到固定尺寸（resolution=original 也按探测到的第一帧尺寸固定），
	// 保证喂给 hwupload 的帧尺寸恒定，不再触发重建。
	simpleFilters := []string{}
	// 「保持原帧率」（fps=0）时，必须在滤镜链最前面先统一帧率，再做缩放/弹幕渲染。
	//
	// 原因（2026-12-24 实测）：直播流是变帧率的——网络抖动会瞬时丢帧，源时间戳里出现
	// 几十到几百毫秒的空洞。ffmpeg 默认的输出帧率重采样（CFR）发生在滤镜链**之后**，
	// 也就是弹幕已经画好了才补齐帧，补出来的帧是上一帧画面的复制品 → 弹幕「停一下、跳一下」，
	// 肉眼看就是滚动卡顿。把 fps 滤镜放到链首（弹幕渲染之前）后，补帧发生在渲染前，
	// 每一帧弹幕的位置都由时间戳重新计算，滚动就连续了。
	// 严格按源标称帧率取整到常见档位（避免 30000/1001 这种分数带来的取整误差），
	// 并加 round=near 让被丢弃帧的时刻取最近帧，避免时间轴整体前移。
	if enc.FPS <= 0 && info.FrameRate > 0 {
		ff := snapFrameRate(info.FrameRate)
		simpleFilters = append(simpleFilters, fmt.Sprintf("fps=%s:round=near", ff))
	}
	if enc.Resolution == "original" && useHardware && info.Width > 0 && info.Height > 0 {
		w, h = info.Width, info.Height
	}
	if w > 0 && h > 0 && (w != info.Width || h != info.Height || useHardware) {
		simpleFilters = append(simpleFilters, fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", w, h))
		simpleFilters = append(simpleFilters, fmt.Sprintf("pad=%d:%d:(ow-iw)/2:(oh-ih)/2", w, h))
	}
	if enc.Watermark != "" {
		simpleFilters = append(simpleFilters, fmt.Sprintf("drawtext=text='%s':font='%s':fontsize=28:%s:fontcolor=white@0.7:shadowcolor=black:shadowx=1:shadowy=1",
			escapeDrawText(enc.Watermark), enc.Font, watermarkPos(enc.WatermarkPos)))
	}
	if assPath != "" {
		simpleFilters = append(simpleFilters, "ass=filename="+escapeFilterPath(assPath))
	}
	vf := strings.Join(simpleFilters, ",")

	// 动态码率档位（1.2.35 起）：
	//   quality_level=auto（默认）→ 保持原来的「恒质」模式（CRF / global_quality / CQP）；
	//   quality_level=low~max 五档 → 用 VBR 目标码率，画面简单时自动降到很低、复杂时最多到上限，
	//   文件大小可预期（之前 CQP 恒定质量在静止画面也会把码率顶到十几 Mbps，2 小时录出 15GB）。
	vbrTarget, vbrMax := 0, 0
	if lvl := enc.QualityLevel; lvl != "" && lvl != "auto" {
		if t, m, ok := qualityBitrate(lvl, w, h); ok {
			vbrTarget, vbrMax = t, m
		}
	}
	if useHardware {
		// 软滤镜处理完（CPU 帧），上传硬件帧后由核显编码
		if hw.UseQSV {
			if vf != "" {
				args = append(args, "-vf", vf+",format=nv12,hwupload=extra_hw_frames=64")
			} else {
				args = append(args, "-vf", "format=nv12,hwupload=extra_hw_frames=64")
			}
			args = append(args, "-c:v", "h264_qsv")
			if vbrTarget > 0 {
				// QSV 的动态码率：给目标码率 + 上限，走 VBR；
				// 此时不同时传 -global_quality（那是恒质模式，会跟码率上限打架）。
				args = append(args, "-b:v", strconv.Itoa(vbrTarget)+"k")
			} else {
				args = append(args, "-global_quality", strconv.Itoa(crfToQSV(enc.CRF)))
			}
			args = append(args, "-preset", presetToQSV(enc.Preset))
		} else {
			if vf != "" {
				args = append(args, "-vf", vf+",format=nv12,hwupload")
			} else {
				args = append(args, "-vf", "format=nv12,hwupload")
			}
			args = append(args, "-c:v", "h264_vaapi")
			if vbrTarget > 0 {
				args = append(args, "-rc_mode", "VBR", "-b:v", strconv.Itoa(vbrTarget)+"k")
			} else {
				// ffmpeg 5.x 的 h264_vaapi 没有 -crf；用恒定 QP 模式（CQP），数值越小越清晰（1-51）
				args = append(args, "-rc_mode", "CQP", "-qp", strconv.Itoa(crfToVAAPI(enc.CRF)))
			}
		}
	} else {
		args = append(args, softwareEncoder(enc.Codec)...)
		if vf != "" {
			args = append(args, "-vf", vf)
		}
		if vbrTarget > 0 {
			args = append(args, "-b:v", strconv.Itoa(vbrTarget)+"k", "-preset", enc.Preset, "-pix_fmt", "yuv420p")
		} else {
			args = append(args, "-crf", strconv.Itoa(enc.CRF), "-preset", enc.Preset, "-pix_fmt", "yuv420p")
		}
	}
	// 码率上限：动态码率用档位自带的 maxkbps；否则回落到配置的 video_max_kbps。
	if vbrMax > 0 {
		args = append(args, "-maxrate", strconv.Itoa(vbrMax)+"k", "-bufsize", strconv.Itoa(vbrMax*2)+"k")
	} else if enc.VideoMaxKbps > 0 {
		kbps := strconv.Itoa(enc.VideoMaxKbps)
		args = append(args, "-maxrate", kbps+"k", "-bufsize", strconv.Itoa(enc.VideoMaxKbps*2)+"k")
	}
	if enc.FPS > 0 {
		args = append(args, "-r", strconv.Itoa(enc.FPS))
	}
	args = append(args, "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", out)
	return args
}

func buildSoftwareArgs(e *Engine, cfg *Config, in, assPath, out string, info *ProbeInfo) []string {
	cp := *cfg
	cp.Encoding.Codec = "libx264"
	return buildEncodeArgsWithHW(&HWInfo{}, &cp, in, assPath, out, info)
}

func softwareEncoder(codec string) []string {
	switch codec {
	case "hevc", "h265", "libx265":
		return []string{"-c:v", "libx265", "-tag:v", "hvc1"}
	case "libx264", "h264", "":
		return []string{"-c:v", "libx264"}
	default:
		return []string{"-c:v", "libx264"}
	}
}

// qualityBitrate 返回给定画质档位在 w×h 下的「目标码率 + 码率上限」（单位 kbps）。
// 档位按 1080p 基准设计，再按像素面积对 1080p 的比值线性缩放（小分辨率不浪费码率）。
//
// 基准（1920×1080，60fps 直播录制场景）：
//
//	standard  2000k  (2 Mbps)   —— 体积最小，细节一般，适合长时间挂着录
//	hd        4000k  (4 Mbps)   —— 接近原画体积
//	fullhd    8000k  (8 Mbps)   —— 画面细节好，约占 1 小时 3.6GB
//	original 16000k (16 Mbps)   —— 最清晰，接近源的原始码率
//
// 上限统一取目标的 1.5 倍（给复杂画面留余量，同时防止码率失控）。
func qualityBitrate(level string, w, h int) (target, maxKbps int, ok bool) {
	base := map[string]int{
		"standard": 2000,
		"hd":       4000,
		"fullhd":   8000,
		"original": 16000,
	}
	b, found := base[level]
	if !found {
		return 0, 0, false
	}
	// 按像素面积相对 1080p（1920×1080 = 2073600）缩放；分辨率未知按 1080p 算。
	scale := 1.0
	if w > 0 && h > 0 {
		scale = float64(w*h) / float64(1920*1080)
	}
	t := int(float64(b) * scale)
	if t < 300 {
		t = 300 // 极低分辨率的兜底下限，避免码率算到 0
	}
	return t, t * 3 / 2, true
}

// crfToQSV 把 x264 的 CRF(0-51) 映射到 QSV 的 global_quality（数值越小越清晰，约 1-51）。
func crfToQSV(crf int) int {
	if crf <= 0 {
		crf = 23
	}
	q := crf
	if q < 10 {
		q = 10
	}
	if q > 45 {
		q = 45
	}
	return q
}

// crfToVAAPI 把 x264 的 CRF(0-51) 映射到 VAAPI ICQ 的质量值（越小越清晰，约 1-51）。
func crfToVAAPI(crf int) int {
	if crf <= 0 {
		crf = 23
	}
	q := crf
	if q < 10 {
		q = 10
	}
	if q > 51 {
		q = 51
	}
	return q
}

func presetToQSV(preset string) string {
	switch preset {
	case "veryfast", "superfast", "ultrafast":
		return "veryfast"
	case "faster":
		return "faster"
	case "medium", "fast":
		return "medium"
	case "slow":
		return "slow"
	case "slower", "veryslow":
		return "veryslow"
	default:
		return "medium"
	}
}

func watermarkPos(pos string) string {
	switch pos {
	case "top_left":
		return "x=20:y=20"
	case "top_right":
		return "x=w-tw-20:y=20"
	case "bottom_left":
		return "x=20:y=h-th-20"
	case "bottom_right":
		return "x=w-tw-20:y=h-th-20"
	default:
		return "x=20:y=20"
	}
}

func escapeDrawText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `:`, `\:`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	return s
}

func escapeFilterPath(p string) string {
	p = strings.ReplaceAll(p, `\`, `/`)
	p = strings.ReplaceAll(p, `:`, `\:`)
	p = strings.ReplaceAll(p, `'`, `\'`)
	return p
}

func targetResolution(mode string, srcW, srcH int) (int, int) {
	portrait := srcH > srcW
	switch mode {
	case "", "original":
		return srcW, srcH
	case "smart1080":
		if portrait {
			return 1080, 1920
		}
		return 1920, 1080
	case "1080p":
		if portrait {
			return 1080, 1920
		}
		return 1920, 1080
	case "2160p", "4k":
		if portrait {
			return 2160, 3840
		}
		return 3840, 2160
	case "720p":
		if portrait {
			return 720, 1280
		}
		return 1280, 720
	default:
		return srcW, srcH
	}
}
