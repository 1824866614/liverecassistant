package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是全局配置（对应 config.yaml），按 server / recording / encoding / danmaku / douyin / bilibili 分组。
type Config struct {
	Server    ServerConfig    `yaml:"server" json:"server"`
	Recording RecordingConfig `yaml:"recording" json:"recording"`
	Encoding  EncodingConfig  `yaml:"encoding" json:"encoding"`
	Danmaku   DanmakuConfig   `yaml:"danmaku" json:"danmaku"`
	Douyin    DouyinConfig    `yaml:"douyin" json:"douyin"`
	Bilibili  DouyinConfig    `yaml:"bilibili" json:"bilibili"`
}

// platformCookie 按平台取对应的 Cookie
func (c *Config) platformCookie(platform string) string {
	if platform == "bilibili" {
		return c.Bilibili.Cookie
	}
	return c.Douyin.Cookie
}

// ServerConfig HTTP 服务与日志相关配置。
//
//	log_level 日志级别：debug（调试，最详细）| normal（日常，默认）| off（关闭，最省性能）
type ServerConfig struct {
	Port     int    `yaml:"port" json:"port"`
	Host     string `yaml:"host" json:"host"`
	LogLevel string `yaml:"log_level" json:"log_level"`
}

// RecordingConfig 录制相关参数。所有字段都有默认值，留空或越界会被 normalizeConfig 自动纠正并告警。
//
//	save_path       录制文件保存根目录（建议填容器内 /data 下的路径）
//	video_format    原始录制格式：ts | mp4 | flv
//	video_quality   优先画质档位（如 OD 原画，不同平台档位名不同，取不到会自动降档）
//	split_enabled   是否按时间分段（分段主要用于刷新抖音即将过期的拉流地址）
//	split_duration  单段最长秒数；0=不按时间分段（由断流/停滞检测兜底），>0 合法范围 60~36000，默认 1200
//	poll_interval   检测开播的轮询间隔秒，合法范围 5~600
//	max_concurrent  最大同时录制数，合法范围 1~32
//	disk_space_limit 磁盘剩余低于该 GB 数时暂停开录（0 表示不限制）
type RecordingConfig struct {
	SavePath       string `yaml:"save_path" json:"save_path"`
	VideoFormat    string `yaml:"video_format" json:"video_format"`
	VideoQuality   string `yaml:"video_quality" json:"video_quality"`
	SplitEnabled   bool   `yaml:"split_enabled" json:"split_enabled"`
	SplitDuration  int    `yaml:"split_duration" json:"split_duration"`
	PollInterval   int    `yaml:"poll_interval" json:"poll_interval"`
	MaxConcurrent  int    `yaml:"max_concurrent" json:"max_concurrent"`
	DiskSpaceLimit int    `yaml:"disk_space_limit" json:"disk_space_limit"`
}

// EncodingConfig 压制（转码）参数。压制由外部 ffmpeg 完成，本程序只负责拼装参数。
//
//	enabled          是否自动压制（false 则只保留原始素材与弹幕）
//	codec            视频编码：auto（自动选硬件）| h264/libx264 | hevc/h265/libx265
//	crf              画质，1~51，越小越清晰体积越大，常用 23
//	preset           编码速度：ultrafast ~ veryslow，越慢压缩率越高
//	watermark        水印图片路径（留空不加）；文件不存在会告警并跳过
//	watermark_pos    水印位置：top_left | top_right | bottom_left | bottom_right
//	font             水印/时间戳字体
//	enable_timestamp 是否在画面右上角叠加录制时间戳
//	resolution       输出分辨率：original | smart1080 | 1080p | 720p | 2160p/4k
//	fps              输出帧率，0 表示不限制
//	video_max_kbps   视频码率上限 kbps，0 表示不限制
//	keep_source      压制后是否保留原始素材
//
// 码率控制（1.2.35 起）：
//
//	quality_level    画质档位：auto/standard/hd/fullhd/original
//	                 auto 用原来的画质向（恒定量化），其余 4 档为「动态码率」模式，
//	                 按档位给出目标码率 + 上限，画面复杂度变化时自动调码率。
//	                 各档按「目标码率随分辨率缩放」计算（基准 1080p 见 qualityBitrate）。
type EncodingConfig struct {
	Enabled         bool   `yaml:"enabled" json:"enabled"`
	Codec           string `yaml:"codec" json:"codec"`
	CRF             int    `yaml:"crf" json:"crf"`
	Preset          string `yaml:"preset" json:"preset"`
	Watermark       string `yaml:"watermark" json:"watermark"`
	WatermarkPos    string `yaml:"watermark_pos" json:"watermark_pos"`
	Font            string `yaml:"font" json:"font"`
	EnableTimestamp bool   `yaml:"enable_timestamp" json:"enable_timestamp"`
	Resolution      string `yaml:"resolution" json:"resolution"`
	FPS             int    `yaml:"fps" json:"fps"`
	VideoMaxKbps    int    `yaml:"video_max_kbps" json:"video_max_kbps"`
	KeepSource      bool   `yaml:"keep_source" json:"keep_source"`
	QualityLevel    string `yaml:"quality_level" json:"quality_level"`
}

// DanmakuConfig 弹幕采集与字幕渲染参数。数值越界会被自动纠正并告警。
//
//	font / font_size / bold / opacity   弹幕字体、字号、加粗、不透明度(0~1]
//	top_margin                        弹幕距画面顶部的边距（像素）
//	max_screen_ratio                  弹幕最多占画面高度比例(0~1]
//	line_spacing                      弹幕行间距
//	duration                          单条弹幕在画面停留秒数
//	cooldown                          相同内容弹幕的去重冷却秒数
//	max_per_second                    每秒最多写入条数（限速，防止刷屏）
//	filter_keywords                   命中这些关键词的弹幕被过滤
//	filter_short_msg / filter_short_len  过滤短于 N 个字的弹幕
//	filter_repeat_char / filter_repeat_len  过滤同一字符连续出现达到 N 次的弹幕（如“哈哈哈哈”）
//	filter_pure_emoji                 过滤纯表情弹幕
//	user_cooldown                     同一用户发言冷却秒数（0 不限制）
//	show_gifts / show_enter / show_online_count  是否记录礼物、进场、人气值
type DanmakuConfig struct {
	Font            string   `yaml:"font" json:"font"`
	FontSize        int      `yaml:"font_size" json:"font_size"`
	Bold            bool     `yaml:"bold" json:"bold"`
	Opacity         float64  `yaml:"opacity" json:"opacity"`
	TopMargin       int      `yaml:"top_margin" json:"top_margin"`
	MaxScreenRatio  float64  `yaml:"max_screen_ratio" json:"max_screen_ratio"`
	LineSpacing     int      `yaml:"line_spacing" json:"line_spacing"`
	Duration        float64  `yaml:"duration" json:"duration"`
	Cooldown        int      `yaml:"cooldown" json:"cooldown"`
	ShowUsername    bool     `yaml:"show_username" json:"show_username"`
	FilterKeywords  []string `yaml:"filter_keywords" json:"filter_keywords"`
	MaxPerSecond    int      `yaml:"max_per_second" json:"max_per_second"`
	AntiOverlap     bool     `yaml:"anti_overlap" json:"anti_overlap"`
	FilterShortMsg  bool     `yaml:"filter_short_msg" json:"filter_short_msg"`
	FilterRepeat    bool     `yaml:"filter_repeat_char" json:"filter_repeat_char"`
	SmartPruning    bool     `yaml:"smart_pruning" json:"smart_pruning"`
	FilterShortLen  int      `yaml:"filter_short_len" json:"filter_short_len"`
	FilterRepeatLen int      `yaml:"filter_repeat_len" json:"filter_repeat_len"`
	FilterPureEmoji bool     `yaml:"filter_pure_emoji" json:"filter_pure_emoji"`
	UserCooldown    int      `yaml:"user_cooldown" json:"user_cooldown"`
	ShowGifts       bool     `yaml:"show_gifts" json:"show_gifts"`
	ShowEnter       bool     `yaml:"show_enter" json:"show_enter"`
	ShowOnlineCount bool     `yaml:"show_online_count" json:"show_online_count"`
}

type DouyinConfig struct {
	Cookie string `yaml:"cookie" json:"cookie"`
}

// DefaultConfig 返回默认配置。默认值取自 2026-12-24 最新运行配置（以用户当前配置为准）：
// 日志级别 off、拉流分段 2400 秒、最大并发 5、CRF 22、保持原画（resolution=original）、
// 弹幕字号 75、不透明度 0.7、顶部留白 4、占屏 0.35、滚动 12 秒、无屏蔽词、不过滤纯表情、
// 过滤重复字符已开启且阈值为 15。
func DefaultConfig(dataDir string) *Config {
	return &Config{
		Server: ServerConfig{Port: 18080, Host: "0.0.0.0", LogLevel: LogLevelOff},
		Recording: RecordingConfig{
			SavePath:       filepath.Join(dataDir, "recordings"),
			VideoFormat:    "ts",
			VideoQuality:   "OD",
			SplitEnabled:   false,
			SplitDuration:  2400,
			PollInterval:   15,
			MaxConcurrent:  5,
			DiskSpaceLimit: 5,
		},
		Encoding: EncodingConfig{
			Enabled:         true,
			Codec:           "auto",
			CRF:             22,
			Preset:          "fast",
			Watermark:       "",
			WatermarkPos:    "top_left",
			Font:            "Noto Sans CJK SC",
			EnableTimestamp: false,
			Resolution:      "original",
			FPS:             0,
			VideoMaxKbps:    0,
			KeepSource:      true,
			QualityLevel:    "auto",
		},
		Danmaku: DanmakuConfig{
			Font:            "Noto Sans CJK SC",
			FontSize:        75,
			Bold:            true,
			Opacity:         0.7,
			TopMargin:       4,
			MaxScreenRatio:  0.35,
			LineSpacing:     3,
			Duration:        12,
			Cooldown:        2,
			ShowUsername:    false,
			FilterKeywords:  []string{},
			MaxPerSecond:    30,
			AntiOverlap:     true,
			FilterShortMsg:  false,
			FilterRepeat:    true,
			SmartPruning:    false,
			FilterShortLen:  2,
			FilterRepeatLen: 15,
			FilterPureEmoji: false,
			UserCooldown:    0,
			ShowGifts:       false,
			ShowEnter:       false,
			ShowOnlineCount: false,
		},
		Douyin:   DouyinConfig{Cookie: ""},
		Bilibili: DouyinConfig{Cookie: ""},
	}
}

func LoadConfig(path, dataDir string) (*Config, error) {
	cfg := DefaultConfig(dataDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if e := SaveConfig(path, cfg); e != nil {
				return nil, e
			}
			return cfg, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		// 配置文件损坏（多半是用户手改改错了 YAML 语法）：
		// 不能让程序直接崩溃——那样容器起不来、连不上 Web 界面，用户反而没法修。
		// 把坏文件备份成 config.yaml.broken.<时间戳>，恢复一份默认配置让程序先跑起来，
		// 再通过日志告警，用户去看备份文件修正后重新保存即可。
		bad := path + ".broken." + time.Now().Format("20060102-150405")
		if e := os.Rename(path, bad); e != nil {
			return nil, fmt.Errorf("解析配置失败且无法备份原文件 %s: %w", path, e)
		}
		if e := SaveConfig(path, cfg); e != nil {
			return nil, fmt.Errorf("解析配置失败且无法写入默认配置: %w（原文件已备份到 %s）", e, bad)
		}
		logErr("配置文件 %s 解析失败（%v），已备份到 %s 并恢复默认配置，请检查备份后重新修改", path, err, bad)
		warnings := normalizeConfig(cfg, dataDir)
		for _, w := range warnings {
			logWrn("[配置] %s", w)
		}
		return cfg, nil
	}
	warnings := normalizeConfig(cfg, dataDir)
	for _, w := range warnings {
		logWrn("[配置] %s", w)
	}
	return cfg, nil
}

// normalizeConfig 修正配置中的非法/越界值，返回被自动纠正或告警的字段说明列表。
//
// 容错设计原则（填错参数不崩溃、不空转）：
//   - 数值越界 → 夹到合法范围或回退默认值，同时记录一条警告；
//   - 字符串枚举不在白名单 → 回退默认值，同时记录警告；
//   - 无法安全自动纠正的（如录制目录不可写）留给调用方，这里只告警；
//   - 所有纠正都会通过日志与 /api/config 的 warnings 字段告知用户，避免“静默改值”。
func normalizeConfig(cfg *Config, dataDir string) []string {
	var warnings []string
	warn := func(format string, a ...any) {
		warnings = append(warnings, fmt.Sprintf(format, a...))
	}

	if cfg.Server.Port <= 0 || cfg.Server.Port > 65535 {
		warn("server.port=%d 非法（需 1~65535），已修正为 18080", cfg.Server.Port)
		cfg.Server.Port = 18080
	}
	if cfg.Server.Host == "" {
		cfg.Server.Host = "0.0.0.0"
	}
	if !inList(cfg.Server.LogLevel, LogLevelDebug, LogLevelNormal, LogLevelOff) {
		warn("server.log_level=%q 不支持（仅 debug/normal/off），已修正为 off", cfg.Server.LogLevel)
		cfg.Server.LogLevel = LogLevelOff
	}
	if cfg.Recording.SavePath == "" {
		cfg.Recording.SavePath = filepath.Join(dataDir, "recordings")
	}
	if !inList(cfg.Recording.VideoFormat, "ts", "mp4", "flv") {
		warn("recording.video_format=%q 不支持（仅 ts/mp4/flv），已修正为 ts", cfg.Recording.VideoFormat)
		cfg.Recording.VideoFormat = "ts"
	}
	// 轮询间隔下限 5 秒（避免空转刷接口），上限 600 秒（避免填太大导致永不轮询）。
	if cfg.Recording.PollInterval < 5 {
		warn("recording.poll_interval=%d 过小，已修正为 5 秒", cfg.Recording.PollInterval)
		cfg.Recording.PollInterval = 5
	} else if cfg.Recording.PollInterval > 600 {
		warn("recording.poll_interval=%d 过大，已修正为 600 秒", cfg.Recording.PollInterval)
		cfg.Recording.PollInterval = 600
	}
	if cfg.Recording.MaxConcurrent < 1 {
		warn("recording.max_concurrent=%d 过小，已修正为 1", cfg.Recording.MaxConcurrent)
		cfg.Recording.MaxConcurrent = 1
	} else if cfg.Recording.MaxConcurrent > 32 {
		warn("recording.max_concurrent=%d 过大（可能压垮机器），已修正为 32", cfg.Recording.MaxConcurrent)
		cfg.Recording.MaxConcurrent = 32
	}
	// 拉流分段时长：用于定期刷新抖音拉流地址（地址约 45 分钟过期）。
	// 0 = 不按时间分段，由「连续 25 秒无数据增长」的停滞检测和 ffmpeg 退出兜底自动重取流；
	// >0 时合法范围 60~36000 秒，越界夹取，默认 1200。
	if cfg.Recording.SplitDuration < 0 {
		warn("recording.split_duration=%d 为负，已修正为 0（不限）", cfg.Recording.SplitDuration)
	} else if cfg.Recording.SplitDuration > 0 && (cfg.Recording.SplitDuration < 60 || cfg.Recording.SplitDuration > 36000) {
		warn("recording.split_duration=%d 超出 60~36000 范围（0=不限），已夹取", cfg.Recording.SplitDuration)
	}
	cfg.Recording.SplitDuration = effectiveSplitDuration(cfg.Recording.SplitDuration)
	if cfg.Recording.VideoQuality == "" {
		cfg.Recording.VideoQuality = "OD"
	}
	if cfg.Recording.DiskSpaceLimit < 0 {
		warn("recording.disk_space_limit=%d 为负，已修正为 0", cfg.Recording.DiskSpaceLimit)
		cfg.Recording.DiskSpaceLimit = 0
	}
	if !inList(cfg.Encoding.Codec, "auto", "h264", "libx264", "hevc", "h265", "libx265") {
		warn("encoding.codec=%q 不支持，已修正为 auto", cfg.Encoding.Codec)
		cfg.Encoding.Codec = "auto"
	}
	if !inList(cfg.Encoding.Preset, "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow") {
		warn("encoding.preset=%q 不支持，已修正为 fast", cfg.Encoding.Preset)
		cfg.Encoding.Preset = "fast"
	}
	if cfg.Encoding.CRF <= 0 || cfg.Encoding.CRF > 51 {
		warn("encoding.crf=%d 非法（需 1~51），已修正为 22", cfg.Encoding.CRF)
		cfg.Encoding.CRF = 22
	}
	if !inList(cfg.Encoding.WatermarkPos, "top_left", "top_right", "bottom_left", "bottom_right") {
		warn("encoding.watermark_pos=%q 不支持，已修正为 top_left", cfg.Encoding.WatermarkPos)
		cfg.Encoding.WatermarkPos = "top_left"
	}
	if cfg.Encoding.Font == "" {
		cfg.Encoding.Font = "Noto Sans CJK SC"
	}
	if !inList(cfg.Encoding.Resolution, "original", "smart1080", "1080p", "2160p", "4k", "720p") {
		warn("encoding.resolution=%q 不支持，已修正为 original", cfg.Encoding.Resolution)
		cfg.Encoding.Resolution = "original"
	}
	// 0 表示不限制帧率/码率，负数非法。
	if cfg.Encoding.FPS < 0 {
		warn("encoding.fps=%d 为负，已修正为 0（不限制）", cfg.Encoding.FPS)
		cfg.Encoding.FPS = 0
	}
	if cfg.Encoding.VideoMaxKbps < 0 {
		warn("encoding.video_max_kbps=%d 为负，已修正为 0（不限制）", cfg.Encoding.VideoMaxKbps)
		cfg.Encoding.VideoMaxKbps = 0
	}
	// 画质档位：空（旧配置没这个字段）静默补 auto，不告警；非法值才告警并回退。
	if cfg.Encoding.QualityLevel == "" {
		cfg.Encoding.QualityLevel = "auto"
	}
	if !inList(cfg.Encoding.QualityLevel, "auto", "standard", "hd", "fullhd", "original") {
		warn("encoding.quality_level=%q 不支持（仅 auto/standard/hd/fullhd/original），已修正为 auto", cfg.Encoding.QualityLevel)
		cfg.Encoding.QualityLevel = "auto"
	}
	// 水印文件填了但不存在：压制时会跳过水印，提前告警但不阻止保存。
	if cfg.Encoding.Watermark != "" && !fileExists(cfg.Encoding.Watermark) {
		warn("encoding.watermark=%q 文件不存在，压制时将跳过水印", cfg.Encoding.Watermark)
	}
	if cfg.Danmaku.Font == "" {
		cfg.Danmaku.Font = "Noto Sans CJK SC"
	}
	if cfg.Danmaku.FontSize < 10 || cfg.Danmaku.FontSize > 200 {
		warn("danmaku.font_size=%d 超出 10~200，已修正为 75", cfg.Danmaku.FontSize)
		cfg.Danmaku.FontSize = 75
	}
	if cfg.Danmaku.Opacity <= 0 || cfg.Danmaku.Opacity > 1 {
		warn("danmaku.opacity=%v 超出 (0,1]，已修正为 0.7", cfg.Danmaku.Opacity)
		cfg.Danmaku.Opacity = 0.7
	}
	if cfg.Danmaku.MaxScreenRatio <= 0 || cfg.Danmaku.MaxScreenRatio > 1 {
		warn("danmaku.max_screen_ratio=%v 超出 (0,1]，已修正为 0.35", cfg.Danmaku.MaxScreenRatio)
		cfg.Danmaku.MaxScreenRatio = 0.35
	}
	if cfg.Danmaku.Duration <= 0 {
		warn("danmaku.duration=%v 为负或零，已修正为 12", cfg.Danmaku.Duration)
		cfg.Danmaku.Duration = 12
	}
	if cfg.Danmaku.TopMargin < 0 {
		warn("danmaku.top_margin=%d 为负，已修正为 0", cfg.Danmaku.TopMargin)
		cfg.Danmaku.TopMargin = 0
	}
	if cfg.Danmaku.LineSpacing < 0 {
		warn("danmaku.line_spacing=%d 为负，已修正为 0", cfg.Danmaku.LineSpacing)
		cfg.Danmaku.LineSpacing = 0
	}
	if cfg.Danmaku.MaxPerSecond <= 0 {
		warn("danmaku.max_per_second=%d 非法，已修正为 30", cfg.Danmaku.MaxPerSecond)
		cfg.Danmaku.MaxPerSecond = 30
	}
	if cfg.Danmaku.FilterShortLen < 0 {
		warn("danmaku.filter_short_len=%d 为负，已修正为 0", cfg.Danmaku.FilterShortLen)
		cfg.Danmaku.FilterShortLen = 0
	}
	// 连续重复字符阈值：同一个字符连续出现达到该次数即过滤（3~50，默认 15）
	if cfg.Danmaku.FilterRepeatLen <= 0 {
		cfg.Danmaku.FilterRepeatLen = 15
	} else if cfg.Danmaku.FilterRepeatLen < 3 || cfg.Danmaku.FilterRepeatLen > 50 {
		warn("danmaku.filter_repeat_len=%d 超出 3~50，已修正为 15", cfg.Danmaku.FilterRepeatLen)
		cfg.Danmaku.FilterRepeatLen = 15
	}
	if cfg.Danmaku.Cooldown < 0 {
		warn("danmaku.cooldown=%d 为负，已修正为 0", cfg.Danmaku.Cooldown)
		cfg.Danmaku.Cooldown = 0
	}
	if cfg.Danmaku.UserCooldown < 0 {
		warn("danmaku.user_cooldown=%d 为负，已修正为 0", cfg.Danmaku.UserCooldown)
		cfg.Danmaku.UserCooldown = 0
	}
	if cfg.Douyin.Cookie == "" {
		cfg.Douyin.Cookie = os.Getenv("DOUYIN_COOKIE")
	}
	if cfg.Bilibili.Cookie == "" {
		cfg.Bilibili.Cookie = os.Getenv("BILIBILI_COOKIE")
	}
	return warnings
}

// inList 判断字符串是否在给定白名单中（用于枚举值校验）。
func inList(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

func SaveConfig(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
