package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestParseFFmpegProgress 验证 -progress 输出的解析（out_time_us / total_size / fps / speed）。
func TestParseFFmpegProgress(t *testing.T) {
	kv := map[string]string{
		"frame":       "1234",
		"fps":         "25.0",
		"out_time_us": "4936000",
		"total_size":  "12345678",
		"speed":       "2.53x",
		"progress":    "continue",
	}
	p := parseFFmpegProgress(kv)
	if p.OutTimeSec != 4.936 {
		t.Errorf("OutTimeSec = %v, want 4.936", p.OutTimeSec)
	}
	if p.TotalSize != 12345678 {
		t.Errorf("TotalSize = %v", p.TotalSize)
	}
	if p.FPS != 25.0 {
		t.Errorf("FPS = %v", p.FPS)
	}
	if p.Speed != "2.53x" {
		t.Errorf("Speed = %q", p.Speed)
	}
	// 老版本只有 out_time=HH:MM:SS.micro
	p2 := parseFFmpegProgress(map[string]string{"out_time": "00:01:02.500000"})
	if p2.OutTimeSec < 62.49 || p2.OutTimeSec > 62.51 {
		t.Errorf("out_time 回退解析错误: %v", p2.OutTimeSec)
	}
	// N/A 不应 producing NaN/负数
	p3 := parseFFmpegProgress(map[string]string{"out_time_us": "N/A", "total_size": "N/A", "fps": "N/A", "speed": "N/A"})
	if p3.OutTimeSec != 0 || p3.TotalSize != 0 || p3.FPS != 0 || p3.Speed != "" {
		t.Errorf("N/A 应被忽略: %+v", p3)
	}
}

// TestFFmpegProgressWriter 验证按行缓冲、一组 kv 到 progress= 时触发回调。
func TestFFmpegProgressWriter(t *testing.T) {
	var got []ffmpegProgress
	w := &ffmpegProgressWriter{on: func(p ffmpegProgress) { got = append(got, p) }}
	// 故意拆成两块写入，模拟分片读取
	_, _ = w.Write([]byte("frame=10\nfps=25.0\nout_time_us=1000000\ntotal_size=1000\nspeed=1.0x\nprog"))
	_, _ = w.Write([]byte("ress=continue\nframe=20\nfps=25.0\nout_time_us=2000000\ntotal_size=2000\nspeed=2.0x\nprogress=end\n"))
	if len(got) != 2 {
		t.Fatalf("期望触发 2 次回调，实际 %d", len(got))
	}
	if got[0].OutTimeSec != 1.0 || got[1].OutTimeSec != 2.0 || got[1].TotalSize != 2000 {
		t.Errorf("解析结果错误: %+v", got)
	}
}

// TestCancelEncode 验证取消压制：ctx 取消后 runEncodeCtx 返回 errEncodeCanceled 并删除未写完的成品。
func TestCancelEncode(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	saveDir := filepath.Join(dataDir, "recordings")
	metaDir := filepath.Join(dataDir, "sessions", "取消测试", "2026-12-18", "10-00-00")
	origDir := filepath.Join(saveDir, "取消测试", "原始素材")
	finalDir := filepath.Join(saveDir, "取消测试", "压制成品")
	for _, d := range []string{metaDir, origDir, finalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "取消测试_2026-12-18_10-00-00"
	src := filepath.Join(origDir, name+".ts")
	// 生成 30 秒 1280x720 视频，用 veryslow 让压制耗时足够长以便中途取消
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=1280x720:r=25:d=30",
		"-c:v", "libx264", "-preset", "ultrafast", "-f", "mpegts", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败: %v %s", err, out)
	}
	meta := &SessionMeta{
		Dir:          filepath.Join(saveDir, "取消测试"),
		Name:         name,
		OrigDir:      origDir,
		FinalDir:     finalDir,
		MetaDir:      metaDir,
		Nickname:     "取消测试",
		Start:        time.Now().Format(time.RFC3339),
		DurationSec:  30,
		SourceBytes:  fileSize(src),
		SourceFile:   src,
		EncodeStatus: "pending",
	}
	saveMeta(metaDir, meta)

	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Encoding.Enabled = true
	cfg.Encoding.Codec = "libx264"
	cfg.Encoding.Preset = "slow"
	cfg.Encoding.Resolution = "original"
	cfg.Encoding.CRF = 18
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	progressSeen := make(chan float64, 1)
	done := make(chan error, 1)
	// 用局部进度副本接 onProg 回调，避免访问 Engine 内部字段造成竞态
	var localProg EncodeProgress
	go func() {
		done <- runEncodeCtx(ctx, e, &EncodeJob{SessionDir: metaDir, Meta: meta}, func(fn func(*EncodeProgress)) {
			fn(&localProg)
			if localProg.Percent > 0 && localProg.Percent < 100 {
				select {
				case progressSeen <- localProg.Percent:
				default:
				}
			}
		})
	}()

	// 等待进度出现（最多 20 秒），然后取消
	select {
	case pct := <-progressSeen:
		t.Logf("取消前已看到进度: %.1f%%", pct)
	case <-time.After(20 * time.Second):
		t.Fatal("20 秒内未收到进度更新（进度解析可能失效）")
	}
	cancel()
	select {
	case err := <-done:
		if err != errEncodeCanceled {
			t.Fatalf("期望 errEncodeCanceled，实际: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("取消后 20 秒内 ffmpeg 未退出（取消机制失效）")
	}
	outPath := filepath.Join(finalDir, name+"_encoded.mp4")
	if fileExists(outPath) {
		t.Errorf("取消后未写完的成品 mp4 应被删除: %s", outPath)
	}
	if !fileExists(src) {
		t.Error("取消后原始素材 .ts 不应被删除")
	}
}

// TestEngineEncodeCancelFlow 走一遍引擎的完整压制队列流程：
// enqueue → encodeWorker 开始 → /api/status 能看到进度 → CancelEncode 取消 → 状态变为 canceled。
func TestEngineEncodeCancelFlow(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	saveDir := filepath.Join(dataDir, "recordings")
	metaDir := filepath.Join(dataDir, "sessions", "流程测试", "2026-12-18", "11-00-00")
	origDir := filepath.Join(saveDir, "流程测试", "原始素材")
	finalDir := filepath.Join(saveDir, "流程测试", "压制成品")
	for _, d := range []string{metaDir, origDir, finalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "流程测试_2026-12-18_11-00-00"
	src := filepath.Join(origDir, name+".ts")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=1280x720:r=25:d=30",
		"-c:v", "libx264", "-preset", "ultrafast", "-f", "mpegts", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败: %v %s", err, out)
	}
	meta := &SessionMeta{
		Dir:          filepath.Join(saveDir, "流程测试"),
		Name:         name,
		OrigDir:      origDir,
		FinalDir:     finalDir,
		MetaDir:      metaDir,
		Nickname:     "流程测试",
		Title:        "测试直播标题",
		Start:        time.Now().Format(time.RFC3339),
		DurationSec:  30,
		SourceBytes:  fileSize(src),
		SourceFile:   src,
		EncodeStatus: "pending",
	}
	saveMeta(metaDir, meta)

	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Encoding.Enabled = true
	cfg.Encoding.Codec = "libx264"
	cfg.Encoding.Preset = "slow"
	cfg.Encoding.Resolution = "original"
	cfg.Encoding.CRF = 18
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)

	e.enqueueEncode(&EncodeJob{SessionDir: metaDir, Meta: meta})

	// 等进度出现且百分比 > 0
	deadline := time.Now().Add(25 * time.Second)
	var snap *EncodeProgress
	for time.Now().Before(deadline) {
		s := e.EncodeSnapshot()
		if s != nil && s.Percent > 0 {
			snap = s
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if snap == nil {
		t.Fatal("25 秒内未看到压制进度（encode_progress 为空或百分比为 0）")
	}
	t.Logf("进度快照: %+v", *snap)
	if snap.Name != "流程测试" || snap.Phase != "encoding" || snap.DurationSec <= 0 {
		t.Errorf("进度字段不符合预期: %+v", *snap)
	}
	st := e.Status()
	if !st.Encoding || st.EncProgress == nil {
		t.Errorf("/api/status 应带 encode_progress: %+v", st.EncProgress)
	}

	canceled, cleared := e.CancelEncode(false)
	if !canceled || cleared != 0 {
		t.Fatalf("CancelEncode 应返回 canceled=true cleared=0，实际 %v %d", canceled, cleared)
	}
	// 等 worker 收尾
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if !e.Status().Encoding {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if e.Status().Encoding {
		t.Fatal("取消后 20 秒内压制未结束")
	}
	m, err := loadMeta(metaDir)
	if err != nil {
		t.Fatal(err)
	}
	if m.EncodeStatus != "canceled" {
		t.Errorf("meta.EncodeStatus = %q, want canceled", m.EncodeStatus)
	}
	if fileExists(filepath.Join(finalDir, name+"_encoded.mp4")) {
		t.Error("取消后未写完的成品应被删除")
	}
	// 压制历史里应有一条 canceled 记录（录制历史不记录压制结果）
	found := false
	for _, h := range e.EncodeHistory() {
		if h.Status == "canceled" {
			found = true
		}
	}
	if !found {
		t.Errorf("压制历史中未找到 canceled 记录: %+v", e.EncodeHistory())
	}
}

// TestBuildEncodeArgsHardwareFixedSize 验证硬件编码参数修复：
//   - 硬件编码时必须带 -reinit_filter 0（防止分辨率中途变化触发滤镜重建失败）；
//   - resolution=original 时也要固定 scale+pad 到探测到的尺寸，再 hwupload。
func TestBuildEncodeArgsHardwareFixedSize(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Encoding.Codec = "auto"
	cfg.Encoding.Resolution = "original"
	hw := &HWInfo{UseVAAPI: true, RenderDev: "/dev/dri/renderD128"}
	info := &ProbeInfo{Width: 1920, Height: 1080}
	args := buildEncodeArgsWithHW(hw, cfg, "in.ts", "dm.ass", "out.mp4", info)
	joined := ""
	for _, a := range args {
		joined += a + " "
	}
	hasArg := func(name, val string) bool {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == name && args[i+1] == val {
				return true
			}
		}
		return false
	}
	if !hasArg("-reinit_filter", "0") {
		t.Errorf("硬件编码参数缺少 -reinit_filter 0: %s", joined)
	}
	foundScale := false
	for _, a := range args {
		if len(a) > 10 && a[:6] == "scale=" {
			foundScale = true
		}
	}
	if !foundScale {
		t.Errorf("硬件编码 resolution=original 也应有固定尺寸 scale 滤镜: %s", joined)
	}
	vfIdx := -1
	for i, a := range args {
		if a == "-vf" {
			vfIdx = i
		}
	}
	if vfIdx < 0 {
		t.Fatalf("缺少 -vf: %s", joined)
	}
	t.Logf("-vf = %s", args[vfIdx+1])

	// 软件编码路径不应加 -reinit_filter 0（软编码对分辨率变化本身能处理）
	sw := buildEncodeArgsWithHW(&HWInfo{}, cfg, "in.ts", "dm.ass", "out.mp4", info)
	for _, a := range sw {
		if a == "-reinit_filter" {
			t.Errorf("软件编码不应带 -reinit_filter: %v", sw)
		}
	}
}
