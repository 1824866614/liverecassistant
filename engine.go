package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// RoomConfig 录制房间配置
type RoomConfig struct {
	Platform string `json:"platform,omitempty"` // douyin | bilibili，空视为 douyin（兼容旧 rooms.json）
	WebRID   string `json:"web_rid"`
	Name     string `json:"name,omitempty"`
	Enabled  bool   `json:"enabled"`
}

// RoomStatus 房间运行状态（供 Web 展示）
type RoomStatus struct {
	Platform   string    `json:"platform,omitempty"`
	Key        string    `json:"key"`
	WebRID     string    `json:"web_rid"`
	Name       string    `json:"name"`
	Enabled    bool      `json:"enabled"`
	IsLive     bool      `json:"is_live"`
	RoomID     string    `json:"room_id"`
	Title      string    `json:"title"`
	Recording  bool      `json:"recording"`
	SessionDir string    `json:"session_dir,omitempty"`
	Danmaku    int64     `json:"danmaku_count"`
	ElapsedSec int       `json:"elapsed_sec"`
	LastCheck  time.Time `json:"last_check"`
	LastError  string    `json:"last_error,omitempty"`
}

// Engine 主引擎
type Engine struct {
	mu          sync.Mutex
	dataDir     string
	cfgPath     string
	roomsPath   string
	cfg         *Config
	rooms       map[string]*roomRuntime
	statusCache map[string]*DouyinState
	encQueue    chan *EncodeJob
	encRunning  bool
	encCurrent  string
	encCancel   context.CancelFunc // 取消当前压制任务的函数（无任务时为 nil）
	encProg     *EncodeProgress    // 当前压制任务的进度信息（供 Web 页面展示，无任务时为 nil）
	history     []HistoryItem      // 录制历史：录制会话结束（原始素材落盘）即写入
	encHistory  []HistoryItem      // 压制历史：压制任务结束（成品生成/失败/取消）时写入
	stopCh      chan struct{}
	hw          *HWInfo
	uiDir       string
	startedAt   time.Time
	// 开播轮询节奏：按平台独立节拍（douyin / bilibili 互不干扰）。
	// 每个平台每 poll_interval 秒只探测一个房间，平台内多个房间按 WebRID 排序轮流查：
	// 2 个抖音房间 → 30 秒转一圈；B 站房间自己按 15 秒节奏，不受抖音房间数影响。
	pollLast map[string]time.Time // 该平台上一次派发探测的时刻
	pollIdx  map[string]int       // 该平台轮转游标（下一个该查的房间下标）
}

type roomRuntime struct {
	cfg            RoomConfig
	session        *RecordingSession
	lastCheck      time.Time
	lastState      *DouyinState
	lastErr        string
	checking       bool
	fetchFailCount int       // 连续获取房间状态失败次数，用于轮询退避（成功后清零）
	fetchFailSince time.Time // 探测退避起始时刻（首次达到退避阈值时记录，恢复时清零），用于日志统计退避持续时长

	// 录制中刷新流地址失败的退避窗口：
	// 10 分钟内累计失败次数，超窗重置。用于判定「平台正在退避，停止本轮取流重试」。
	streamBackoffAt    time.Time
	streamBackoffCount int
}

type HistoryItem struct {
	ID          string `json:"id"` // 历史条目唯一标识（Dir + Name + Start 的组合），供单条删除/定位
	WebRID      string `json:"web_rid"`
	Name        string `json:"name"`
	Dir         string `json:"dir"`
	OrigDir     string `json:"orig_dir"`
	FinalDir    string `json:"final_dir"`
	SourceFile  string `json:"source_file"`
	ASSFile     string `json:"ass_file"`
	OutputFile  string `json:"output_file"`
	SourceRel   string `json:"source_rel,omitempty"`   // 相对录像根目录的路径（前端"打开原素材"用）
	OutputRel   string `json:"output_rel,omitempty"`   // 相对录像根目录的路径（前端"打开成品"用）
	Start       string `json:"start"`
	End         string `json:"end"`
	Duration    int    `json:"duration_sec"`
	Danmaku     int64  `json:"danmaku_count"`
	Source      int64  `json:"source_bytes"`
	Encoded     int64  `json:"encoded_bytes"`
	Status      string `json:"status"`
	EncoderUsed string `json:"encoder_used,omitempty"`
	EncodeError string `json:"encode_error,omitempty"` // 压制失败/取消的原因（供界面展示）
}

// historyID 生成历史条目的唯一标识：Dir + Name + Start（与 addHistory 的去重键一致）。
func historyID(h HistoryItem) string {
	return h.Dir + "|" + h.Name + "|" + h.Start
}

// deleteHistoryFrom 在给定列表里按 ID 删除一条，返回是否删到。
func deleteHistoryFrom(list *[]HistoryItem, id string) bool {
	for i, h := range *list {
		if h.ID == id {
			*list = append((*list)[:i], (*list)[i+1:]...)
			return true
		}
	}
	return false
}

// DeleteHistory 按 ID 删除一条录制历史，返回是否真的删到了。
func (e *Engine) DeleteHistory(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return deleteHistoryFrom(&e.history, id)
}

// ClearHistory 清空全部录制历史，返回清掉的条数。
func (e *Engine) ClearHistory() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.history)
	e.history = nil
	return n
}

// DeleteEncodeHistory 按 ID 删除一条压制历史。
func (e *Engine) DeleteEncodeHistory(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return deleteHistoryFrom(&e.encHistory, id)
}

// ClearEncodeHistory 清空全部压制历史，返回清掉的条数。
func (e *Engine) ClearEncodeHistory() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.encHistory)
	e.encHistory = nil
	return n
}

// PruneMissingHistory 清理「录制历史」里原素材文件已不存在的记录（用户在 NAS 上手动删了文件）。
// 只在调用时做一次文件存在性检查（stat），不常驻轮询，避免频繁访问硬盘。
// 返回清掉的条数。
func (e *Engine) PruneMissingHistory() int {
	root := e.Config().Recording.SavePath
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.history[:0]
	removed := 0
	for _, h := range e.history {
		abs := h.SourceFile
		if abs == "" && h.SourceRel != "" {
			abs = filepath.Join(root, filepath.FromSlash(h.SourceRel))
		}
		// 没有路径的记录（如合并失败的残留）不视为“被删文件”，保留不动
		if abs == "" {
			kept = append(kept, h)
			continue
		}
		if _, err := os.Stat(abs); err != nil {
			removed++
			continue
		}
		kept = append(kept, h)
	}
	e.history = kept
	return removed
}

// PruneMissingEncodeHistory 清理「压制历史」里成品 mp4 已不存在的记录（手动删了文件）。
// 与 PruneMissingHistory 一样只在调用时 stat 一次。
func (e *Engine) PruneMissingEncodeHistory() int {
	root := e.Config().Recording.SavePath
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.encHistory[:0]
	removed := 0
	for _, h := range e.encHistory {
		abs := h.OutputFile
		if abs == "" && h.OutputRel != "" {
			abs = filepath.Join(root, filepath.FromSlash(h.OutputRel))
		}
		// 没有成品路径的记录（如失败/取消）不算“被删文件”，保留不动
		if abs == "" {
			kept = append(kept, h)
			continue
		}
		if _, err := os.Stat(abs); err != nil {
			removed++
			continue
		}
		kept = append(kept, h)
	}
	e.encHistory = kept
	return removed
}

// relUnderRoot 把绝对路径转成相对录像根目录的相对路径（用于前端拼接 /api/debug/file?path=）。
// 不在根目录下时返回空串。
func relUnderRoot(root, abs string) string {
	if abs == "" || root == "" {
		return ""
	}
	cleanRoot := filepath.Clean(root)
	cleanAbs := filepath.Clean(abs)
	rel, err := filepath.Rel(cleanRoot, cleanAbs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

func NewEngine(dataDir, cfgPath string) (*Engine, error) {
	cfg, err := LoadConfig(cfgPath, dataDir)
	if err != nil {
		return nil, err
	}
	SetLogLevel(cfg.Server.LogLevel)
	e := &Engine{
		dataDir:     dataDir,
		cfgPath:     cfgPath,
		roomsPath:   filepath.Join(filepath.Dir(cfgPath), "rooms.json"),
		cfg:         cfg,
		rooms:       map[string]*roomRuntime{},
		statusCache: map[string]*DouyinState{},
		encQueue:    make(chan *EncodeJob, 64),
		stopCh:      make(chan struct{}),
		startedAt:   time.Now(),
		pollLast:    map[string]time.Time{},
		pollIdx:     map[string]int{},
	}
	e.loadRooms()
	e.hw = DetectHW(cfg)
	return e, nil
}

func (e *Engine) Config() *Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

func (e *Engine) loadRooms() {
	data, err := os.ReadFile(e.roomsPath)
	if err != nil {
		return
	}
	var list []RoomConfig
	if err := json.Unmarshal(data, &list); err != nil {
		logWrn("读取任务列表失败 %s: %v", e.roomsPath, err)
		return
	}
	for _, r := range list {
		if r.WebRID == "" {
			continue
		}
		if r.Platform == "" {
			r.Platform = "douyin"
		}
		e.rooms[roomKey(r.Platform, r.WebRID)] = &roomRuntime{cfg: r}
	}
}

func (e *Engine) saveRoomsLocked() {
	list := make([]RoomConfig, 0, len(e.rooms))
	for _, r := range e.rooms {
		list = append(list, r.cfg)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Platform != list[j].Platform {
			return list[i].Platform < list[j].Platform
		}
		return list[i].WebRID < list[j].WebRID
	})
	data, _ := json.MarshalIndent(list, "", "  ")
	tmp := e.roomsPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		logWrn("写入任务列表失败: %v", err)
		return
	}
	_ = os.Rename(tmp, e.roomsPath)
}

// roomKey 房间在内存 map / 接口路径中的唯一键：抖音沿用纯数字（兼容旧数据与旧接口），
// B站使用 "bilibili:<房间号>"。
func roomKey(platform, rid string) string {
	if platform == "bilibili" {
		return "bilibili:" + rid
	}
	return rid
}

// ParseRoomInput 解析用户输入，返回平台与房间号。
// 支持：
//   - https://live.douyin.com/<数字>   或纯数字（≥5 位）→ 抖音
//   - https://live.bilibili.com/<数字>?xxx → B站
//   - bilibili:<数字> / bili:<数字> / b站:<数字> 前缀 → B站
func ParseRoomInput(input string) (platform, rid string) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", ""
	}
	low := strings.ToLower(s)
	if i := strings.Index(low, "live.bilibili.com/"); i >= 0 {
		rest := s[i+len("live.bilibili.com/"):]
		if end := strings.IndexAny(rest, "/?#&"); end >= 0 {
			rest = rest[:end]
		}
		digits := normalizeDigits(rest)
		if len(digits) >= 3 {
			return "bilibili", digits
		}
	}
	for _, p := range []string{"bilibili:", "bili:", "b站:", "b站房号:", "bilibili/"} {
		if strings.HasPrefix(low, p) {
			digits := normalizeDigits(s[len(p):])
			if len(digits) >= 3 {
				return "bilibili", digits
			}
		}
	}
	if strings.Contains(low, "bilibili.com") {
		// 其他 B站链接形式（如 m.bilibili.com/room/xxx）里取房间号
		if idx := strings.Index(low, "/room/"); idx >= 0 {
			digits := normalizeDigits(s[idx+len("/room/"):])
			if len(digits) >= 3 {
				return "bilibili", digits
			}
		}
	}
	return "douyin", ExtractWebRID(s)
}

// AddRoom 添加直播间，支持抖音/B站 链接或房间号。
func (e *Engine) AddRoom(input string) (RoomConfig, error) {
	platform, rid := ParseRoomInput(input)
	if rid == "" {
		return RoomConfig{}, fmt.Errorf("无效的直播间链接或房间号: %s", input)
	}
	key := roomKey(platform, rid)
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.rooms[key]; ok {
		r.cfg.Enabled = true
		e.saveRoomsLocked()
		return r.cfg, nil
	}
	rc := RoomConfig{Platform: platform, WebRID: rid, Enabled: true}
	e.rooms[key] = &roomRuntime{cfg: rc}
	e.saveRoomsLocked()
	return rc, nil
}

func (e *Engine) RemoveRoom(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.rooms[key]; ok {
		if r.session != nil {
			go r.session.Stop("删除任务")
		}
		delete(e.rooms, key)
		e.saveRoomsLocked()
	}
}

func (e *Engine) ToggleRoom(key string, enabled bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.rooms[key]; ok {
		r.cfg.Enabled = enabled
		if !enabled && r.session != nil {
			go r.session.Stop("任务已暂停")
		}
		e.saveRoomsLocked()
	}
}

func ExtractWebRID(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return ""
	}
	// 纯数字
	allDigits := true
	for _, r := range s {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits && len(s) >= 5 {
		return s
	}
	// URL 形式：取 live.douyin.com/<id> 或 "webRID=xxx"
	if i := strings.Index(s, "live.douyin.com/"); i >= 0 {
		rest := s[i+len("live.douyin.com/"):]
		end := strings.IndexAny(rest, "/?#&")
		if end >= 0 {
			rest = rest[:end]
		}
		if rest != "" {
			digits := strings.Builder{}
			for _, r := range rest {
				if r >= '0' && r <= '9' {
					digits.WriteRune(r)
				}
			}
			if digits.Len() >= 5 {
				return digits.String()
			}
		}
	}
	// 分享文案里带数字的房间号
	var best []rune
	var cur []rune
	for _, r := range s {
		if r >= '0' && r <= '9' {
			cur = append(cur, r)
		} else {
			if len(cur) > len(best) {
				best = cur
			}
			cur = nil
		}
	}
	if len(cur) > len(best) {
		best = cur
	}
	if len(best) >= 7 {
		return string(best)
	}
	return ""
}

// UpdateConfig 保存新配置。返回被自动纠正的字段警告列表（供界面提示）与错误。
// 录制目录不可写时拒绝保存——避免录制运行时才暴露“写不进文件”的错误。
func (e *Engine) UpdateConfig(newCfg *Config) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	warnings := normalizeConfig(newCfg, e.dataDir)
	if err := os.MkdirAll(newCfg.Recording.SavePath, 0o755); err != nil {
		return warnings, fmt.Errorf("录制目录不可用 %s: %w", newCfg.Recording.SavePath, err)
	}
	if err := SaveConfig(e.cfgPath, newCfg); err != nil {
		return warnings, err
	}
	e.cfg = newCfg
	SetLogLevel(newCfg.Server.LogLevel)
	logDebug("[配置] 已保存到 %s 日志级别=%s 轮询=%ds 编码器=%s crf=%d preset=%s",
		e.cfgPath, currentLogLevel(), newCfg.Recording.PollInterval, newCfg.Encoding.Codec, newCfg.Encoding.CRF, newCfg.Encoding.Preset)
	for _, w := range warnings {
		logWrn("[配置] %s", w)
	}
	return warnings, nil
}

// Run 启动引擎主循环
func (e *Engine) Run(ctx context.Context) {
	go e.encodeWorker()
	if err := os.MkdirAll(e.rootSavePath(), 0o755); err != nil {
		logWrn("创建录制目录失败: %v", err)
	}
	logInf("引擎已启动 version=%s 监听=%s:%d 录制目录=%s 编码器=%s 日志级别=%s",
		appVersion, e.Config().Server.Host, e.Config().Server.Port, e.rootSavePath(), e.hw.Describe(), currentLogLevel())
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	// 空闲内存回收：每 30 秒看一次，完全没有录制/压制任务时把堆内存还给操作系统
	idleTicker := time.NewTicker(30 * time.Second)
	defer idleTicker.Stop()
	// 状态快照：每 10 分钟记一条汇总（各房间状态、内存、磁盘、压制队列、运行时长），
	// 用于事后看长周期趋势（一天 144 行），不依赖逐次探测日志。
	snapTicker := time.NewTicker(10 * time.Minute)
	defer snapTicker.Stop()
	e.logSnapshot("启动")
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.tick()
		case <-idleTicker.C:
			if e.isIdle() {
				releaseOSMemory()
			}
		case <-snapTicker.C:
			e.logSnapshot("定时")
		}
	}
}

// logSnapshot 输出一条运行状态快照（[快照] 前缀，INF 级别）。
// 内容：运行时长、内存（RSS/堆/协程数）、磁盘余量、压制队列与当前任务、每个房间的开播/录制/退避状态。
func (e *Engine) logSnapshot(tag string) {
	if !logEnabled("INF") {
		return
	}
	mi := readMemoryInfo()
	free, _ := freeDiskGB(e.rootSavePath())
	e.mu.Lock()
	encRunning := e.encRunning
	encCurrent := e.encCurrent
	queueLen := len(e.encQueue)
	encProg := e.encProg
	rooms := make([]*roomRuntime, 0, len(e.rooms))
	for _, r := range e.rooms {
		rooms = append(rooms, r)
	}
	e.mu.Unlock()
	sort.Slice(rooms, func(i, j int) bool { return rooms[i].cfg.WebRID < rooms[j].cfg.WebRID })
	parts := make([]string, 0, len(rooms))
	for _, r := range rooms {
		state := "未开播"
		if r.lastState == nil {
			state = "未探测"
		} else if r.lastState.IsLive {
			state = "直播中"
		}
		rec := ""
		if r.session != nil {
			rec = fmt.Sprintf(" 录制中(%ds,弹幕%d)", int(time.Since(r.session.startedAt).Seconds()), r.session.DanmakuCount())
		}
		backoff := ""
		if r.fetchFailCount > 0 {
			backoff = fmt.Sprintf(" 连续失败%d", r.fetchFailCount)
		}
		enabled := ""
		if !r.cfg.Enabled {
			enabled = " 已暂停"
		}
		errStr := ""
		if r.lastErr != "" {
			errStr = " err=" + r.lastErr
		}
		parts = append(parts, fmt.Sprintf("%s:%s%s%s%s%s", roomKey(r.cfg.Platform, r.cfg.WebRID), state, rec, backoff, enabled, errStr))
	}
	roomText := "无房间"
	if len(parts) > 0 {
		roomText = strings.Join(parts, " | ")
	}
	encText := "空闲"
	if encRunning {
		who := encCurrent
		if encProg != nil && encProg.OutputFile != "" {
			who = encProg.OutputFile
		}
		encText = "压制中 " + who
	} else if queueLen > 0 {
		encText = fmt.Sprintf("排队 %d", queueLen)
	}
	logInf("[快照] %s uptime=%s rss=%.1fMB heap=%.1fMB goroutines=%d memlimit=%.0fMB disk=%.1fGB enc=%s 房间=[%s]",
		tag, (time.Since(e.startedAt)).Truncate(time.Second), mi.RSSMB, mi.HeapAllocMB, mi.Goroutines, mi.MemLimitMB, free, encText, roomText)
}

// isIdle 当前是否有录制中的会话或在排队的压制任务
func (e *Engine) isIdle() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.encRunning || len(e.encQueue) > 0 {
		return false
	}
	for _, r := range e.rooms {
		if r.session != nil {
			return false
		}
	}
	return true
}

func (e *Engine) Stop() {
	close(e.stopCh)
}

func (e *Engine) rootSavePath() string {
	return e.Config().Recording.SavePath
}

// pollPlatforms 平台轮询的固定处理顺序（抖音、B站）。
var pollPlatforms = []string{"douyin", "bilibili"}

// tick 每 2 秒被调用一次，做两件事：
//  1. 检查所有录制中的会话是否已结束（收尾）；
//  2. 开播探测：每个平台各自一个 PollInterval 节拍，每拍只探测该平台的一个房间，
//     平台内多个房间按房间号排序轮流查（2 个抖音房间 = 30 秒转一圈），
//     抖音与 B站的探测互不干扰（各自计时、各自轮转）。
func (e *Engine) tick() {
	e.mu.Lock()
	cfg := e.cfg
	byPlatform := map[string][]*roomRuntime{}
	for _, r := range e.rooms {
		p := r.cfg.Platform
		if p == "" {
			p = "douyin"
		}
		byPlatform[p] = append(byPlatform[p], r)
	}
	e.mu.Unlock()

	// 录制中的会话：会话已结束则清空，腾出房间参与后续轮询
	for _, rooms := range byPlatform {
		for _, r := range rooms {
			if r.cfg.Enabled && r.session != nil && r.session.Finished() {
				r.session = nil
			}
		}
	}

	now := time.Now()
	base := time.Duration(cfg.Recording.PollInterval) * time.Second
	for _, p := range pollPlatforms {
		rooms := byPlatform[p]
		if len(rooms) == 0 {
			continue
		}
		// 平台节拍：距该平台上一次派发不足 PollInterval 就跳过（同平台房间轮流查，
		// 每拍只查一个房间，天然错开，不需要再加随机抖动）
		if last := e.pollLast[p]; !last.IsZero() && now.Sub(last) < base {
			continue
		}
		// 稳定顺序：按房间号排序，轮转顺序可预测
		sort.Slice(rooms, func(i, j int) bool { return rooms[i].cfg.WebRID < rooms[j].cfg.WebRID })
		n := len(rooms)
		start := e.pollIdx[p] % n
		picked := -1
		for i := 0; i < n; i++ {
			idx := (start + i) % n
			r := rooms[idx]
			if !r.cfg.Enabled || r.session != nil || r.checking {
				continue
			}
			// 该房间处于失败退避窗口（连续失败 ≥3 次会指数拉长）时跳过，顺延给下一个房间；
			// 正常轮询的间隔由平台节拍统一控制，这里不再重复判断。
			if r.fetchFailCount >= 3 && now.Sub(r.lastCheck) < e.pollIntervalFor(r) {
				continue
			}
			picked = idx
			break
		}
		if picked < 0 {
			logDebug("[轮询] %s 本拍无可探测房间（共 %d 个，均在录制/检测中/退避期）", platformName(p), n)
			continue // 本拍没有可探测的房间（都在录制/检测中/退避期）
		}
		e.pollLast[p] = now
		e.pollIdx[p] = (picked + 1) % n
		r := rooms[picked]
		r.checking = true
		r.lastCheck = now
		logDebug("[轮询] %s 派发探测 room=%s（轮转 %d/%d）", platformName(p), r.cfg.WebRID, picked+1, n)
		go e.probeRoom(r, cfg)
	}
}

// probeRoom 探测单个直播间并在开播时触发录制（由 tick 在独立 goroutine 中启动）。
func (e *Engine) probeRoom(rt *roomRuntime, c *Config) {
	defer func() { rt.checking = false }()
	st, err := fetchRoomState(rt.cfg.Platform, rt.cfg.WebRID, c.platformCookie(rt.cfg.Platform))
	if err != nil && st == nil {
		rt.fetchFailCount++
		rt.lastErr = err.Error()
		if rt.fetchFailCount >= 3 {
			if rt.fetchFailSince.IsZero() {
				rt.fetchFailSince = time.Now()
			}
			logWrn("查询直播间连续失败 %d 次，已降低轮询频率（%ds）room=%s(%s): %v", rt.fetchFailCount, int(e.pollIntervalFor(rt).Seconds()), rt.cfg.WebRID, platformName(rt.cfg.Platform), err)
		} else {
			logWrn("查询直播间失败 room=%s(%s): %v", rt.cfg.WebRID, platformName(rt.cfg.Platform), err)
		}
		return
	}
	// 成功拿到状态：若此前处于退避（连续失败≥3），打一条恢复日志说明退避持续了多久
	if rt.fetchFailCount >= 3 {
		dur := time.Since(rt.fetchFailSince).Truncate(time.Second)
		logWrn("探测恢复正常 room=%s(%s)：连续失败 %d 次触发退避，退避持续 %v 后成功获取状态，恢复 %ds 轮询",
			rt.cfg.WebRID, platformName(rt.cfg.Platform), rt.fetchFailCount, dur, e.cfg.Recording.PollInterval)
	}
	rt.fetchFailCount = 0 // 成功拿到状态，重置退避计数
	rt.fetchFailSince = time.Time{}
	rt.lastState = st
	logDebug("[探测] room=%s(%s) live=%v nick=%s", rt.cfg.WebRID, platformName(rt.cfg.Platform), st.IsLive, st.Nickname)
	if err != nil {
		rt.lastErr = err.Error()
	} else if st != nil && st.IsLive {
		rt.lastErr = ""
	}
	if st == nil || !st.IsLive {
		return
	}
	e.maybeStartRecording(rt, st, c)
}

// pollIntervalFor 返回该房间的实际轮询间隔：正常用 PollInterval；
// 连续获取失败 3 次及以上时线性拉长（失败次数 × 基础间隔，上限 5 分钟），
// 退避规则：线性退避 min(n×base, 5min)；成功获取一次后计数清零，间隔立即恢复正常。
func (e *Engine) pollIntervalFor(r *roomRuntime) time.Duration {
	base := time.Duration(e.cfg.Recording.PollInterval) * time.Second
	if r.fetchFailCount < 3 {
		return base
	}
	d := base * time.Duration(r.fetchFailCount)
	if d >= 5*time.Minute {
		return 5 * time.Minute
	}
	return d
}

// noteStreamBackoff 记录一次「录制中刷新流地址失败」：
// 10 分钟窗口内累计次数，超窗重置为 1。
// 返回累计次数与是否应停止本轮取流重试（≥3 次进入退避）。
func (r *roomRuntime) noteStreamBackoff(now time.Time) (int, bool) {
	if r.streamBackoffAt.IsZero() || now.Sub(r.streamBackoffAt) > 10*time.Minute {
		r.streamBackoffAt = now
		r.streamBackoffCount = 1
	} else {
		r.streamBackoffCount++
	}
	return r.streamBackoffCount, r.streamBackoffCount >= 3
}

// resetStreamBackoff 成功取到流地址后重置取流退避计数。
// 若此前处于退避（窗口内失败≥3次），打一条恢复日志（日常级别可见、写入磁盘文件）。
func (r *roomRuntime) resetStreamBackoff() {
	if r.streamBackoffCount >= 3 {
		logWrn("取流退避恢复 room=%s：10分钟窗口内失败 %d 次触发退避，现已成功取流，恢复正常刷新", r.cfg.WebRID, r.streamBackoffCount)
	}
	r.streamBackoffAt = time.Time{}
	r.streamBackoffCount = 0
}

func (e *Engine) maybeStartRecording(rt *roomRuntime, st *DouyinState, cfg *Config) {
	if free, err := freeDiskGB(e.rootSavePath()); err == nil {
		if free < float64(cfg.Recording.DiskSpaceLimit) {
			rt.lastErr = fmt.Sprintf("磁盘剩余 %.1fGB 低于保留阈值 %dGB，暂不开始录制", free, cfg.Recording.DiskSpaceLimit)
			logWrn("[磁盘保护] %s", rt.lastErr)
			return
		}
	}
	e.mu.Lock()
	if rt.session != nil {
		e.mu.Unlock()
		logDebug("[开录判断] room=%s 已有录制会话，跳过", rt.cfg.WebRID)
		return
	}
	// 统计并发录制数
	active := 0
	for _, other := range e.rooms {
		if other.session != nil {
			active++
		}
	}
	if active >= cfg.Recording.MaxConcurrent {
		e.mu.Unlock()
		logWrn("并发录制已达上限 %d，跳过 %s", cfg.Recording.MaxConcurrent, rt.cfg.WebRID)
		return
	}
	sess, err := NewRecordingSession(e, rt, st, cfg)
	if err != nil {
		e.mu.Unlock()
		rt.lastErr = err.Error()
		logErr("创建录制会话失败 room=%s: %v", rt.cfg.WebRID, err)
		return
	}
	rt.session = sess
	e.mu.Unlock()
	logDebug("[开录判断] room=%s 满足开录条件，创建会话 orig=%s", rt.cfg.WebRID, sess.origDir)
	sess.Start()
}

// ---------------- 编码队列与历史 ----------------

type EncodeJob struct {
	SessionDir string
	Meta       *SessionMeta
}

func (e *Engine) enqueueEncode(job *EncodeJob) {
	select {
	case e.encQueue <- job:
		logDebug("[压制队列] 入队 session=%s 当前排队=%d", job.SessionDir, len(e.encQueue))
	default:
		logErr("编码队列已满，丢弃任务 %s", job.SessionDir)
	}
}

// encodeWorker 单协程串行消费压制队列。
// 每次压制都带独立的可取消 context 和进度快照（e.encProg），供 Web 页面展示和取消。
func (e *Engine) encodeWorker() {
	for {
		select {
		case <-e.stopCh:
			return
		case job := <-e.encQueue:
			e.runEncodeJob(job)
		}
	}
}

// runEncodeJob 执行一个压制任务，期间维护 e.encRunning / e.encCurrent / e.encCancel / e.encProg。
func (e *Engine) runEncodeJob(job *EncodeJob) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	e.mu.Lock()
	e.encRunning = true
	e.encCurrent = job.SessionDir
	e.encCancel = cancel
	e.encProg = &EncodeProgress{
		SessionDir:  job.SessionDir,
		Dir:         job.Meta.Dir,
		Name:        job.Meta.Nickname,
		Title:       job.Meta.Title,
		Phase:       "prepare", // 准备阶段：定位源文件、探测、生成弹幕 ASS
		StartedAt:   started.Format(time.RFC3339),
		SourceBytes: job.Meta.SourceBytes,
		Cancelable:  true,
	}
	e.mu.Unlock()

	logInf("开始压制 %s", job.Meta.Dir)
	upd := func(fn func(*EncodeProgress)) {
		e.mu.Lock()
		if e.encProg != nil {
			fn(e.encProg)
		}
		e.mu.Unlock()
	}
	err := runEncodeCtx(ctx, e, job, upd)
	switch {
	case errors.Is(err, errEncodeCanceled):
		logWrn("压制已取消 %s", job.Meta.Dir)
		job.Meta.EncodeStatus = "canceled"
		job.Meta.EncodeError = "用户取消"
	case err != nil:
		logErr("压制失败 %s: %v", job.Meta.Dir, err)
		job.Meta.EncodeStatus = "failed"
		job.Meta.EncodeError = err.Error()
	default:
		job.Meta.EncodeStatus = "done"
	}
	saveMeta(job.SessionDir, job.Meta)
	e.addEncodeHistory(job.Meta)
	e.mu.Lock()
	e.encRunning = false
	e.encCurrent = ""
	e.encCancel = nil
	e.encProg = nil
	e.mu.Unlock()
	logInf("压制结束 %s status=%s", job.Meta.Dir, job.Meta.EncodeStatus)
}

// CancelEncode 取消当前正在进行的压制任务；clearQueue=true 时同时清空排队中的压制任务。
// 返回是否真的取消了正在跑的 ffmpeg，以及清掉的排队任务数。
// 取消只是给 ffmpeg 发终止信号并删除未写完的成品 mp4，原始素材 .ts 与 .ass 不动。
func (e *Engine) CancelEncode(clearQueue bool) (bool, int) {
	e.mu.Lock()
	canceled := false
	if e.encCancel != nil {
		e.encCancel()
		e.encCancel = nil
		canceled = true
	}
	var queuedMetas []*SessionMeta
	cleared := 0
	if clearQueue {
		for {
			select {
			case job := <-e.encQueue:
				job.Meta.EncodeStatus = "canceled"
				job.Meta.EncodeError = "用户取消"
				saveMeta(job.SessionDir, job.Meta)
				queuedMetas = append(queuedMetas, job.Meta)
				cleared++
			default:
				goto doneQueue
			}
		}
	}
doneQueue:
	e.mu.Unlock()
	for _, m := range queuedMetas {
		logWrn("已取消排队中的压制任务 %s", m.Dir)
		e.addEncodeHistory(m)
	}
	return canceled, cleared
}

// EncodeSnapshot 返回当前压制任务的进度副本（含已用秒数、排队数），无任务时返回 nil。
func (e *Engine) EncodeSnapshot() *EncodeProgress {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.encProg == nil {
		return nil
	}
	cp := *e.encProg
	cp.Queued = len(e.encQueue)
	if t, err := time.Parse(time.RFC3339, cp.StartedAt); err == nil {
		cp.ElapsedSec = int(time.Since(t).Seconds())
	}
	return &cp
}

// addHistory 写入「录制历史」（录制会话结束、原始素材落盘时调用）。
// 只记录原始素材相关信息；压制结果走 addEncodeHistory。
func (e *Engine) addHistory(m *SessionMeta) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item := HistoryItem{
		WebRID:      m.WebRID,
		Name:        m.Nickname,
		Dir:         m.Dir,
		OrigDir:     m.OrigDir,
		FinalDir:    m.FinalDir,
		SourceFile:  m.SourceFile,
		ASSFile:     m.ASSFile,
		OutputFile:  m.OutputFile,
		Start:       m.Start,
		End:         m.End,
		Duration:    int(m.DurationSec),
		Danmaku:     m.DanmakuCount,
		Source:      m.SourceBytes,
		Encoded:     m.EncodedBytes,
		Status:      m.EncodeStatus,
		EncoderUsed: m.EncoderUsed,
		EncodeError: m.EncodeError,
	}
	// 填 ID 与相对录像根目录的路径（前端用于删除定位 / 打开文件）
	item.ID = historyID(item)
	root := e.cfg.Recording.SavePath
	item.SourceRel = relUnderRoot(root, m.SourceFile)
	item.OutputRel = relUnderRoot(root, m.OutputFile)
	// 同一主播目录下会有多场录制（去掉日期目录后 Dir 相同），
	// 用文件名前缀 Name（含 日期_时间）作为唯一键，避免历史记录互相覆盖。
	for i, h := range e.history {
		if h.Dir == item.Dir && h.Name == item.Name && h.Start == item.Start {
			e.history[i] = item
			return
		}
	}
	e.history = append(e.history, item)
	if len(e.history) > 200 {
		e.history = e.history[len(e.history)-200:]
	}
}

// addEncodeHistory 写入「压制历史」（压制任务结束：完成/失败/取消时调用）。
func (e *Engine) addEncodeHistory(m *SessionMeta) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item := HistoryItem{
		WebRID:      m.WebRID,
		Name:        m.Nickname,
		Dir:         m.Dir,
		OrigDir:     m.OrigDir,
		FinalDir:    m.FinalDir,
		SourceFile:  m.SourceFile,
		ASSFile:     m.ASSFile,
		OutputFile:  m.OutputFile,
		Start:       m.Start,
		End:         m.End,
		Duration:    int(m.DurationSec),
		Danmaku:     m.DanmakuCount,
		Source:      m.SourceBytes,
		Encoded:     m.EncodedBytes,
		Status:      m.EncodeStatus,
		EncoderUsed: m.EncoderUsed,
		EncodeError: m.EncodeError,
	}
	item.ID = historyID(item)
	root := e.cfg.Recording.SavePath
	item.SourceRel = relUnderRoot(root, m.SourceFile)
	item.OutputRel = relUnderRoot(root, m.OutputFile)
	for i, h := range e.encHistory {
		if h.Dir == item.Dir && h.Name == item.Name && h.Start == item.Start {
			e.encHistory[i] = item
			return
		}
	}
	e.encHistory = append(e.encHistory, item)
	if len(e.encHistory) > 200 {
		e.encHistory = e.encHistory[len(e.encHistory)-200:]
	}
}

// RoomsStatus 返回房间状态列表
func (e *Engine) RoomsStatus() []RoomStatus {
	e.mu.Lock()
	cfg := e.cfg
	rooms := make([]*roomRuntime, 0, len(e.rooms))
	for _, r := range e.rooms {
		rooms = append(rooms, r)
	}
	e.mu.Unlock()
	out := make([]RoomStatus, 0, len(rooms))
	for _, r := range rooms {
		rs := RoomStatus{
			Platform:  r.cfg.Platform,
			Key:       roomKey(r.cfg.Platform, r.cfg.WebRID),
			WebRID:    r.cfg.WebRID,
			Name:      r.cfg.Name,
			Enabled:   r.cfg.Enabled,
			LastCheck: r.lastCheck,
			LastError: r.lastErr,
		}
		if st := r.lastState; st != nil {
			rs.IsLive = st.IsLive
			rs.RoomID = st.RoomID
			rs.Title = st.Title
			if rs.Name == "" {
				rs.Name = st.Nickname
			}
		}
		if r.session != nil {
			rs.Recording = true
			rs.SessionDir = r.session.dir
			rs.Danmaku = r.session.DanmakuCount()
			rs.ElapsedSec = int(time.Since(r.session.startedAt).Seconds())
		}
		out = append(out, rs)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Platform != out[j].Platform {
			return out[i].Platform < out[j].Platform
		}
		return out[i].WebRID < out[j].WebRID
	})
	_ = cfg
	return out
}

// CheckRoomNow 立即探测某个直播间（按房间 key 或输入内容识别平台）
func (e *Engine) CheckRoomNow(key string) (*DouyinState, error) {
	cfg := e.Config()
	platform, rid := ParseRoomInput(key)
	if rid == "" {
		// 兼容旧的房间 key 形式（如 bilibili:123）
		if i := strings.Index(key, ":"); i > 0 {
			platform = key[:i]
			rid = key[i+1:]
		} else {
			rid = key
		}
	}
	return fetchRoomState(platform, rid, cfg.platformCookie(platform))
}

// History 返回最近录制历史
func (e *Engine) History() []HistoryItem {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]HistoryItem, len(e.history))
	copy(out, e.history)
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	return out
}

// EncodeHistory 返回最近压制历史
func (e *Engine) EncodeHistory() []HistoryItem {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]HistoryItem, len(e.encHistory))
	copy(out, e.encHistory)
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	return out
}

// State 供 /api/status 使用
type EngineStatus struct {
	Version     string       `json:"version"`
	StartedAt   string       `json:"started_at"`
	UptimeSec   int          `json:"uptime_sec"`
	SavePath    string       `json:"save_path"`
	DiskFreeGB  float64      `json:"disk_free_gb"`
	Encoder     string       `json:"encoder"`
	HWAvailable bool         `json:"hw_available"`
	Rooms       []RoomStatus `json:"rooms"`
	Encoding    bool         `json:"encoding"`
	EncCurrent  string       `json:"encode_current"`
	QueueLen    int          `json:"queue_len"`
	EncProgress *EncodeProgress `json:"encode_progress,omitempty"` // 当前压制的实时进度（无任务时省略）
}

func (e *Engine) Status() EngineStatus {
	st := EngineStatus{
		Version:     appVersion,
		StartedAt:   e.startedAt.Format(time.RFC3339),
		UptimeSec:   int(time.Since(e.startedAt).Seconds()),
		SavePath:    e.Config().Recording.SavePath,
		Encoder:     e.hw.Describe(),
		HWAvailable: e.hw.VideoVAAPI || e.hw.VideoQSV,
		Rooms:       e.RoomsStatus(),
		QueueLen:    len(e.encQueue),
	}
	if free, err := freeDiskGB(st.SavePath); err == nil {
		st.DiskFreeGB = free
	}
	e.mu.Lock()
	st.Encoding = e.encRunning
	st.EncCurrent = e.encCurrent
	e.mu.Unlock()
	st.EncProgress = e.EncodeSnapshot()
	return st
}
