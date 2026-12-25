package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestIsCodecCorruptLine 验证「码流损坏类」错误识别：
// 命中 ffmpeg 的 HEVC/H264 解析/解码错误行；不误伤无害警告。
func TestIsCodecCorruptLine(t *testing.T) {
	corrupt := []string{
		"[NULL @ 0x556f114856c0] PPS id out of range: 4",
		"[hevc @ 0x556f11486c80] PPS id out of range: 4",
		"[hevc @ 0x556f11486c80] Error parsing NAL unit #1.",
		"[NULL @ 0x556f114856c0] Invalid NAL unit 50, skipping.",
		"[NULL @ 0x556f114856c0] missing picture in access unit with size 41700",
		"[hls @ 0x556f1143cac0] Could not find codec parameters for stream 0 (Video: hevc ([36][0][0][0] / 0x0024), none): unspecified size",
		"[h264 @ 0x576065190240] reference picture missing during reorder",
		"[h264 @ 0x576065190240] Missing reference picture, default is 0",
		"[h264 @ 0x576065159500] mmco: unref short failure",
		"[h264 @ 0x576065159500] co located POCs unavailable",
	}
	for _, l := range corrupt {
		if !isCodecCorruptLine(l) {
			t.Errorf("应识别为码流损坏: %q", l)
		}
	}
	harmless := []string{
		"[Parsed_ass_0 @ 0x1] fontselect: failed to find any fallback with glyph 0xB67",
		"[hls @ 0x563e037aaac0] keepalive request failed for 'http://...ts' with error: 'Connection reset by peer' when opening url, retrying with new connection",
		"[aac @ 0x5b268209a540] Queue input is backward in time",
		"[NULL @ 0x1] Non-monotonous DTS in output stream 0:0",
		"Last message repeated 1 times",
		"",
	}
	for _, l := range harmless {
		if isCodecCorruptLine(l) {
			t.Errorf("不应识别为码流损坏: %q", l)
		}
	}
}

// TestClassifyFFmpegNoiseCoversCorrupt 确认损坏类错误会被归入噪声折叠（避免一行一行刷屏）。
func TestClassifyFFmpegNoiseCoversCorrupt(t *testing.T) {
	got := classifyFFmpegNoise("[hevc @ 0x1] PPS id out of range: 4")
	if got == "" {
		t.Fatal("码流损坏错误应被 classifyFFmpegNoise 归类（折叠刷屏）")
	}
	// 无害警告仍按原分类处理，不被抢走
	if k := classifyFFmpegNoise("[Parsed_ass_0 @ 0x1] fontselect: failed to find glyph"); k != "弹幕缺字字形警告(fontselect)" {
		t.Errorf("fontselect 分类被改变: %q", k)
	}
}

// TestProbeSourceIntegrity 验证源时间戳完整性检查：
//   - 时间戳连续的源：0 处空洞；
//   - 时间戳跳 4800 秒（2026-12-24 事故形态）：识别出 1 处、约 4800 秒。
func TestProbeSourceIntegrity(t *testing.T) {
	dir := t.TempDir()
	okTS := filepath.Join(dir, "ok.ts")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=160x120:r=20:d=20",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-f", "mpegts", okTS)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试 ts 失败: %v %s", err, out)
	}
	if gaps, maxGap := probeSourceIntegrity(okTS); gaps != 0 {
		t.Errorf("连续时间戳的源不应有空洞，实际 gaps=%d maxGap=%.1f", gaps, maxGap)
	}

	// 构造「时间戳跳 4800 秒」的源（与事故形态一致）
	p1 := filepath.Join(dir, "p1.ts")
	p2 := filepath.Join(dir, "p2.ts")
	p2off := filepath.Join(dir, "p2off.ts")
	for _, f := range []string{p1, p2} {
		c := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=160x120:r=20:d=10",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-f", "mpegts", f)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("生成分段失败: %v %s", err, out)
		}
	}
	c2 := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", p2, "-c", "copy", "-output_ts_offset", "4800", "-f", "mpegts", p2off)
	if out, err := c2.CombinedOutput(); err != nil {
		t.Fatalf("偏移时间戳失败: %v %s", err, out)
	}
	hole := filepath.Join(dir, "hole.ts")
	b1, _ := os.ReadFile(p1)
	b2, _ := os.ReadFile(p2off)
	if err := os.WriteFile(hole, append(b1, b2...), 0o644); err != nil {
		t.Fatal(err)
	}
	gaps, maxGap := probeSourceIntegrity(hole)
	if gaps == 0 {
		t.Fatal("时间戳跳 4800 秒的源应识别出空洞")
	}
	if maxGap < 4000 {
		t.Errorf("最大空洞应接近 4800 秒，实际 %.1f", maxGap)
	}
	t.Logf("hole source: gaps=%d maxGap=%.1f", gaps, maxGap)
}

// TestEncodeSkipsCorruptTimelineSource 验证：源时间戳有巨大空洞时，压制直接失败并保留原素材，
// 不产出「视频轨比音频轨短一大截」的误导性成品。
func TestEncodeSkipsCorruptTimelineSource(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	root := e.Config().Recording.SavePath
	origDir := filepath.Join(root, "测试主播", "原始素材")
	finalDir := filepath.Join(root, "测试主播", "压制成品")
	metaDir := filepath.Join(dataDir, "sessions", "测试主播", "2026-12-24", "12-00-00")
	for _, d := range []string{origDir, finalDir, metaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 造带 4800 秒空洞的 .ts 作为源素材
	p1 := filepath.Join(dir, "p1.ts")
	p2 := filepath.Join(dir, "p2.ts")
	p2off := filepath.Join(dir, "p2off.ts")
	for _, f := range []string{p1, p2} {
		c := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=160x120:r=20:d=6",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-f", "mpegts", f)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("生成分段失败: %v %s", err, out)
		}
	}
	c2 := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", p2, "-c", "copy", "-output_ts_offset", "4800", "-f", "mpegts", p2off)
	if out, err := c2.CombinedOutput(); err != nil {
		t.Fatalf("偏移时间戳失败: %v %s", err, out)
	}
	src := filepath.Join(origDir, "测试主播_2026-12-24_12-00-00.ts")
	b1, _ := os.ReadFile(p1)
	b2, _ := os.ReadFile(p2off)
	if err := os.WriteFile(src, append(b1, b2...), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := &SessionMeta{
		Dir: filepath.Join(root, "测试主播"), Name: "测试主播_2026-12-24_12-00-00",
		OrigDir: origDir, FinalDir: finalDir, MetaDir: metaDir,
		WebRID: "1", Nickname: "测试主播", Start: time.Now().Format(time.RFC3339),
		DurationSec: 100, SourceFile: src, SourceBytes: fileSize(src), EncodeStatus: "pending",
	}
	err = RunEncode(e, &EncodeJob{SessionDir: metaDir, Meta: meta})
	if err == nil {
		t.Fatal("源时间戳有巨大空洞时应判定压制失败")
	}
	if !strings.Contains(err.Error(), "时间戳不连续") {
		t.Errorf("错误信息应说明时间戳不连续: %v", err)
	}
	// 不应产出成品
	if m, _ := filepath.Glob(filepath.Join(finalDir, "*_encoded.mp4")); len(m) != 0 {
		t.Errorf("不应生成成品 mp4: %v", m)
	}
	// 原素材保留
	if !fileExists(src) {
		t.Error("原素材应保留")
	}
	t.Logf("err=%v", err)
}
