package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 竖屏 1080x1920 下，字号应等于配置值本身（不再被缩放小）。
func TestBuildASSPortraitFontSize(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "p.ass")
	events := []DanmakuEvent{{T: 1, U: "u", M: "测试弹幕", K: "chat"}}
	cfg := DanmakuConfig{Font: "Noto Sans CJK SC", FontSize: 50, Opacity: 0.8, Duration: 15, TopMargin: 2, MaxScreenRatio: 0.3, Bold: true}
	if _, err := BuildASS(events, cfg, 720, 1280, out, "直播回放弹幕录制助手 Danmaku", time.Now(), false, 10); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	s := string(b)
	if !strings.Contains(s, "PlayResX: 1080") || !strings.Contains(s, "PlayResY: 1920") {
		t.Fatalf("竖屏 PlayRes 不对:\n%s", s[:300])
	}
	if !strings.Contains(s, "Style: Default,Noto Sans CJK SC,50,") {
		t.Fatalf("竖屏 Default 字号应为 50，实际:\n%s", firstMatch(s, "Style: Default"))
	}
	// 横屏同样数值
	out2 := filepath.Join(dir, "l.ass")
	if _, err := BuildASS(events, cfg, 1920, 1080, out2, "直播回放弹幕录制助手 Danmaku", time.Now(), false, 10); err != nil {
		t.Fatal(err)
	}
	b2, _ := os.ReadFile(out2)
	if !strings.Contains(string(b2), "Style: Default,Noto Sans CJK SC,50,") {
		t.Fatalf("横屏 Default 字号应为 50，实际:\n%s", firstMatch(string(b2), "Style: Default"))
	}
}

func firstMatch(s, prefix string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}
