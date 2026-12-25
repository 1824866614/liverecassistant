package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestRecordAbortsOnCorruptStream 验证录制中遇到「码流损坏」时会提前断段：
// 服务端先给一段正常 H.264 TS（让 ffmpeg 认出格式与编码），随后持续喂 HEVC 数据
// （模拟 2026-12-24 事故：源流中途换编码），recordPart 应判 corrupt 并提前退出，
// 而不是照原样录到 maxDur 把垃圾数据写满整个分段。
func TestRecordAbortsOnCorruptStream(t *testing.T) {
	dir := t.TempDir()
	h264 := filepath.Join(dir, "h264.ts")
	hevc := filepath.Join(dir, "hevc.ts")
	mk := func(dst string, vcodec string, extra []string) {
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=20:d=2",
			"-c:v", vcodec}
		args = append(args, extra...)
		args = append(args, "-f", "mpegts", dst)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("生成 %s 失败: %v %s", filepath.Base(dst), err, out)
		}
	}
	mk(h264, "libx264", []string{"-preset", "ultrafast", "-g", "20"})
	mk(hevc, "libx265", []string{"-preset", "ultrafast", "-x265-params", "log-level=error"})
	h264Bytes, _ := os.ReadFile(h264)
	hevcBytes, _ := os.ReadFile(hevc)
	if len(hevcBytes) == 0 {
		t.Fatal("hevc 测试素材生成失败（ffmpeg 可能未编入 libx265）")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write(h264Bytes) // 开头正常 H.264
		deadline := time.Now().Add(25 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := w.Write(hevcBytes); err != nil { // 之后全是 HEVC
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Recording.SavePath = filepath.Join(dataDir, "rec")
	rt := &roomRuntime{cfg: RoomConfig{WebRID: "test", Enabled: true}}
	st := &DouyinState{WebRID: "test", Nickname: "测试主播", IsLive: true, StreamURL: srv.URL + "/s.ts"}
	sess, err := NewRecordingSession(e, rt, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(sess.partsDir, sess.name+"_part01.ts")
	start := time.Now()
	reason := sess.recordPart(srv.URL+"/s.ts", out, 30*time.Second, "", "")
	el := time.Since(start)
	t.Logf("reason=%s elapsed=%v size=%s", reason, el, humanBytes(fileSize(out)))
	if reason != "corrupt" {
		t.Fatalf("码流损坏应提前断段并以 corrupt 结束，实际 reason=%s（耗时 %v）", reason, el)
	}
	// 快速判据：2 秒窗口内 ≥10 条损坏错误即刻断段，实测应在 1 秒内完成
	if el > 3*time.Second {
		t.Errorf("应在 3 秒内断段（快速判据），实际 %v", el)
	}
}
