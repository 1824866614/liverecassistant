package main

import (
	"strings"
	"testing"
)

// TestLogLevels 验证三档日志级别：debug 输出 DBG、normal 不输出 DBG、off 全部静默。
func TestLogLevels(t *testing.T) {
	old := logRing
	defer func() {
		logRing = old
		SetLogLevel(LogLevelNormal)
	}()
	logRing = &ringBuffer{max: 800}
	SetLogLevel(LogLevelDebug)

	logInf("info-line")
	logWrn("warn-line")
	logErr("err-line")
	logDebug("debug-line")
	joined := strings.Join(logRing.Tail(100), "\n")
	for _, want := range []string{"info-line", "warn-line", "err-line", "debug-line"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("debug 级别缺少 %q 日志: %s", want, joined)
		}
	}
	// debug 档下应带「文件:行号:函数」定位前缀
	if !strings.Contains(joined, "log_level_test.go:") {
		t.Fatalf("debug 级别日志缺少代码位置前缀: %s", joined)
	}

	logRing.Clear()
	SetLogLevel(LogLevelNormal)
	logInf("info-normal")
	logDebug("debug-normal")
	joined = strings.Join(logRing.Tail(100), "\n")
	if !strings.Contains(joined, "info-normal") {
		t.Fatalf("normal 级别缺少 INF 日志")
	}
	if strings.Contains(joined, "debug-normal") {
		t.Fatalf("normal 级别不应输出 DBG 日志")
	}

	logRing.Clear()
	SetLogLevel(LogLevelOff)
	logInf("info-off")
	logWrn("warn-off")
	logErr("err-off")
	logDebug("debug-off")
	if lines := logRing.Tail(100); len(lines) != 0 {
		t.Fatalf("off 级别不应产生任何日志，实际: %v", lines)
	}

	// 非法值回退 normal
	SetLogLevel("bogus")
	if currentLogLevel() != LogLevelNormal {
		t.Fatalf("非法日志级别应回退 normal，实际 %s", currentLogLevel())
	}
}
