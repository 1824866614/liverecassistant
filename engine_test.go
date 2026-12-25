package main

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeDanmaku 构造一个不联网的弹幕采集器，持续向 jsonl 写测试弹幕。
func fakeDanmaku(platform, webRID, cookie string, cfg DanmakuConfig, jsonlPath string, start time.Time) (*DanmakuCollector, error) {
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	c := &DanmakuCollector{
		platform:   platform,
		webRID:     webRID,
		cookie:     cookie,
		cfg:        cfg,
		start:      start,
		file:       f,
		w:          bufio.NewWriter(f),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		lastByUser: map[string]time.Time{},
	}
	go func() {
		defer close(c.doneCh)
		i := 0
		texts := []string{"主播好", "666666", "好看", "[比心] 好听", "哈哈哈哈哈哈"}
		tk := time.NewTicker(120 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-tk.C:
				i++
				c.emit("chat", "观众", texts[i%len(texts)])
			}
		}
	}()
	return c, nil
}

func TestEngineRecordFlow(t *testing.T) {
	dir := t.TempDir()
	streamFile := filepath.Join(dir, "fake.ts")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=854x480:r=25:d=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-f", "mpegts", streamFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成流失败: %v %s", err, out)
	}
	var mu sync.Mutex
	live := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(streamFile)
		if err != nil {
			http.Error(w, "", 500)
			return
		}
		defer f.Close()
		buf := make([]byte, 32*1024)
		for {
			mu.Lock()
			isLive := live
			mu.Unlock()
			if !isLive {
				// 模拟下播：断开流，ffmpeg 应自行退出
				return
			}
			n, err := f.Read(buf)
			if n > 0 {
				if _, e := w.Write(buf[:n]); e != nil {
					return
				}
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				// 限速到约 1.5MB/s，模拟真实直播码率，避免测试时瞬间写满磁盘
				time.Sleep(20 * time.Millisecond)
			}
			if err != nil {
				_, _ = f.Seek(0, 0)
			}
		}
	}))
	defer srv.Close()

	// 替换外部依赖：抖音探测与弹幕库
	oldFetch := fetchDouyinRoom
	oldDM := newDanmakuFn
	defer func() {
		fetchDouyinRoom = oldFetch
		newDanmakuFn = oldDM
	}()
	fetchDouyinRoom = func(webRID, cookie string) (*DouyinState, error) {
		mu.Lock()
		isLive := live
		mu.Unlock()
		return &DouyinState{
			Platform: "douyin", Referer: "https://live.douyin.com/",
			WebRID: webRID, RoomID: "8888", Nickname: "引擎测试主播", Title: "引擎测试", IsLive: isLive,
			StreamURL: srv.URL + "/fake.ts", UpdatedAt: time.Now(),
		}, nil
	}
	newDanmakuFn = fakeDanmaku

	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.Config()
	cfg.Recording.SavePath = filepath.Join(dataDir, "rec")
	cfg.Recording.PollInterval = 5
	cfg.Encoding.Enabled = true
	cfg.Encoding.KeepSource = true
	if _, err := e.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// 缩短分段时长，保证 2 秒内触发一次切段
	cfg.Recording.SplitDuration = 3600

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	if err := os.MkdirAll(cfg.Recording.SavePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddRoom("12345678"); err != nil {
		t.Fatal(err)
	}

	// 等待开始录制
	deadline := time.Now().Add(15 * time.Second)
	var sess *RecordingSession
	for time.Now().Before(deadline) {
		e.mu.Lock()
		for _, r := range e.rooms {
			if r.session != nil {
				sess = r.session
			}
		}
		e.mu.Unlock()
		if sess != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if sess == nil {
		t.Fatalf("引擎未开始录制")
	}
	t.Logf("录制已开始 dir=%s", sess.dir)

	// 录 6 秒，然后模拟下播
	time.Sleep(6 * time.Second)
	mu.Lock()
	live = false
	mu.Unlock()
	// 等待会话结束（recordPart 退出 + 结束后入队压制）
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		mu2 := time.Now()
		_ = mu2
		e.mu.Lock()
		r := e.rooms["12345678"]
		active := r != nil && r.session != nil
		e.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 等待压制完成：压制结果写在「压制历史」里（录制历史只记录原素材），
	// 且必须先等状态变 done，否则 mp4 还在写入（moov 未落地）
	encoded := ""
	deadline = time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		hist := e.EncodeHistory()
		done := false
		for _, h := range hist {
			if h.Status == "done" || h.Status == "failed" {
				done = true
			}
		}
		if done {
			m, _ := filepath.Glob(filepath.Join(cfg.Recording.SavePath, "*", "压制成品", "*_encoded.mp4"))
			if len(m) > 0 {
				encoded = m[0]
			}
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if encoded == "" {
		e.mu.Lock()
		st := e.Status()
		e.mu.Unlock()
		t.Fatalf("未生成成品 mp4；状态=%+v", st)
	}
	info, err := ffprobeMedia(encoded)
	if err != nil {
		t.Fatalf("探测成品失败: %v", err)
	}
	t.Logf("成品 %s %dx%d %.1fs %s", filepath.Base(encoded), info.Width, info.Height, info.Duration, humanBytes(fileSize(encoded)))
	if !info.HasVideo || !info.HasAudio {
		t.Fatalf("成品缺少音视频: %+v", info)
	}
	finalDir := filepath.Dir(encoded)
	nickDir := filepath.Dir(finalDir)
	origDir := filepath.Join(nickDir, "原始素材")
	// 原始素材目录应有 .ts 和同名 .ass，且只有一个 .ts
	tsFiles, _ := filepath.Glob(filepath.Join(origDir, "*.ts"))
	assFiles, _ := filepath.Glob(filepath.Join(origDir, "*.ass"))
	if len(tsFiles) != 1 {
		t.Fatalf("原始素材目录期望 1 个 .ts，实际 %v", tsFiles)
	}
	if len(assFiles) != 1 {
		t.Fatalf("原始素材目录期望 1 个 .ass，实际 %v", assFiles)
	}
	// 录像目录内只允许 .ts/.mp4/.ass
	checkRecordingsOnlyMedia(t, cfg.Recording.SavePath)
	// 元数据与弹幕日志应在 sessions 目录
	sessionsRoot := filepath.Join(dataDir, "sessions")
	metas, _ := filepath.Glob(filepath.Join(sessionsRoot, "*", "*", "*", "meta.json"))
	jsonls, _ := filepath.Glob(filepath.Join(sessionsRoot, "*", "*", "*", "danmaku.jsonl"))
	if len(metas) == 0 || len(jsonls) == 0 {
		t.Fatalf("sessions 目录缺少 meta.json 或 danmaku.jsonl: %v %v", metas, jsonls)
	}
	metaDir := filepath.Dir(metas[0])
	m, err := loadMeta(metaDir)
	if err != nil {
		t.Fatalf("读取 meta.json 失败: %v", err)
	}
	t.Logf("meta: duration=%.1fs source=%s encoded=%s danmaku=%d encoder=%s out=%s", m.DurationSec, humanBytes(m.SourceBytes), humanBytes(m.EncodedBytes), m.DanmakuCount, m.EncoderUsed, m.OutputFile)
	if m.DanmakuCount <= 0 {
		t.Fatalf("弹幕条数为 0")
	}
	if err := os.MkdirAll(sessionsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	hist := e.History()
	if len(hist) == 0 {
		t.Fatalf("历史记录为空")
	}
	t.Logf("历史记录: %+v", hist[0])
}
