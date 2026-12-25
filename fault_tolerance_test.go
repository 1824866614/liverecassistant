package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNormalizeConfigWarnings 验证：越界/非法参数被自动纠正，并产生警告列表。
func TestNormalizeConfigWarnings(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Server.Port = 99999
	cfg.Recording.PollInterval = 1
	cfg.Recording.MaxConcurrent = 100
	cfg.Encoding.CRF = 100
	cfg.Encoding.Codec = "h265xxx"
	cfg.Encoding.Preset = "turbo"
	cfg.Encoding.Resolution = "8k"
	cfg.Encoding.WatermarkPos = "center"
	cfg.Recording.VideoFormat = "mkv"
	cfg.Danmaku.FontSize = 5
	cfg.Danmaku.Opacity = 2
	cfg.Encoding.FPS = -1
	cfg.Danmaku.Cooldown = -5
	cfg.Server.LogLevel = "verbose"

	warnings := normalizeConfig(cfg, t.TempDir())
	if len(warnings) == 0 {
		t.Fatal("期望产生警告，但一条都没有")
	}
	t.Logf("产生 %d 条警告:\n  %s", len(warnings), strings.Join(warnings, "\n  "))

	// 断言关键越界值被纠正
	checks := map[string]any{
		"Server.Port":            cfg.Server.Port,
		"Recording.PollInterval": cfg.Recording.PollInterval,
		"Recording.MaxConcurrent": cfg.Recording.MaxConcurrent,
		"Encoding.CRF":           cfg.Encoding.CRF,
		"Encoding.Codec":         cfg.Encoding.Codec,
		"Encoding.Preset":        cfg.Encoding.Preset,
		"Encoding.Resolution":    cfg.Encoding.Resolution,
		"Encoding.WatermarkPos":  cfg.Encoding.WatermarkPos,
		"Recording.VideoFormat":  cfg.Recording.VideoFormat,
		"Danmaku.FontSize":       cfg.Danmaku.FontSize,
		"Danmaku.Opacity":        cfg.Danmaku.Opacity,
		"Encoding.FPS":           cfg.Encoding.FPS,
		"Danmaku.Cooldown":       cfg.Danmaku.Cooldown,
		"Server.LogLevel":        cfg.Server.LogLevel,
	}
	want := map[string]any{
		"Server.Port":            18080,
		"Recording.PollInterval": 5,
		"Recording.MaxConcurrent": 32,
		"Encoding.CRF":           22,
		"Encoding.Codec":         "auto",
		"Encoding.Preset":        "fast",
		"Encoding.Resolution":    "original",
		"Encoding.WatermarkPos":  "top_left",
		"Recording.VideoFormat":  "ts",
		"Danmaku.FontSize":       75,
		"Danmaku.Opacity":        0.7,
		"Encoding.FPS":           0,
		"Danmaku.Cooldown":       0,
		"Server.LogLevel":        "off",
	}
	for name, got := range checks {
		if got != want[name] {
			t.Errorf("%s 未纠正: got %v, want %v", name, got, want[name])
		}
	}
}

// TestNormalizeConfigValid 验证：合法参数不产生警告、不被篡改。
func TestNormalizeConfigValid(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Recording.PollInterval = 30
	cfg.Encoding.CRF = 28
	cfg.Encoding.Codec = "hevc"
	cfg.Encoding.Preset = "medium"
	cfg.Danmaku.Cooldown = 2

	warnings := normalizeConfig(cfg, t.TempDir())
	for _, w := range warnings {
		t.Errorf("合法参数不应产生警告，但有: %s", w)
	}
	if cfg.Recording.PollInterval != 30 || cfg.Encoding.CRF != 28 || cfg.Encoding.Codec != "hevc" {
		t.Error("合法参数被错误篡改")
	}
}

// TestSplitDurationUnlimited 验证拉流分段时长 0=不限：
// 0 保留为 0 且不告警；负数修正为 0；超过上限夹到 36000；1~59 夹到 60。
func TestSplitDurationUnlimited(t *testing.T) {
	cases := []struct {
		in       int
		want     int
		wantWarn bool
	}{
		{0, 0, false},
		{-5, 0, true},
		{1200, 1200, false},
		{36000, 36000, false},
		{99999, 36000, true},
		{30, 60, true},
	}
	for _, c := range cases {
		cfg := DefaultConfig(t.TempDir())
		cfg.Recording.SplitDuration = c.in
		warnings := normalizeConfig(cfg, t.TempDir())
		if cfg.Recording.SplitDuration != c.want {
			t.Errorf("split_duration=%d 应变为 %d，实际 %d", c.in, c.want, cfg.Recording.SplitDuration)
		}
		if c.wantWarn && len(warnings) == 0 {
			t.Errorf("split_duration=%d 应产生警告", c.in)
		}
		if !c.wantWarn && len(warnings) != 0 {
			t.Errorf("split_duration=%d 不应产生警告，但有: %v", c.in, warnings)
		}
	}
}

// TestLoadConfigBrokenFile 验证：配置文件 YAML 语法损坏时，程序不崩溃，
// 而是备份坏文件 + 恢复默认配置，保证容器能起来、Web 能连上。
func TestLoadConfigBrokenFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	// 故意写语法错误的 YAML
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: [invalid\n  a: b: c: d"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath, dir)
	if err != nil {
		t.Fatalf("坏配置应容错不报错，实际返回错误: %v", err)
	}
	if cfg == nil {
		t.Fatal("cfg 不应为 nil")
	}
	// 默认配置应生效
	if cfg.Server.Port != 18080 {
		t.Errorf("默认配置未生效，port=%d", cfg.Server.Port)
	}
	// 原坏文件应被备份为 config.yaml.broken.<时间戳>
	entries, _ := os.ReadDir(dir)
	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.yaml.broken.") {
			found = true
		}
	}
	if !found {
		t.Error("坏配置文件未被备份")
	}
}

// TestBackoffDelay 验证弹幕/WebSocket 重连退避的指数退避与上限。
func TestBackoffDelay(t *testing.T) {
	cases := []struct {
		n    int
		base time.Duration
		max  time.Duration
		want time.Duration
	}{
		{0, 3 * time.Second, 60 * time.Second, 3 * time.Second},
		{1, 3 * time.Second, 60 * time.Second, 3 * time.Second},
		{2, 3 * time.Second, 60 * time.Second, 6 * time.Second},
		{3, 3 * time.Second, 60 * time.Second, 12 * time.Second},
		{4, 3 * time.Second, 60 * time.Second, 24 * time.Second},
		{5, 3 * time.Second, 60 * time.Second, 48 * time.Second},
		{6, 3 * time.Second, 60 * time.Second, 60 * time.Second},
		{10, 3 * time.Second, 60 * time.Second, 60 * time.Second},
		{3, 5 * time.Second, 60 * time.Second, 20 * time.Second},
	}
	for _, c := range cases {
		got := backoffDelay(c.n, c.base, c.max)
		if got != c.want {
			t.Errorf("backoffDelay(n=%d, base=%v, max=%v) = %v, want %v", c.n, c.base, c.max, got, c.want)
		}
	}
}

// TestPollIntervalFor 验证轮询退避：失败 <3 次用基础间隔，≥3 次线性拉长（失败次数 × 基础间隔），上限 5 分钟。
func TestPollIntervalFor(t *testing.T) {
	e := &Engine{cfg: DefaultConfig(t.TempDir())}
	e.cfg.Recording.PollInterval = 10
	r := &roomRuntime{}

	// 失败 0~2 次：基础间隔 10s
	for _, fc := range []int{0, 1, 2} {
		r.fetchFailCount = fc
		if got := e.pollIntervalFor(r); got != 10*time.Second {
			t.Errorf("failCount=%d 期望 10s, got %v", fc, got)
		}
	}
	// 失败 3 次起：min(n×10s, 5m) → 30s → 40s → 50s
	r.fetchFailCount = 3
	if got := e.pollIntervalFor(r); got != 30*time.Second {
		t.Errorf("failCount=3 期望 30s, got %v", got)
	}
	r.fetchFailCount = 4
	if got := e.pollIntervalFor(r); got != 40*time.Second {
		t.Errorf("failCount=4 期望 40s, got %v", got)
	}
	r.fetchFailCount = 5
	if got := e.pollIntervalFor(r); got != 50*time.Second {
		t.Errorf("failCount=5 期望 50s, got %v", got)
	}
	// 上限 5 分钟：20 次 = 200s 还没到顶，40 次 = 400s 封顶 300s
	r.fetchFailCount = 20
	if got := e.pollIntervalFor(r); got != 200*time.Second {
		t.Errorf("failCount=20 期望 200s, got %v", got)
	}
	r.fetchFailCount = 40
	if got := e.pollIntervalFor(r); got != 5*time.Minute {
		t.Errorf("failCount=40 期望上限 5m, got %v", got)
	}
}

// TestDouyinCloseReason 验证抖音弹幕按关闭码/HTTP 状态/下播分类对应的重连基准延迟。
func TestDouyinCloseReason(t *testing.T) {
	cases := []struct {
		out    douyinConnOutcome
		reason string
		base   time.Duration
	}{
		{douyinConnOutcome{offline: true}, "live_closed", 3 * time.Second},
		{douyinConnOutcome{httpCode: 403}, "risk_control_page", 6 * time.Second},
		{douyinConnOutcome{httpCode: 429}, "risk_control_page", 6 * time.Second},
		{douyinConnOutcome{closeCode: 1006}, "abnormal_close_1006", 1500 * time.Millisecond},
		{douyinConnOutcome{closeCode: 1001}, "going_away_1001", 2 * time.Second},
		{douyinConnOutcome{closeCode: 1012}, "service_restart_1012", 3 * time.Second},
		{douyinConnOutcome{closeCode: 1013}, "try_again_later_1013", 5 * time.Second},
		{douyinConnOutcome{closeCode: 0}, "network_or_unknown", 1500 * time.Millisecond},
	}
	for _, c := range cases {
		reason, base := douyinCloseReason(c.out)
		if reason != c.reason || base != c.base {
			t.Errorf("douyinCloseReason(%+v) = (%s, %v), want (%s, %v)", c.out, reason, base, c.reason, c.base)
		}
	}
}

// TestDouyinReconnectPlan 验证弹幕重连退避：指数增长封顶 60s、各关闭码保底延迟、动作开关。
func TestDouyinReconnectPlan(t *testing.T) {
	// 1006 异常断开：1.5s 起指数放大，封顶 60s
	d, changeUA, rebuild := douyinReconnectPlan(1, "abnormal_close_1006", 1500*time.Millisecond)
	if d != 1500*time.Millisecond || changeUA || rebuild {
		t.Errorf("1006 第1次 = (%v, %v, %v), want (1.5s, false, false)", d, changeUA, rebuild)
	}
	d, _, _ = douyinReconnectPlan(2, "abnormal_close_1006", 1500*time.Millisecond)
	if d != 3*time.Second {
		t.Errorf("1006 第2次 = %v, want 3s", d)
	}
	d, _, _ = douyinReconnectPlan(3, "abnormal_close_1006", 1500*time.Millisecond)
	if d != 6*time.Second {
		t.Errorf("1006 第3次 = %v, want 6s", d)
	}
	d, _, _ = douyinReconnectPlan(4, "abnormal_close_1006", 1500*time.Millisecond)
	if d != 12*time.Second {
		t.Errorf("1006 第4次 = %v, want 12s", d)
	}
	d, _, _ = douyinReconnectPlan(10, "abnormal_close_1006", 1500*time.Millisecond)
	if d != 60*time.Second {
		t.Errorf("1006 第10次 = %v, want 60s", d)
	}
	// 1013 稍后再试：保底 5s，且换 UA
	d, changeUA, _ = douyinReconnectPlan(1, "try_again_later_1013", 5*time.Second)
	if d != 5*time.Second || !changeUA {
		t.Errorf("1013 第1次 = (%v, %v), want (5s, true)", d, changeUA)
	}
	// 风控页：保底 6s，换 UA + 重建会话
	d, changeUA, rebuild = douyinReconnectPlan(1, "risk_control_page", 6*time.Second)
	if d != 6*time.Second || !changeUA || !rebuild {
		t.Errorf("风控页 = (%v, %v, %v), want (6s, true, true)", d, changeUA, rebuild)
	}
	// 1001 / 1012 保底延迟
	d, changeUA, _ = douyinReconnectPlan(1, "going_away_1001", 2*time.Second)
	if d != 2*time.Second || changeUA {
		t.Errorf("1001 第1次 = (%v, %v), want (2s, false)", d, changeUA)
	}
	d, changeUA, _ = douyinReconnectPlan(1, "service_restart_1012", 3*time.Second)
	if d != 3*time.Second || changeUA {
		t.Errorf("1012 第1次 = (%v, %v), want (3s, false)", d, changeUA)
	}
	// 连续失败 >3 次重建会话
	_, _, rebuild = douyinReconnectPlan(4, "abnormal_close_1006", 1500*time.Millisecond)
	if !rebuild {
		t.Error("连续失败 4 次应 rebuildHTTP=true")
	}
}

// TestStreamBackoffWindow 验证分段取流退避：10 分钟窗口内累加，超窗重置，≥3 次判定进入退避。
func TestStreamBackoffWindow(t *testing.T) {
	r := &roomRuntime{}
	now := time.Now()
	n, backoff := r.noteStreamBackoff(now)
	if n != 1 || backoff {
		t.Errorf("第1次 = (%d, %v), want (1, false)", n, backoff)
	}
	n, backoff = r.noteStreamBackoff(now.Add(time.Minute))
	if n != 2 || backoff {
		t.Errorf("第2次 = (%d, %v), want (2, false)", n, backoff)
	}
	n, backoff = r.noteStreamBackoff(now.Add(2 * time.Minute))
	if n != 3 || !backoff {
		t.Errorf("第3次 = (%d, %v), want (3, true)", n, backoff)
	}
	// 窗口超过 10 分钟：重置为 1
	n, backoff = r.noteStreamBackoff(now.Add(20 * time.Minute))
	if n != 1 || backoff {
		t.Errorf("超窗后 = (%d, %v), want (1, false)", n, backoff)
	}
	// 成功取流后清零
	r.resetStreamBackoff()
	if r.streamBackoffCount != 0 || !r.streamBackoffAt.IsZero() {
		t.Errorf("resetStreamBackoff 后仍残留: %+v", r)
	}
}
