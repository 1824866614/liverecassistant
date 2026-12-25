package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRecordPartsAndMerge 用本地 HTTP 提供的合成 TS 流，验证：
// 分段录制（多次切段）-> 合并为单个 .ts -> 压制到“压制成品”目录 全流程。
func TestRecordPartsAndMerge(t *testing.T) {
	dir := t.TempDir()
	streamFile := filepath.Join(dir, "fake.flv.ts")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=640x360:r=25:d=20",
		"-f", "lavfi", "-i", "sine=frequency=300:duration=20",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-f", "mpegts", streamFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试流失败: %v %s", err, out)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(streamFile)
		if err != nil {
			http.Error(w, "no file", 500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "video/mp2t")
		buf := make([]byte, 32*1024)
		for i := 0; i < 2; i++ {
			for {
				n, err := f.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					break
				}
			}
			_, _ = f.Seek(0, 0)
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
	cfg.Encoding.Enabled = true
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	rt := &roomRuntime{cfg: RoomConfig{WebRID: "test", Enabled: true}}
	st := &DouyinState{WebRID: "test", Nickname: "测试主播", Title: "测试标题", IsLive: true, StreamURL: srv.URL + "/fake.ts"}
	sess, err := NewRecordingSession(e, rt, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// 写入弹幕事件到 sessions 元数据目录
	if err := os.WriteFile(sess.dmFile, []byte("{\"t\":1.0,\"u\":\"观众\",\"m\":\"测试弹幕\",\"k\":\"chat\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 录两个分段（各约 6 秒），验证分段文件写在暂存分段目录、合并后落到原始素材
	p1 := filepath.Join(sess.partsDir, sess.name+"_part01.ts")
	p2 := filepath.Join(sess.partsDir, sess.name+"_part02.ts")
	r1 := sess.recordPart(srv.URL+"/fake.ts", p1, 6*time.Second, "", "")
	t.Logf("part1 reason=%s size=%s", r1, humanBytes(fileSize(p1)))
	if fileSize(p1) <= 0 {
		t.Fatalf("part1 未录制到数据")
	}
	r2 := sess.recordPart(srv.URL+"/fake.ts", p2, 5*time.Second, "", "")
	t.Logf("part2 reason=%s size=%s", r2, humanBytes(fileSize(p2)))
	if fileSize(p2) <= 0 {
		t.Fatalf("part2 未录制到数据")
	}
	sess.parts = []string{p1, p2}

	// 合并分段为单个 <name>.ts
	merged, err := mergeSessionParts(sess.origDir, sess.name, sess.parts)
	if err != nil {
		t.Fatalf("合并失败: %v", err)
	}
	t.Logf("merged=%s size=%s", merged, humanBytes(fileSize(merged)))
	if !strings.HasSuffix(merged, ".ts") {
		t.Fatalf("合并输出不是 .ts: %s", merged)
	}
	// 分段文件应已不存在（录像目录里只留一个 .ts）
	if fileExists(p1) || fileExists(p2) {
		t.Fatalf("分段未清理: %v %v", fileExists(p1), fileExists(p2))
	}

	// 设置 meta 并调用 RunEncode
	meta := sess.meta
	meta.Start = time.Now().Format(time.RFC3339)
	meta.End = time.Now().Add(11 * time.Second).Format(time.RFC3339)
	meta.DurationSec = 11
	meta.SourceFile = merged
	meta.SourceBytes = fileSize(merged)
	saveMeta(sess.metaDir, meta)
	if err := RunEncode(e, &EncodeJob{SessionDir: sess.metaDir, Meta: meta}); err != nil {
		t.Fatalf("RunEncode 失败: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(sess.finalDir, "*_encoded.mp4"))
	if len(matches) != 1 {
		t.Fatalf("未生成成品 mp4: %v", matches)
	}
	info, err := ffprobeMedia(matches[0])
	if err != nil || !info.HasVideo || !info.HasAudio {
		t.Fatalf("成品无效: %+v %v", info, err)
	}
	t.Logf("合并成品: %s %dx%d %.1fs %s", filepath.Base(matches[0]), info.Width, info.Height, info.Duration, humanBytes(fileSize(matches[0])))
	if info.Duration < 8 {
		t.Fatalf("合并后时长异常: %.1fs", info.Duration)
	}
	// 录像目录内只允许 .ts/.mp4/.ass
	checkRecordingsOnlyMedia(t, cfg.Recording.SavePath)
	// 分段已从暂存分段目录清走（合并后只留原始素材里的单个 .ts）
	if left, _ := filepath.Glob(filepath.Join(sess.partsDir, "*.ts")); len(left) != 0 {
		t.Fatalf("暂存分段目录应清空，实际残留 %v", left)
	}
	if filepath.Base(sess.partsDir) != "暂存分段" {
		t.Fatalf("分段目录名应为 暂存分段，实际 %s", filepath.Base(sess.partsDir))
	}
	// ASS 与原始 ts 同目录
	assPath := filepath.Join(sess.origDir, sess.name+".ass")
	if !fileExists(assPath) {
		t.Fatalf("ASS 未与原始 ts 放在同一目录: %s", assPath)
	}
}
