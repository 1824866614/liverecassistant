package main

import (
	"strings"
	"testing"
)

// TestParseFrameRate 验证 ffprobe 帧率字符串解析。
func TestParseFrameRate(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"30/1", 30},
		{"30000/1001", 29.97002997},
		{"60/1", 60},
		{"29.97", 29.97},
		{"", 0},
		{"N/A", 0},
		{"0/0", 0},
		{"abc", 0},
		{"-30/1", 0},
	}
	for _, c := range cases {
		got := parseFrameRate(c.in)
		d := got - c.want
		if d < 0 { d = -d }
		if d > 1e-6 {
			t.Errorf("parseFrameRate(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestSnapFrameRate 验证帧率吸附到常见档位。
func TestSnapFrameRate(t *testing.T) {
	cases := map[float64]string{
		29.97:  "30000/1001",
		30:     "30",
		25:     "25",
		60:     "60",
		59.94:  "60000/1001",
		23.976: "24000/1001",
		120:    "120",
	}
	for in, want := range cases {
		if got := snapFrameRate(in); got != want {
			t.Errorf("snapFrameRate(%v) = %q, want %q", in, got, want)
		}
	}
	if got := snapFrameRate(45.6); got != "45.60" {
		t.Errorf("远离常见档位时应返回原值(两位小数)，实际 %q", got)
	}
}

// TestFPSFilterFirstInChain 验证 fps=0（保持原帧率）时：
//   - fps 滤镜被插到滤镜链最前面（在 scale / ass / hwupload 之前）；
//   - 不传 -r（不强制输出帧率）；
//   - fps>0 时则传 -r <整数>，且不加 fps 滤镜。
func TestFPSFilterFirstInChain(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Encoding.FPS = 0
	cfg.Encoding.Resolution = "original"
	info := &ProbeInfo{Width: 1920, Height: 1080, FrameRate: 29.97002997}

	args := buildEncodeArgsWithHW(&HWInfo{}, cfg, "in.ts", "dm.ass", "out.mp4", info)
	vf := ""
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-vf" {
			vf = args[i+1]
		}
		if args[i] == "-r" {
			t.Errorf("fps=0 不应传 -r，实际传了: %v", args)
		}
	}
	if !strings.HasPrefix(vf, "fps=") {
		t.Errorf("fps=0 时 fps 滤镜应在滤镜链最前面，实际 -vf = %q", vf)
	}
	if !strings.Contains(vf, "round=near") {
		t.Errorf("fps 滤镜应带 round=near，实际 -vf = %q", vf)
	}
	// ass 必须在 fps 之后
	if i, j := strings.Index(vf, "fps="), strings.Index(vf, "ass="); i >= 0 && j >= 0 && i > j {
		t.Errorf("fps 滤镜应在 ass 之前: %q", vf)
	}
	t.Logf("fps=0 -vf = %s", vf)

	// fps>0：强制帧率，不加 fps 滤镜
	cfg2 := DefaultConfig(t.TempDir())
	cfg2.Encoding.FPS = 25
	args2 := buildEncodeArgsWithHW(&HWInfo{}, cfg2, "in.ts", "dm.ass", "out.mp4", info)
	foundR := false
	for i := 0; i < len(args2)-1; i++ {
		if args2[i] == "-r" && args2[i+1] == "25" {
			foundR = true
		}
		if args2[i] == "-vf" && strings.HasPrefix(args2[i+1], "fps=") {
			t.Errorf("fps>0 时不应加 fps 滤镜: %v", args2)
		}
	}
	if !foundR {
		t.Errorf("fps>0 应传 -r 25，实际 %v", args2)
	}

	// 源帧率未知（FrameRate=0）：不加 fps 滤镜，退回 ffmpeg 默认行为
	info3 := &ProbeInfo{Width: 1920, Height: 1080}
	args3 := buildEncodeArgsWithHW(&HWInfo{}, DefaultConfig(t.TempDir()), "in.ts", "dm.ass", "out.mp4", info3)
	for i := 0; i < len(args3)-1; i++ {
		if args3[i] == "-vf" && strings.HasPrefix(args3[i+1], "fps=") {
			t.Errorf("源帧率未知时不应加 fps 滤镜: %v", args3)
		}
	}
}
