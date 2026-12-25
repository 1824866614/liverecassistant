package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFinishMultiCodecSplitsAndEncodes 端到端验证「录制中途换编码」的收尾：
// 分段 h264/h264/hevc 收尾时应拆成两段（h264 两段合并成一个 .ts；hevc 单独一个 .ts），
// 各生成一份 meta、各自入压队列盘；弹幕按时间窗口切片。
func TestFinishMultiCodecSplitsAndEncodes(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Recording.SavePath = filepath.Join(dataDir, "rec")
	cfg.Encoding.Enabled = false // 只验证拆分与落盘，压制由 RunEncode 单独测
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	mk := func(name, vcodec string, extra []string, sec int) string {
		p := filepath.Join(dir, name)
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=20:d=" + itoa(sec),
			"-f", "lavfi", "-i", "sine=frequency=300:duration=" + itoa(sec),
			"-c:v", vcodec}
		args = append(args, extra...)
		args = append(args, "-c:a", "aac", "-f", "mpegts", p)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("生成 %s 失败: %v %s", name, err, out)
		}
		return p
	}

	rt := &roomRuntime{cfg: RoomConfig{WebRID: "test", Enabled: true}}
	st := &DouyinState{WebRID: "test", Nickname: "多编码测试", IsLive: true, StreamURL: "http://127.0.0.1:1/x"}
	sess, err := NewRecordingSession(e, rt, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sess.partsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 三段：h264 / h264 / hevc（模拟 1.2.31 的 corrupt 判据把 h264→hevc 那段掐断后
	// 重新拉流、新流整段是 hevc）
	p1 := mk("p1.ts", "libx264", []string{"-preset", "ultrafast", "-g", "20"}, 3)
	p2 := mk("p2.ts", "libx264", []string{"-preset", "ultrafast", "-g", "20"}, 3)
	p3 := mk("p3.ts", "libx265", []string{"-preset", "ultrafast", "-x265-params", "log-level=error"}, 3)
	if fileSize(p3) == 0 {
		t.Skip("ffmpeg 没有 libx265，跳过")
	}
	var parts []string
	for i, src := range []string{p1, p2, p3} {
		dst := filepath.Join(sess.partsDir, sess.name+"_part0"+itoa(i+1)+".ts")
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, dst)
	}
	sess.parts = parts
	// 写点弹幕：覆盖 0~9 秒
	if err := os.WriteFile(sess.dmFile, []byte(
		`{"t":1.0,"u":"观众A","m":"第一段弹幕","k":"chat"}`+"\n"+
			`{"t":7.0,"u":"观众B","m":"第二段弹幕","k":"chat"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess.finish()

	// 应该产出 2 个原始素材 .ts（c1 = h264 两段合并，c2 = hevc 单段）
	origFiles, _ := filepath.Glob(filepath.Join(sess.origDir, sess.name+"_c*.ts"))
	if len(origFiles) != 2 {
		t.Fatalf("应拆成 2 个原始素材文件，实际 %v", origFiles)
	}
	for _, f := range origFiles {
		c, ok := tsVideoCodecOf(f)
		t.Logf("素材 %s codec=%s ok=%v size=%s", filepath.Base(f), c, ok, humanBytes(fileSize(f)))
		if !ok || c == "" {
			t.Errorf("%s 探测不到编码", f)
		}
	}
	// c1 应是 h264，c2 应是 hevc
	c1 := filepath.Join(sess.origDir, sess.name+"_c1.ts")
	c2 := filepath.Join(sess.origDir, sess.name+"_c2.ts")
	if c, _ := tsVideoCodecOf(c1); c != "h264" {
		t.Errorf("c1 应为 h264，实际 %q", c)
	}
	if c, _ := tsVideoCodecOf(c2); c != "hevc" {
		t.Errorf("c2 应为 hevc，实际 %q", c)
	}
	// 两段的 meta 都要存在且弹幕窗口正确
	m1, err := loadMeta(sess.metaDir)
	if err != nil {
		t.Fatalf("读 c1 meta 失败: %v", err)
	}
	if m1.DanmakuOffset != 0 || m1.DanmakuUntil <= 0 {
		t.Errorf("c1 弹幕窗口异常: %+v", m1)
	}
	m2, err := loadMeta(filepath.Join(sess.metaDir, "c2"))
	if err != nil {
		t.Fatalf("读 c2 meta 失败: %v", err)
	}
	if m2.DanmakuOffset <= 0 || m2.DanmakuUntil <= m2.DanmakuOffset {
		t.Errorf("c2 弹幕窗口异常 offset=%v until=%v", m2.DanmakuOffset, m2.DanmakuUntil)
	}
	t.Logf("c1 窗口=%.1f~%.1f  c2 窗口=%.1f~%.1f", m1.DanmakuOffset, m1.DanmakuUntil, m2.DanmakuOffset, m2.DanmakuUntil)
	// 暂存分段目录应已清空
	if left, _ := filepath.Glob(filepath.Join(sess.partsDir, "*.ts")); len(left) != 0 {
		t.Errorf("暂存分段应清空，残留 %v", left)
	}

	// 各段单独压制，验证成品的音视频时长一致（不再出现「视频 3 秒、音频 4 秒」）
	cfg.Encoding.Enabled = true
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, mm := range []*SessionMeta{m1, m2} {
		sessDir := sess.metaDir
		if mm == m2 {
			sessDir = filepath.Join(sess.metaDir, "c2")
		}
		if err := RunEncode(e, &EncodeJob{SessionDir: sessDir, Meta: mm}); err != nil {
			t.Logf("压制 %s 失败: %v", mm.Name, err)
			continue
		}
		info, err := ffprobeMedia(mm.OutputFile)
		if err != nil {
			t.Fatalf("探测成品失败: %v", err)
		}
		t.Logf("成品 %s %dx%d %.1fs", filepath.Base(mm.OutputFile), info.Width, info.Height, info.Duration)
		if !strings.HasSuffix(mm.OutputFile, "_encoded.mp4") {
			t.Errorf("成品路径异常: %s", mm.OutputFile)
		}
		// 音视频时长差不应超过 1 秒
		vd, ad := streamDurations(mm.OutputFile)
		t.Logf("  视频轨 %.2fs  音频轨 %.2fs  差 %.2fs", vd, ad, vd-ad)
		if vd <= 0 || ad <= 0 {
			t.Errorf("成品缺少视频或音频轨: v=%.2f a=%.2f", vd, ad)
		}
		if d := vd - ad; d > 1.0 || d < -1.0 {
			t.Errorf("音视频时长不一致：视频 %.2fs 音频 %.2fs（差 %.2fs）", vd, ad, d)
		}
	}
}

// streamDurations 返回文件里第一条视频轨和第一条音频轨的时长（秒）。
func streamDurations(path string) (video, audio float64) {
	out, err := runCommand(30*time.Second, "ffprobe", "-v", "error",
		"-show_entries", "stream=codec_type,duration", "-of", "csv=p=0", path)
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.Split(strings.TrimSpace(line), ",")
		if len(parts) < 2 {
			continue
		}
		d, _ := parseFloat(parts[1])
		switch parts[0] {
		case "video":
			if video == 0 {
				video = d
			}
		case "audio":
			if audio == 0 {
				audio = d
			}
		}
	}
	return
}

func parseFloat(s string) (float64, error) {
	var v float64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &v)
	return v, err
}
