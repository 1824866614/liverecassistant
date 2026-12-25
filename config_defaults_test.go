package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDefaultConfigMatchesNAS 验证默认配置与 2026-12-24 最新线上实际配置一致
// （用户要求：所有描述里的默认值以他当前配置为准）。
func TestDefaultConfigMatchesNAS(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	if cfg.Server.LogLevel != "off" {
		t.Errorf("默认 log_level 应为 off，实际 %q", cfg.Server.LogLevel)
	}
	if cfg.Recording.SplitDuration != 2400 {
		t.Errorf("默认 split_duration 应为 2400，实际 %d", cfg.Recording.SplitDuration)
	}
	if cfg.Recording.MaxConcurrent != 5 {
		t.Errorf("默认 max_concurrent 应为 5，实际 %d", cfg.Recording.MaxConcurrent)
	}
	if cfg.Encoding.CRF != 22 {
		t.Errorf("默认 crf 应为 22，实际 %d", cfg.Encoding.CRF)
	}
	if cfg.Encoding.Resolution != "original" {
		t.Errorf("默认 resolution 应为 original，实际 %q", cfg.Encoding.Resolution)
	}
	if cfg.Danmaku.FontSize != 75 {
		t.Errorf("默认 font_size 应为 75，实际 %d", cfg.Danmaku.FontSize)
	}
	if cfg.Danmaku.Opacity != 0.7 {
		t.Errorf("默认 opacity 应为 0.7，实际 %v", cfg.Danmaku.Opacity)
	}
	if cfg.Danmaku.TopMargin != 4 {
		t.Errorf("默认 top_margin 应为 4，实际 %d", cfg.Danmaku.TopMargin)
	}
	if cfg.Danmaku.MaxScreenRatio != 0.35 {
		t.Errorf("默认 max_screen_ratio 应为 0.35，实际 %v", cfg.Danmaku.MaxScreenRatio)
	}
	if cfg.Danmaku.Duration != 12 {
		t.Errorf("默认 duration 应为 12，实际 %v", cfg.Danmaku.Duration)
	}
	if len(cfg.Danmaku.FilterKeywords) != 0 {
		t.Errorf("默认 filter_keywords 应为空，实际 %v", cfg.Danmaku.FilterKeywords)
	}
	if cfg.Danmaku.FilterPureEmoji {
		t.Error("默认 filter_pure_emoji 应为 false")
	}
	if cfg.Danmaku.FilterRepeatLen != 15 {
		t.Errorf("默认 filter_repeat_len 应为 15，实际 %d", cfg.Danmaku.FilterRepeatLen)
	}
	if !cfg.Danmaku.FilterRepeat {
		t.Error("默认 filter_repeat_char 应为 true")
	}
	// 默认配置本身不应触发任何纠正警告
	if ws := normalizeConfig(cfg, t.TempDir()); len(ws) != 0 {
		t.Errorf("默认配置不应产生警告: %v", ws)
	}
}

// TestFilterRepeatLen 验证「过滤重复字符」按配置的阈值生效：
// 阈值 5 时 4 个相同字不丢、5 个相同字才丢；阈值 3 时 3 个即丢。
func TestFilterRepeatLen(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Danmaku.FilterRepeat = true
	cfg.Danmaku.FilterRepeatLen = 5
	c := &DanmakuCollector{cfg: cfg.Danmaku, webRID: "test"}
	if c.filteredOut("u", "哈哈哈哈") {
		t.Error("连续 4 个相同字、阈值 5 时不应被过滤")
	}
	if !c.filteredOut("u", "哈哈哈哈哈") {
		t.Error("连续 5 个相同字、阈值 5 时应被过滤")
	}
	c.cfg.FilterRepeatLen = 3
	if !c.filteredOut("u", "哈哈哈") {
		t.Error("阈值 3 时连续 3 个相同字应被过滤")
	}
	if c.filteredOut("u", "哈哈") {
		t.Error("阈值 3 时连续 2 个相同字不应被过滤")
	}
	c.cfg.FilterRepeat = false
	if c.filteredOut("u", "哈哈哈哈哈哈") {
		t.Error("开关关闭时不应过滤")
	}
}

// TestFilterRepeatLenNormalize 验证 filter_repeat_len 越界会被纠正并告警。
func TestFilterRepeatLenNormalize(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Danmaku.FilterRepeatLen = 2
	ws := normalizeConfig(cfg, t.TempDir())
	if cfg.Danmaku.FilterRepeatLen != 15 {
		t.Errorf("filter_repeat_len=2 应被修正为 15，实际 %d", cfg.Danmaku.FilterRepeatLen)
	}
	if len(ws) == 0 {
		t.Error("越界应产生告警")
	}
	// 0 / 未设置 → 静默补默认 15，不告警
	cfg2 := DefaultConfig(t.TempDir())
	cfg2.Danmaku.FilterRepeatLen = 0
	ws2 := normalizeConfig(cfg2, t.TempDir())
	if cfg2.Danmaku.FilterRepeatLen != 15 {
		t.Errorf("filter_repeat_len=0 应补默认 15，实际 %d", cfg2.Danmaku.FilterRepeatLen)
	}
	for _, w := range ws2 {
		t.Logf("warn: %s", w)
	}
}

// TestConfigFileBackwardsCompat 验证旧配置文件（缺少 filter_repeat_len 字段）加载后仍能工作：
// 加载时不报错，filter_repeat_len 补齐为 5。
func TestConfigFileBackwardsCompat(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	old := "danmaku:\n  font_size: 41\n  filter_repeat_char: true\n"
	if err := os.WriteFile(cfgPath, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Danmaku.FilterRepeatLen != 15 {
		t.Errorf("旧配置缺少 filter_repeat_len 时应补默认 15，实际 %d", cfg.Danmaku.FilterRepeatLen)
	}
	if !cfg.Danmaku.FilterRepeat {
		t.Error("旧配置的 filter_repeat_char 应保留")
	}
}
