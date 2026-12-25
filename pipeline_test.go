package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPipeline 用合成视频 + 合成弹幕验证整条后处理链路：
// 新目录布局下：原始素材/<name>.ts + <name>.ass -> 压制成品/<name>_encoded.mp4，
// 元数据与弹幕日志放在 /data/sessions/... 下，录像目录内只出现 .ts/.ass/.mp4。
func TestPipeline(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	saveDir := filepath.Join(dataDir, "recordings")
	metaDir := filepath.Join(dataDir, "sessions", "测试主播", "2026-12-16", "12-00-00")
	origDir := filepath.Join(saveDir, "测试主播", "原始素材")
	finalDir := filepath.Join(saveDir, "测试主播", "压制成品")
	for _, d := range []string{metaDir, origDir, finalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "测试主播_2026-12-16_12-00-00"
	src := filepath.Join(origDir, name+".ts")

	// 1) 合成一段 12 秒带音频的 1280x720 视频
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=1280x720:r=25:d=12",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-f", "mpegts", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败: %v %s", err, out)
	}

	// 2) 合成弹幕 JSONL（放在 sessions 元数据目录）
	events := []DanmakuEvent{}
	texts := []string{"主播好棒", "666666", "关注了", "[比心] 这首歌太好听了", "哈哈哈哈哈哈哈哈", "测试一条比较长的弹幕用来验证自动换行和防重叠逻辑是否正常工作", "前方高能", "真的吗？", "下次一定", "主播加油"}
	for i := 0; i < 60; i++ {
		events = append(events, DanmakuEvent{
			T: float64(i) * 0.18,
			U: "观众" + string(rune('A'+i%10)),
			M: texts[i%len(texts)],
			K: "chat",
		})
	}
	dmFile, err := os.Create(filepath.Join(metaDir, "danmaku.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(dmFile)
	for _, ev := range events {
		_ = enc.Encode(ev)
	}
	dmFile.Close()

	// 3) meta.json
	meta := &SessionMeta{
		Dir:          filepath.Join(saveDir, "测试主播"),
		Name:         name,
		OrigDir:      origDir,
		FinalDir:     finalDir,
		MetaDir:      metaDir,
		WebRID:       "123456",
		Nickname:     "测试主播",
		Title:        "测试直播",
		Start:        time.Now().Format(time.RFC3339),
		End:          time.Now().Add(12 * time.Second).Format(time.RFC3339),
		DurationSec:  12,
		DanmakuCount: int64(len(events)),
		SourceBytes:  fileSize(src),
		SourceFile:   src,
		EncodeStatus: "pending",
	}
	saveMeta(metaDir, meta)

	// 4) 初始化引擎并执行压制
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Encoding.Enabled = true
	cfg.Encoding.KeepSource = true
	cfg.Encoding.EnableTimestamp = true
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := RunEncode(e, &EncodeJob{SessionDir: metaDir, Meta: meta}); err != nil {
		t.Fatalf("RunEncode 失败: %v", err)
	}

	// 5) 断言产物
	assPath := filepath.Join(origDir, name+".ass")
	assData, err := os.ReadFile(assPath)
	if err != nil {
		t.Fatalf("未生成 %s: %v", assPath, err)
	}
	if !strings.Contains(string(assData), "[Script Info]") || !strings.Contains(string(assData), "Dialogue: 0,") {
		t.Fatalf("ASS 内容不符合预期")
	}
	t.Logf("ASS 文件大小: %d 字节", len(assData))

	matches, _ := filepath.Glob(filepath.Join(finalDir, "*_encoded.mp4"))
	if len(matches) != 1 {
		t.Fatalf("未生成成品 mp4，匹配到 %v", matches)
	}
	outInfo, _ := ffprobeMedia(matches[0])
	if !outInfo.HasVideo || !outInfo.HasAudio {
		t.Fatalf("成品缺少音视频流: %+v", outInfo)
	}
	t.Logf("成品: %s %dx%d 时长 %.1fs 大小 %s", filepath.Base(matches[0]), outInfo.Width, outInfo.Height, outInfo.Duration, humanBytes(fileSize(matches[0])))
	// 默认 resolution=original（保持原画）：1280x720 的源应原样输出
	if outInfo.Width != 1280 || outInfo.Height != 720 {
		t.Fatalf("默认 resolution=original 期望保持 1280x720，实际 %dx%d", outInfo.Width, outInfo.Height)
	}
	if !fileExists(src) {
		t.Fatalf("原素材被删除，未保留")
	}
	// 录像目录内只允许 .ts/.mp4/.ass 三种文件
	checkRecordingsOnlyMedia(t, saveDir)

	reloaded, err := loadMeta(metaDir)
	if err != nil || reloaded.EncodedBytes <= 0 || reloaded.OutputFile == "" {
		t.Fatalf("meta.json 未更新: %+v %v", reloaded, err)
	}
	t.Logf("meta: source=%d encoded=%d dm=%d encoder=%s out=%s", reloaded.SourceBytes, reloaded.EncodedBytes, reloaded.DanmakuCount, reloaded.EncoderUsed, reloaded.OutputFile)
}

// checkRecordingsOnlyMedia 校验录像目录内只有 .ts/.mp4/.ass 文件（不含日志/元数据等杂项）。
func checkRecordingsOnlyMedia(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".ts" && ext != ".mp4" && ext != ".ass" {
			t.Errorf("录像目录出现非预期文件: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
