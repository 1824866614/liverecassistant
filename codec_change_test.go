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

// TestTSVideoCodecTail 验证从 TS 头部 PMT 读取视频编码（1.2.33 起改读头部）：
//   - 纯 H.264 文件 → "h264"；
//   - 纯 HEVC 文件 → "hevc"；
//   - 头部 h264 + 尾部 hevc 的拼接文件 → 按文件头 PMT 报 "h264" ——
//     这正是 1.2.32「尾部 PMT 巡检」失效的实测结论，也是 1.2.33「合并前按编码分组」
//     必须放在合并之前做、不能看合并后文件的原因。
func TestTSVideoCodecTail(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, codec string, extra []string) string {
		p := filepath.Join(dir, name)
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=20:d=2",
			"-c:v", codec}
		args = append(args, extra...)
		args = append(args, "-f", "mpegts", p)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("生成 %s 失败: %v %s", name, err, out)
		}
		return p
	}
	h264 := mk("h264.ts", "libx264", []string{"-preset", "ultrafast", "-g", "20"})
	hevc := mk("hevc.ts", "libx265", []string{"-preset", "ultrafast", "-x265-params", "log-level=error"})
	if b, _ := os.ReadFile(hevc); len(b) == 0 {
		t.Skip("ffmpeg 没有 libx265，跳过 HEVC 相关断言")
	}
	if c, ok := tsVideoCodecTail(h264, 256*1024); !ok || c != "h264" {
		t.Errorf("h264.ts 应读出 h264，实际 %q ok=%v", c, ok)
	}
	if c, ok := tsVideoCodecTail(hevc, 256*1024); !ok || c != "hevc" {
		t.Errorf("hevc.ts 应读出 hevc，实际 %q ok=%v", c, ok)
	}
	// 头部 h264 + 尾部 hevc 的拼接文件：按文件头 PMT 只能报 h264
	mix := filepath.Join(dir, "mix.ts")
	b1, _ := os.ReadFile(h264)
	b2, _ := os.ReadFile(hevc)
	if err := os.WriteFile(mix, append(b1, b2...), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, ok := tsVideoCodecTail(mix, 256*1024); !ok || c != "h264" {
		t.Errorf("拼接文件按头部 PMT 应读 h264（说明必须在合并前分组），实际 %q ok=%v", c, ok)
	}
	// 不存在 / 太小的文件不 panic
	if _, ok := tsVideoCodecTail(filepath.Join(dir, "nope.ts"), 1024); ok {
		t.Error("不存在的文件不应返回 ok")
	}
	small := filepath.Join(dir, "small.ts")
	_ = os.WriteFile(small, []byte("abc"), 0o644)
	if _, ok := tsVideoCodecTail(small, 1024); ok {
		t.Error("过小文件不应返回 ok")
	}
}

// TestRecordAbortsOnCodecChange 验证：录制中源流编码从 H.264 变成 HEVC，
// 由 1.2.31 的损坏行快速判据在 1 秒内以 reason=corrupt 断段
// （1.2.32 的尾部 PMT 巡检实测永不触发，已在 1.2.33 删除）。
func TestRecordAbortsOnCodecChange(t *testing.T) {
	dir := t.TempDir()
	h264 := filepath.Join(dir, "h264.ts")
	hevc := filepath.Join(dir, "hevc.ts")
	mk := func(dst, vcodec string, extra []string) {
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=20:d=3",
			"-c:v", vcodec}
		args = append(args, extra...)
		args = append(args, "-f", "mpegts", dst)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("生成 %s 失败: %v %s", filepath.Base(dst), err, out)
		}
	}
	mk(h264, "libx264", []string{"-preset", "ultrafast", "-g", "20"})
	mk(hevc, "libx265", []string{"-preset", "ultrafast", "-x265-params", "log-level=error"})
	b1, _ := os.ReadFile(h264)
	b2, _ := os.ReadFile(hevc)
	if len(b2) == 0 {
		t.Skip("ffmpeg 没有 libx265，跳过")
	}

	// 先给 3 秒正常 h264，之后持续给 hevc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write(b1)
		for i := 0; i < 6; i++ { // 持续喂 hevc
			if _, err := w.Write(b2); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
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
		t.Fatalf("源流中途换编码应触发 corrupt 快速判据断段，实际 reason=%s 耗时=%v", reason, el)
	}
	if el > 12*time.Second {
		t.Errorf("应在 12 秒内断段，实际 %v", el)
	}
}

// TestGroupPartsByCodec 验证「合并前按编码分组」：
//   - [h264, h264] → 一组（同编码可拼）
//   - [h264, hevc] → 两组（不能拼进同一个 .ts）
//   - [h264, hevc, h264] → 三组（编码来回切也不能混拼）
//   - 探测失败的分段沿用上一组编码，不因读不到 PMT 就被拆散
func TestGroupPartsByCodec(t *testing.T) {
	dir := t.TempDir()
	mk := func(name, vcodec string, extra []string) string {
		p := filepath.Join(dir, name)
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:r=20:d=2",
			"-c:v", vcodec}
		args = append(args, extra...)
		args = append(args, "-f", "mpegts", p)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("生成 %s 失败: %v %s", name, err, out)
		}
		return p
	}
	h1 := mk("h1.ts", "libx264", []string{"-preset", "ultrafast", "-g", "20"})
	h2 := mk("h2.ts", "libx264", []string{"-preset", "ultrafast", "-g", "20"})
	e1 := mk("e1.ts", "libx265", []string{"-preset", "ultrafast", "-x265-params", "log-level=error"})
	if b, _ := os.ReadFile(e1); len(b) == 0 {
		t.Skip("ffmpeg 没有 libx265，跳过")
	}
	cases := []struct {
		name  string
		parts []string
		want  []int // 每组的段数
	}{
		{"同编码两段合并为一组", []string{h1, h2}, []int{2}},
		{"h264+hevc 必须拆两组", []string{h1, e1}, []int{1, 1}},
		{"编码来回切拆三组", []string{h1, e1, h2}, []int{1, 1, 1}},
		{"单段不拆", []string{h1}, []int{1}},
	}
	for _, c := range cases {
		gs := groupPartsByCodec(c.parts)
		var got []int
		for _, g := range gs {
			got = append(got, len(g))
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: 组数 %v 期望 %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: 每组件数 %v 期望 %v", c.name, got, c.want)
				break
			}
		}
		t.Logf("%s: 分组=%v", c.name, got)
	}
	// 探测失败（不存在的文件）不 panic，视为归入当前组
	gs := groupPartsByCodec([]string{h1, filepath.Join(dir, "nope.ts")})
	if len(gs) != 1 || len(gs[0]) != 2 {
		t.Errorf("探测失败的分段应沿用上一组编码，实际分组=%v", gs)
	}
}
