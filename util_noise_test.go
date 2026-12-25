package main

import (
	"strings"
	"testing"
)

func TestLineWriterNoiseFolding(t *testing.T) {
	old := logRing
	oldLevel := currentLogLevel()
	logRing = &ringBuffer{max: 800}
	SetLogLevel(LogLevelNormal)
	defer func() {
		logRing = old
		SetLogLevel(oldLevel)
	}()

	lw := &lineWriter{prefix: "[test] "}
	for i := 0; i < 500; i++ {
		_, _ = lw.Write([]byte("[Parsed_ass_0 @ 0x1] fontselect: failed to find any fallback with glyph 0xB67 for font: (Noto Sans CJK SC, 700, 0)\n"))
	}
	_, _ = lw.Write([]byte("真正重要的那一行\n"))
	lines := logRing.Tail(800)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "真正重要的那一行") {
		t.Fatalf("真实日志行被丢弃: %v", lines)
	}
	if len(lines) > 20 {
		t.Fatalf("噪声未被折叠，日志仍有 %d 行", len(lines))
	}
	if !strings.Contains(joined, "已折叠") {
		t.Fatalf("缺少折叠汇总行: %v", lines)
	}
}
