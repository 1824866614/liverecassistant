package main

import (
	"strings"
	"testing"
)

// TestQualityBitrate 验证画质档位按分辨率缩放：
//   - 1080p 下 standard=2000 / hd=4000 / fullhd=8000 / original=16000（kbps）；
//   - 720p 按面积比缩小到约 44%；
//   - 4K 放大到约 4 倍；
//   - auto / 不存在的档位返回 ok=false。
func TestQualityBitrate(t *testing.T) {
	cases := []struct {
		level     string
		w, h      int
		wantT     int
		tolerance int
		ok        bool
	}{
		{"standard", 1920, 1080, 2000, 1, true},
		{"hd", 1920, 1080, 4000, 1, true},
		{"fullhd", 1920, 1080, 8000, 1, true},
		{"original", 1920, 1080, 16000, 1, true},
		{"hd", 1280, 720, 1777, 5, true},   // 4000 * 921600/2073600
		{"hd", 3840, 2160, 16000, 5, true}, // 4000 * 4
		{"hd", 0, 0, 4000, 1, true},        // 分辨率未知按 1080p
		{"auto", 1920, 1080, 0, 0, false},
		{"", 1920, 1080, 0, 0, false},
		{"bogus", 1920, 1080, 0, 0, false},
	}
	for _, c := range cases {
		gotT, gotM, ok := qualityBitrate(c.level, c.w, c.h)
		if ok != c.ok {
			t.Errorf("qualityBitrate(%q,%d,%d) ok=%v want %v", c.level, c.w, c.h, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if d := gotT - c.wantT; d > c.tolerance || d < -c.tolerance {
			t.Errorf("qualityBitrate(%q,%d,%d) target=%d want %d±%d", c.level, c.w, c.h, gotT, c.wantT, c.tolerance)
		}
		if gotM != gotT*3/2 {
			t.Errorf("qualityBitrate(%q,%d,%d) max=%d want %d（1.5 倍）", c.level, c.w, c.h, gotM, gotT*3/2)
		}
	}
}

// TestQualityLevelArgs 验证不同编码路径在选定画质档位时写入正确的码率控制参数：
//   - VAAPI + fullhd：-rc_mode VBR + -b:v 8000k + -maxrate 12000k + -bufsize 24000k，且无 -qp；
//   - QSV + fullhd：-b:v 8000k，且无 -global_quality；
//   - 软件 libx264 + fullhd：-b:v 8000k + -maxrate，且无 -crf；
//   - quality_level=auto：保持原行为（VAAPI CQP + -qp / QSV global_quality / 软编 -crf）。
func TestQualityLevelArgs(t *testing.T) {
	hasArg := func(args []string, name, val string) bool {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == name && args[i+1] == val {
				return true
			}
		}
		return false
	}
	hasFlag := func(args []string, name string) bool {
		for _, a := range args {
			if a == name {
				return true
			}
		}
		return false
	}
	info := &ProbeInfo{Width: 1920, Height: 1080}

	// VAAPI + fullhd
	cfg := DefaultConfig(t.TempDir())
	cfg.Encoding.QualityLevel = "fullhd"
	hw := &HWInfo{UseVAAPI: true, RenderDev: "/dev/dri/renderD128"}
	args := buildEncodeArgsWithHW(hw, cfg, "in.ts", "", "out.mp4", info)
	if !hasArg(args, "-rc_mode", "VBR") {
		t.Errorf("VAAPI 动态码率应使用 -rc_mode VBR: %v", args)
	}
	if !hasArg(args, "-b:v", "8000k") {
		t.Errorf("VAAPI fullhd 目标码率应为 8000k: %v", args)
	}
	if !hasArg(args, "-maxrate", "12000k") || !hasArg(args, "-bufsize", "24000k") {
		t.Errorf("VAAPI fullhd 上限应为 12000k / bufsize 24000k: %v", args)
	}
	if hasFlag(args, "-qp") {
		t.Errorf("VBR 模式不应再带 -qp: %v", args)
	}

	// QSV + fullhd
	cfgQ := DefaultConfig(t.TempDir())
	cfgQ.Encoding.QualityLevel = "fullhd"
	hwQ := &HWInfo{UseQSV: true}
	argsQ := buildEncodeArgsWithHW(hwQ, cfgQ, "in.ts", "", "out.mp4", info)
	if !hasArg(argsQ, "-b:v", "8000k") {
		t.Errorf("QSV fullhd 目标码率应为 8000k: %v", argsQ)
	}
	if hasFlag(argsQ, "-global_quality") {
		t.Errorf("QSV 动态码率不应同时带 -global_quality: %v", argsQ)
	}
	if !hasArg(argsQ, "-maxrate", "12000k") {
		t.Errorf("QSV fullhd 应带码率上限: %v", argsQ)
	}

	// 软件 libx264 + fullhd
	cfgS := DefaultConfig(t.TempDir())
	cfgS.Encoding.QualityLevel = "fullhd"
	cfgS.Encoding.Codec = "libx264"
	argsS := buildEncodeArgsWithHW(&HWInfo{}, cfgS, "in.ts", "", "out.mp4", info)
	if !hasArg(argsS, "-b:v", "8000k") {
		t.Errorf("软件编码 fullhd 目标码率应为 8000k: %v", argsS)
	}
	if hasFlag(argsS, "-crf") {
		t.Errorf("VBR 模式不应再带 -crf: %v", argsS)
	}

	// auto 档：保持原行为
	cfgA := DefaultConfig(t.TempDir())
	cfgA.Encoding.QualityLevel = "auto"
	argsA := buildEncodeArgsWithHW(hw, cfgA, "in.ts", "", "out.mp4", info)
	if !hasArg(argsA, "-rc_mode", "CQP") || !hasFlag(argsA, "-qp") {
		t.Errorf("auto 档应保持 VAAPI CQP+QP 原行为: %v", argsA)
	}
	if strings.Contains(strings.Join(argsA, " "), "-b:v") {
		t.Errorf("auto 档不应带 -b:v: %v", argsA)
	}
	argsAS := buildEncodeArgsWithHW(&HWInfo{}, cfgA, "in.ts", "", "out.mp4", info)
	if !hasFlag(argsAS, "-crf") {
		t.Errorf("auto 档软件编码应保持 -crf 原行为: %v", argsAS)
	}

	// 用户手动填的 video_max_kbps 在 auto 档仍生效
	cfgM := DefaultConfig(t.TempDir())
	cfgM.Encoding.QualityLevel = "auto"
	cfgM.Encoding.VideoMaxKbps = 5000
	argsM := buildEncodeArgsWithHW(&HWInfo{}, cfgM, "in.ts", "", "out.mp4", info)
	if !hasArg(argsM, "-maxrate", "5000k") {
		t.Errorf("auto 档应仍支持 video_max_kbps: %v", argsM)
	}
}

// TestQualityLevelNormalize 验证非法画质档位被纠正并告警，空值静默补 auto。
func TestQualityLevelNormalize(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Encoding.QualityLevel = "ultra-mega"
	ws := normalizeConfig(cfg, t.TempDir())
	if cfg.Encoding.QualityLevel != "auto" {
		t.Errorf("非法档位应修正为 auto，实际 %q", cfg.Encoding.QualityLevel)
	}
	if len(ws) == 0 {
		t.Error("非法档位应产生告警")
	}
	// 空值（旧配置）：静默补 auto，不告警
	cfg2 := DefaultConfig(t.TempDir())
	cfg2.Encoding.QualityLevel = ""
	ws2 := normalizeConfig(cfg2, t.TempDir())
	if cfg2.Encoding.QualityLevel != "auto" {
		t.Errorf("空档位应补 auto，实际 %q", cfg2.Encoding.QualityLevel)
	}
	if len(ws2) != 0 {
		t.Errorf("空档位不应告警: %v", ws2)
	}
}
