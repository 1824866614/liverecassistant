package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 录像目录布局（尽量浅，录像文件夹内只放 .ts/.mp4/.ass 三种文件）：
//
// /data/recordings/<主播>/
//	├── 原始素材/<主播>_<日期_时间>.ts      录制原始流（多分段会先合并成这一个 .ts）
//	├── 原始素材/<主播>_<日期_时间>.ass     弹幕字幕
//	├── 压制成品/<主播>_<日期_时间>_encoded.mp4
//	└── 暂存分段/<主播>_<日期_时间>_partNN.ts  录制期间的分段文件，录完合并成 .ts 后自动清除
//
// 三个目录名按拼音/码点排序均为：压制成品 < 原始素材 < 暂存分段。
// 文件名里自带日期时间，不再按日期建子目录（v1.2.15 起）。
// 元数据与弹幕日志不放录像目录，单独放 /data/sessions/<主播>/<日期>/<时间>/：
//	meta.json、danmaku.jsonl

// partsDirName 录制期间分段文件暂存目录名（排序在「压制成品」「原始素材」之后）。
const partsDirName = "暂存分段"

// SessionMeta 一次录制会话的元数据（落盘在 /data/sessions/.../meta.json）
type SessionMeta struct {
	Dir          string  `json:"dir"`       // 该会话在录像目录下的主播目录（用于展示）
	Name         string  `json:"name"`      // 文件名前缀：<主播>_<日期_时间>
	OrigDir      string  `json:"orig_dir"`  // 原始素材目录
	FinalDir     string  `json:"final_dir"` // 压制成品目录
	PartsDir     string  `json:"parts_dir,omitempty"` // 分段暂存目录（录制中）
	MetaDir      string  `json:"meta_dir"`  // 元数据/弹幕日志目录
	Platform     string  `json:"platform,omitempty"` // douyin | bilibili
	WebRID       string  `json:"web_rid"`
	RoomID       string  `json:"room_id"`
	Nickname     string  `json:"nickname"`
	Title        string  `json:"title"`
	Start        string  `json:"start"`
	End          string  `json:"end"`
	DurationSec  float64 `json:"duration_sec"`
	DanmakuCount int64   `json:"danmaku_count"`
	SourceBytes  int64   `json:"source_bytes"`
	EncodedBytes int64   `json:"encoded_bytes"`
	Parts        int     `json:"parts"`
	EncodeStatus string  `json:"encode_status"` // pending | done | failed | skipped
	EncodeError  string  `json:"encode_error,omitempty"`
	EncoderUsed  string  `json:"encoder_used,omitempty"`
	OutputFile   string  `json:"output_file,omitempty"`
	SourceFile   string  `json:"source_file,omitempty"`
	ASSFile      string  `json:"ass_file,omitempty"`
	// 编码分段（录制期间源流换编码时按编码拆开）用的弹幕时间窗口：
	// 本段素材在整场录制里的起止秒数；DanmakuOffset>0 或 DanmakuUntil>0 时，
	// 压制只取该窗口内的弹幕并把时间轴平移到本段起点。
	DanmakuOffset float64 `json:"danmaku_offset,omitempty"`
	DanmakuUntil  float64 `json:"danmaku_until,omitempty"`
}

func saveMeta(dir string, m *SessionMeta) {
	data := mustJSON(m)
	tmp := filepath.Join(dir, "meta.json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(dir, "meta.json"))
}

func loadMeta(dir string) (*SessionMeta, error) {
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var m SessionMeta
	if err := jsonUnmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// newDanmakuFn 便于测试注入模拟弹幕实现
var newDanmakuFn = NewDanmakuCollector

// platformLabel 平台短标签，用于日志与房间标识
func platformLabel(platform string) string {
	if platform == "bilibili" {
		return "B站"
	}
	return "抖音"
}

// RecordingSession 一个直播间的单次录制会话
type RecordingSession struct {
	engine    *Engine
	rt        *roomRuntime
	state     *DouyinState
	cfg       *Config
	dir       string // 录像主播目录（展示用）
	origDir   string
	finalDir  string
	partsDir  string // 分段暂存目录（录制期间分段写这里，合并后清空）
	metaDir   string
	name      string
	startedAt time.Time
	meta      *SessionMeta
	parts     []string
	dm        *DanmakuCollector
	dmFile    string

	mu        sync.Mutex
	stopped   bool
	stopReas  string
	finished  bool
	curFF     *exec.Cmd
	dmCount   int64
	curState  *DouyinState // 最新已知房间状态（供弹幕采集器复用，避免重复请求平台接口）
}

// currentState 返回录制会话当前已知的房间状态；会话已结束或尚无状态时返回 nil。
func (s *RecordingSession) currentState() *DouyinState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished || s.stopped {
		return nil
	}
	return s.curState
}

// updateState 记录最新房间状态（录制主循环每次刷新流地址后调用）。
func (s *RecordingSession) updateState(st *DouyinState) {
	if st == nil {
		return
	}
	s.mu.Lock()
	s.curState = st
	s.mu.Unlock()
}

func NewRecordingSession(e *Engine, rt *roomRuntime, st *DouyinState, cfg *Config) (*RecordingSession, error) {
	nick := st.Nickname
	if nick == "" {
		nick = rt.cfg.Name
	}
	if nick == "" {
		nick = "直播间" + rt.cfg.WebRID
	}
	nick = sanitizeName(nick)
	now := time.Now()
	dateStr := now.Format("2006-01-02")
	timeStr := now.Format("15-04-05")
	// 录像目录只到主播这一层：原始素材/、压制成品/、暂存分段/ 直接放在主播目录下。
	// 文件名自带日期时间（<主播>_<日期>_<时间>），不再按日期建子目录。
	// 录制过程中的分段文件写在 暂存分段/，会话结束时合并成一个 .ts 放进 原始素材/ 并清掉分段。
	nickDir := filepath.Join(cfg.Recording.SavePath, nick)
	origDir := filepath.Join(nickDir, "原始素材")
	finalDir := filepath.Join(nickDir, "压制成品")
	partsDir := filepath.Join(nickDir, partsDirName)
	metaDir := filepath.Join(e.dataDir, "sessions", nick, dateStr, timeStr)
	for _, d := range []string{origDir, finalDir, partsDir, metaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	name := fmt.Sprintf("%s_%s_%s", nick, dateStr, timeStr)
	// 同名冲突时追加序号（同一秒重复开录）
	for i := 1; fileExists(filepath.Join(partsDir, name+"_part01.ts")) || fileExists(filepath.Join(origDir, name+".ts")); i++ {
		name = fmt.Sprintf("%s_%s_%s_%d", nick, dateStr, timeStr, i)
	}
	s := &RecordingSession{
		engine:    e,
		rt:        rt,
		state:     st,
		cfg:       cfg,
		dir:       nickDir,
		origDir:   origDir,
		finalDir:  finalDir,
		partsDir:  partsDir,
		metaDir:   metaDir,
		name:      name,
		startedAt: now,
		dmFile:    filepath.Join(metaDir, "danmaku.jsonl"),
		meta: &SessionMeta{
			Dir:          nickDir,
			Name:         name,
			OrigDir:      origDir,
			FinalDir:     finalDir,
			PartsDir:     partsDir,
			MetaDir:      metaDir,
			Platform:     rt.cfg.Platform,
			WebRID:       rt.cfg.WebRID,
			RoomID:       st.RoomID,
			Nickname:     nick,
			Title:        st.Title,
			Start:        now.Format(time.RFC3339),
			EncodeStatus: "pending",
		},
	}
	return s, nil
}

func (s *RecordingSession) DanmakuCount() int64 {
	if s.dm != nil {
		return s.dm.Count()
	}
	return 0
}

func (s *RecordingSession) Finished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finished
}

func (s *RecordingSession) Start() {
	logInf("[开始录制] %s room=%s name=%s title=%s orig=%s", platformLabel(s.rt.cfg.Platform), s.rt.cfg.WebRID, s.meta.Nickname, s.meta.Title, s.origDir)
	s.updateState(s.state)
	dm, err := newDanmakuFn(s.rt.cfg.Platform, s.rt.cfg.WebRID, s.cfg.platformCookie(s.rt.cfg.Platform), s.cfg.Danmaku, s.dmFile, s.startedAt)
	if err != nil {
		logWrn("弹幕采集启动失败: %v", err)
	} else {
		// 把录制会话的本地状态提供给弹幕采集器：它查开播状态/room_id 时优先读这里，
		// 不再重复请求平台接口，也不会被接口瞬时「未开播」抖动影响。
		dm.setStateFn(s.currentState)
		s.dm = dm
		logDebug("[弹幕] 采集器已创建 room=%s room_id=%s jsonl=%s", s.rt.cfg.WebRID, s.meta.RoomID, s.dmFile)
	}
	go s.run()
}

func (s *RecordingSession) Stop(reason string) {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		s.stopReas = reason
	}
	cmd := s.curFF
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(sigTERM)
	}
}

func (s *RecordingSession) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *RecordingSession) shouldEnd() bool {
	if s.isStopped() {
		return true
	}
	// 房间被删除或暂停
	key := roomKey(s.rt.cfg.Platform, s.rt.cfg.WebRID)
	s.engine.mu.Lock()
	r, ok := s.engine.rooms[key]
	enabled := ok && r.cfg.Enabled
	s.engine.mu.Unlock()
	if !ok || !enabled {
		return true
	}
	return false
}

// sleepStop 可被停止信号打断的等待；返回 false 表示已停止。
func (s *RecordingSession) sleepStop(d time.Duration) bool {
	if s.isStopped() {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-t.C:
			return !s.isStopped()
		case <-tick.C:
			if s.isStopped() {
				return false
			}
		}
	}
}

// refreshStreamWithRetry 刷新直播状态与流地址：失败时 5 秒重试，最多 3 次
// 日志会打出「获取流地址失败(%d/%d)，5s后重试」与「已达到最大重试次数」。
// 连续耗尽重试会记入 10 分钟窗口退避计数；达到退避阈值时提示「平台正在退避，停止本轮取流重试，返回监控」。
func (s *RecordingSession) refreshStreamWithRetry() (*DouyinState, bool) {
	const maxTry = 3
	for i := 1; i <= maxTry; i++ {
		if s.isStopped() {
			return nil, false
		}
		st, err := fetchRoomState(s.rt.cfg.Platform, s.rt.cfg.WebRID, s.cfg.platformCookie(s.rt.cfg.Platform))
		if err == nil && st != nil {
			if !st.IsLive {
				logInf("[%s] 已下播，结束录制", s.meta.Nickname)
				return nil, false
			}
			s.rt.resetStreamBackoff()
			return st, true
		}
		reason := "状态未知"
		if err != nil {
			reason = err.Error()
		}
		if i < maxTry {
			logWrn("⚠ [%s] %s 获取流地址失败(%d/%d)，5s后重试: %s",
				platformLabel(s.rt.cfg.Platform), s.meta.Nickname, i, maxTry, reason)
			if !s.sleepStop(5 * time.Second) {
				return nil, false
			}
			continue
		}
		logWrn("获取流地址失败，已达到最大重试次数 room=%s（%d/%d）: %s", s.rt.cfg.WebRID, i, maxTry, reason)
	}
	cnt, backoff := s.rt.noteStreamBackoff(time.Now())
	if backoff {
		logWrn("平台正在退避，停止本轮取流重试，返回监控 room=%s（10分钟内失败 %d 次）", s.rt.cfg.WebRID, cnt)
	} else {
		logInf("取流刷新失败，本轮结束等待下一轮轮询 room=%s（10分钟内失败 %d 次）", s.rt.cfg.WebRID, cnt)
	}
	return nil, false
}

// run 录制主循环：分段拉流，直到下播或停止。
func (s *RecordingSession) run() {
	defer s.finish()
	cfg := s.cfg
	partIdx := 0
	lastState := s.state
	splitSec := effectiveSplitDuration(cfg.Recording.SplitDuration)
	consecutiveEmpty := 0       // 连续空分段计数，达到阈值则结束本次录制（防空转死循环）
	consecutiveCorrupt := 0     // 连续「码流损坏」分段计数
	for {
		if s.shouldEnd() {
			break
		}
		url := lastState.StreamURL
		if url == "" {
			break
		}
		partIdx++
		partPath := filepath.Join(s.partsDir, fmt.Sprintf("%s_part%02d.ts", s.name, partIdx))
		maxPartDur := time.Duration(splitSec) * time.Second
		partStart := time.Now()
		logDebug("[录制] 开始分段 part=%d url=%s maxDur=%v", partIdx, url, maxPartDur)
		endReason := s.recordPart(url, partPath, maxPartDur, lastState.Referer, streamUA(lastState.Platform))
		if sz := fileSize(partPath); sz > 0 {
			s.parts = append(s.parts, partPath)
			consecutiveEmpty = 0 // 拿到有效数据，重置空分段计数
		} else {
			_ = os.Remove(partPath)
			consecutiveEmpty++
			logWrn("分段无有效数据 part=%d（连续 %d 次）", partIdx, consecutiveEmpty)
		}
		logInf("分段结束 part=%d reason=%s size=%s", partIdx, endReason, humanBytes(fileSize(partPath)))
		// 码流损坏分段计数：连续太多说明源流持续不可用，收尾等下一轮轮询再试
		if endReason == "corrupt" {
			consecutiveCorrupt++
			if consecutiveCorrupt >= 3 {
				logWrn("[停止录制] 连续 %d 个分段码流损坏，结束本次录制，等待下一轮轮询 room=%s", consecutiveCorrupt, s.rt.cfg.WebRID)
				break
			}
		} else {
			consecutiveCorrupt = 0
		}
		if endReason == "stop" || endReason == "offline" {
			break
		}
		// 防空转死循环：连续 3 段都没拿到有效数据，说明流地址持续拉不下来
		// （可能源挂了/被封/地址过期），结束本次录制，等下一轮 PollInterval
		// 重新获取状态与流地址，避免整晚空转浪费资源。
		if consecutiveEmpty >= 3 {
			logWrn("[停止录制] 连续 %d 个分段无数据，结束本次录制，等待下一轮轮询 room=%s", consecutiveEmpty, s.rt.cfg.WebRID)
			break
		}
		// 切段 / 刷新流地址后继续：检查是否仍在线（短分段时稍等，避免切段过密）
		if time.Since(partStart) < 8*time.Second {
			if !s.sleepStop(5 * time.Second) {
				break
			}
		}
		// 分段因为码流损坏而结束：清掉 FLV 探测缓存，强制重新探测并换地址
		// （原来的地址可能就是坏掉的那条，缓存 10 分钟内会一直复用）
		if endReason == "corrupt" {
			forceReprobeDouyinFLV(s.rt.cfg.WebRID)
		}
		st, ok := s.refreshStreamWithRetry()
		if !ok {
			break
		}
		lastState = st
		s.updateState(st)
	}
}

// effectiveSplitDuration 拉流分段时长生效值（秒）：
// 0 = 不按时间分段（靠断流/停滞检测自动重取流兜底）；
// 负数视为 0；>0 时范围 60~36000 秒，越界夹取。
func effectiveSplitDuration(v int) int {
	if v <= 0 {
		return 0
	}
	if v < 60 {
		return 60
	}
	if v > 36000 {
		return 36000
	}
	return v
}

// offlineDebouncer 对「探活返回 live=false」做防抖：
// 单次 false 只记一票并等 recheck 之后再确认；连续 2 次 false（且间隔 ≥ recheck）才判定真下播；
// 中间任何一次 live=true 就把票数清零。
// 背景：实测抖音 enter 接口偶发返回异常短响应（正常几十万字节，抽风时只有 ~1.3KB），
// 解析出来 live=false，旧逻辑拿到一次就结束整个会话，把一场直播切两段。
type offlineDebouncer struct {
	recheck   time.Duration // 两次判定之间至少隔多久
	strikes   int           // 连续 live=false 的次数
	lastFalse time.Time
}

// pending 返回是否正处在「已经看到一次 live=false、等待复确认」的状态。
func (d *offlineDebouncer) pending() bool { return d.strikes > 0 }

// observe 记录一次探活结果，返回 true 表示应当认定「已下播」并结束录制。
func (d *offlineDebouncer) observe(live bool, now time.Time) bool {
	if live {
		if d.strikes > 0 {
			logInf("探活恢复 live=true，清除下播误判计数")
		}
		d.strikes = 0
		d.lastFalse = time.Time{}
		return false
	}
	// live=false
	if d.strikes == 0 || now.Sub(d.lastFalse) >= d.recheck {
		d.strikes++
		d.lastFalse = now
	}
	if d.strikes >= 2 {
		return true
	}
	logWrn("探活返回 live=false（第 %d 次），暂不结束录制，%v 后再确认", d.strikes, d.recheck)
	return false
}

// recordPart 启动一个 ffmpeg 分段录制进程，返回结束原因：stop（外部停止）/ duration（到达分段上限）/ offline（检测到下播）/ stalled（无数据）/ exited（进程自行退出）
func (s *RecordingSession) recordPart(url, out string, maxDur time.Duration, referer, ua string) string {
	if referer == "" {
		referer = streamReferer(s.rt.cfg.Platform)
	}
	if ua == "" {
		ua = streamUA(s.rt.cfg.Platform)
	}
	args := []string{
		"-hide_banner", "-loglevel", "warning", "-nostats",
		"-headers", "Referer: " + referer + "\r\n",
		"-user_agent", ua,
		"-rw_timeout", "15000000",
		"-i", url,
		"-c", "copy",
		"-f", "mpegts",
		"-y", out,
	}
	cmd := exec.Command("ffmpeg", args...)
	// 录制时实时统计「码流损坏类」错误行数：若源流中途换了编码（H.264→HEVC）或大量丢包，
	// -c copy 会把不可解的包原样写进 TS，必须尽早断段重取流，不能闷头录满整段。
	var corruptMu sync.Mutex
	corruptCount := 0
	// recentCorrupt 记录最近 2 秒内损坏错误的时间戳（滑动窗口，最多几十项）。
	// corruptFastCh：快速判据命中时立即通知主循环结束本段（不等 10 秒节拍）。
	// 事故实测：源流换编码后第 1 秒就有 48 条损坏错误、之后稳定每秒 12 条，
	// 所以「2 秒内 ≥10 条」足够灵敏（约 1 秒内即可判定），正常流的零星丢包到不了这个密度。
	recentCorrupt := make([]time.Time, 0, 64)
	corruptFastCh := make(chan struct{}, 1)
	const (
		corruptFastMinLines = 10
		corruptFastWindow   = 2 * time.Second
	)
	recWriter := &lineWriter{
		prefix: "[ffmpeg-rec] ",
		onLine: func(line string) {
			if !isCodecCorruptLine(line) {
				return
			}
			now := time.Now()
			corruptMu.Lock()
			corruptCount++
			recentCorrupt = append(recentCorrupt, now)
			// 丢掉窗口外的旧时间戳
			cut := 0
			for cut < len(recentCorrupt) && now.Sub(recentCorrupt[cut]) > corruptFastWindow {
				cut++
			}
			if cut > 0 {
				recentCorrupt = recentCorrupt[cut:]
			}
			fast := len(recentCorrupt) >= corruptFastMinLines
			corruptMu.Unlock()
			if fast {
				select {
				case corruptFastCh <- struct{}{}:
				default:
				}
			}
		},
	}
	cmd.Stderr = recWriter
	cmd.Stdout = recWriter
	logDebug("[ffmpeg-rec] 启动 ffmpeg args=%s", strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		logErr("启动 FFmpeg 录制失败: %v", err)
		return "exited"
	}
	s.mu.Lock()
	s.curFF = cmd
	s.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// maxDur<=0 表示不按时间分段：不做时长截止，只靠停滞检测/下播探活/ffmpeg 退出结束本段。
	var deadline time.Time
	if maxDur > 0 {
		deadline = time.Now().Add(maxDur)
	}
	stallCheck := time.NewTicker(10 * time.Second)
	defer stallCheck.Stop()
	reason := "exited"
	exited := false
	lastSize := int64(0)
	lastGrow := time.Now()
	nextLiveCheck := time.Now().Add(30 * time.Second)
	// 探活防抖（2026-12-26 修复）：
	// 实测抖音 enter 接口偶发返回异常短响应（正常几十万字节，抽风时只有 ~1.3KB），
	// 解析出来 live=false。之前拿到一次 live=false 就立刻结束整个会话，把一场直播
	// 切成两段（当天实际撞到：16:21:51 误判下播 → 16:22:06 重新开录）。
	// 现在要求「连续 2 次探活都是 live=false」才认定真下播，两次判定至少隔 10 秒。
	offlineCheck := &offlineDebouncer{recheck: 10 * time.Second}
	// 码流损坏检测：每 10 秒看一次「本段累计损坏错误行数」。
	// 阈值：≥200 条 且 相对写入数据量密度偏高（每 MB 超过 20 条）——
	// 正常的偶发丢包只会零星几条，不会达到这个量级；
	// 达到阈值说明源流编码/结构已经不可解，继续录只会把垃圾数据写进文件。
	const corruptMinLines = 200
	const corruptPerMB = 20
	corruptAbort := func(cc int) {
		sz := fileSize(out)
		mb := float64(sz) / (1024 * 1024)
		logWrn("分段 %s 码流损坏错误过多（%d 条 / %.1f MB），判定源流异常，立即终止本段并重新取流", filepath.Base(out), cc, mb)
		reason = "corrupt"
	}
	for {
		select {
		case <-done:
			exited = true
			reason = "exited"
			goto end
		case <-corruptFastCh:
			// 快速判据命中：源流已不可解，立刻断段（实测事故 1 秒内就能触发）
			if s.isStopped() {
				reason = "stop"
				goto end
			}
			corruptMu.Lock()
			cc := corruptCount
			corruptMu.Unlock()
			corruptAbort(cc)
			goto end
		case <-stallCheck.C:
			if s.isStopped() {
				reason = "stop"
				goto end
			}
			sz := fileSize(out)
			if sz > lastSize {
				lastSize = sz
				lastGrow = time.Now()
			} else if time.Since(lastGrow) > 25*time.Second {
				logWrn("连续 25 秒无数据增长，终止当前分段 part")
				reason = "stalled"
				goto end
			}
			// 兜底判据（每 10 秒看一次）：损坏行累计够多、且相对写入量密度偏高
			// → 源流已不可解，提前断段，由上层重新取流。
			// 快速判据（corruptFastCh）没命中的慢速持续损坏，靠这里兜底。
			corruptMu.Lock()
			cc := corruptCount
			corruptMu.Unlock()
			if cc >= corruptMinLines {
				mb := float64(sz) / (1024 * 1024)
				if mb <= 0 || float64(cc)/mb >= corruptPerMB {
					corruptAbort(cc)
					goto end
				}
			}
			// 每隔 30 秒确认一次主播是否已下播，避免流不断开时一直录；
			// 若上一次探活看到 live=false，则 10 秒后就再确认一次（不等 30 秒）。
			if time.Now().After(nextLiveCheck) {
				nextLiveCheck = time.Now().Add(30 * time.Second)
				if offlineCheck.pending() {
					nextLiveCheck = time.Now().Add(offlineCheck.recheck)
				}
				if st, err := fetchRoomState(s.rt.cfg.Platform, s.rt.cfg.WebRID, s.cfg.platformCookie(s.rt.cfg.Platform)); err == nil && st != nil {
					logDebug("[探活] room=%s live=%v", s.rt.cfg.WebRID, st.IsLive)
					if offlineCheck.observe(st.IsLive, time.Now()) {
						logInf("连续 %d 次探活均为 live=false，确认主播已下播，终止当前分段", offlineCheck.strikes)
						reason = "offline"
						goto end
					}
					if st.IsLive {
						s.updateState(st)
					}
				}
			}
			if !deadline.IsZero() && time.Now().After(deadline) {
				reason = "duration"
				goto end
			}
		}
	}
end:
	logDebug("[ffmpeg-rec] 分段结束 reason=%s exited=%v 已录大小=%s", reason, exited, humanBytes(fileSize(out)))
	if !exited && cmd.Process != nil {
		_ = cmd.Process.Signal(sigTERM)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
		}
	}
	s.mu.Lock()
	s.curFF = nil
	s.mu.Unlock()
	if s.isStopped() {
		return "stop"
	}
	return reason
}

// mergeSessionParts 把同一会话的多个分段（位于暂存分段目录）无损合并为一个 <name>.ts，
// 输出到 原始素材 目录（origDir），并清掉分段文件。单个分段则直接改名。
// 返回合并后的 .ts 路径。
func mergeSessionParts(origDir, name string, parts []string) (string, error) {
	target := filepath.Join(origDir, name+".ts")
	switch len(parts) {
	case 0:
		if fileExists(target) {
			return target, nil
		}
		return "", nil
	case 1:
		if parts[0] != target {
			if !fileExists(target) {
				if err := os.Rename(parts[0], target); err != nil {
					return "", err
				}
			} else {
				_ = os.Remove(parts[0])
			}
		}
		return target, nil
	default:
		if err := concatParts(parts, target); err != nil {
			return "", err
		}
		for _, p := range parts {
			if p != target {
				_ = os.Remove(p)
			}
		}
		return target, nil
	}
}

func (s *RecordingSession) finish() {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
	end := time.Now()
	dur := end.Sub(s.startedAt).Seconds()
	var dmCount int64
	if s.dm != nil {
		dmCount = s.dm.Count()
		s.dm.Stop()
	}
	if s.rt != nil {
		key := roomKey(s.rt.cfg.Platform, s.rt.cfg.WebRID)
		s.engine.mu.Lock()
		if r, ok := s.engine.rooms[key]; ok && r.session == s {
			r.session = nil
		}
		s.engine.mu.Unlock()
	}
	var totalBytes int64
	for _, p := range s.parts {
		totalBytes += fileSize(p)
	}
	s.meta.End = end.Format(time.RFC3339)
	s.meta.DurationSec = dur
	s.meta.DanmakuCount = dmCount
	s.meta.SourceBytes = totalBytes
	s.meta.Parts = len(s.parts)
	saveMeta(s.metaDir, s.meta)
	logInf("[录制结束] %s 时长=%.0fs 分段=%d 大小=%s 弹幕=%d", s.origDir, dur, len(s.parts), humanBytes(totalBytes), dmCount)

	// 空壳判断：只清理本次会话的分段文件与元数据，不能 RemoveAll(origDir)——
	// origDir（原始素材）是整个主播共享的目录，删了会连带历史录像。
	if totalBytes < 100*1024 {
		logWrn("空壳废片（%d 字节），跳过压制并清理", totalBytes)
		s.meta.EncodeStatus = "skipped"
		saveMeta(s.metaDir, s.meta)
		for _, p := range s.parts {
			_ = os.Remove(p)
		}
		_ = os.RemoveAll(s.metaDir)
		return
	}
	// 先把多分段合并成单个 .ts（录像目录里最终只保留一个原始 .ts）
	// 【1.2.33】合并前先按视频编码分组：录制中途源流换过编码（H.264↔HEVC）时，
	// 不同编码的分段绝不能拼进同一个 .ts —— 那样文件头 PMT 只认第一段的编码，
	// 后面的段全解不出来，压制后会出现「视频轨比音频轨短一大截」的坏成品
	// （2026-12-24 事故即此形态）。拆成多组各自合并、各自压制，互不干扰。
	groups := groupPartsByCodec(s.parts)
	if len(groups) > 1 {
		logWrn("[录制结束] 本次共 %d 个分段出现 %d 种视频编码，按编码拆成 %d 段分别保存与压制（不再硬拼成一个文件）",
			len(s.parts), len(groups), len(groups))
		s.finishMultiCodec(groups, dur, dmCount)
		return
	}
	merged, err := mergeSessionParts(s.origDir, s.name, s.parts)
	if err != nil {
		logErr("合并分段失败: %v", err)
	} else if merged != "" {
		s.meta.SourceFile = merged
		s.meta.SourceBytes = fileSize(merged)
		s.parts = []string{merged}
	}
	saveMeta(s.metaDir, s.meta)

	// 录制结束即写入「录制历史」（原始素材已落盘，供录制历史列表展示/打开原素材）
	s.engine.addHistory(s.meta)

	if !s.cfg.Encoding.Enabled {
		logInf("自动压制已关闭，仅保留原素材与弹幕: %s", s.origDir)
		s.meta.EncodeStatus = "skipped"
		saveMeta(s.metaDir, s.meta)
		return
	}
	s.engine.enqueueEncode(&EncodeJob{SessionDir: s.metaDir, Meta: s.meta})
}

// finishMultiCodec 处理「录制中途换过编码、分段按编码分成多组」的收尾：
// 每组各自合并成一个 .ts（<name>_c1.ts、<name>_c2.ts…），各自生成一份 meta 并独立入压队列。
// 弹幕按每段在整场录制中的时间窗口切片（DanmakuOffset/DanmakuUntil），
// 让每段成品的弹幕仍与画面时间对齐。
func (s *RecordingSession) finishMultiCodec(groups [][]string, totalDur float64, dmCount int64) {
	offset := 0.0
	for gi, group := range groups {
		subName := fmt.Sprintf("%s_c%d", s.name, gi+1)
		merged, err := mergeSessionParts(s.origDir, subName, group)
		if err != nil {
			logErr("合并第 %d 组分段失败: %v", gi+1, err)
			continue
		}
		if merged == "" {
			continue
		}
		dur := 0.0
		if info, e := ffprobeMedia(merged); e == nil && info != nil && info.Duration > 0 {
			dur = info.Duration
		}
		subMeta := *s.meta
		subMeta.Name = subName
		subMeta.SourceFile = merged
		subMeta.SourceBytes = fileSize(merged)
		subMeta.Parts = len(group)
		subMeta.EncodeStatus = "pending"
		subMeta.EncodeError = ""
		subMeta.OutputFile = ""
		subMeta.ASSFile = ""
		subMeta.DanmakuOffset = offset
		if dur > 0 {
			subMeta.DanmakuUntil = offset + dur
			subMeta.DurationSec = dur
		} else if totalDur > offset {
			subMeta.DanmakuUntil = totalDur
			subMeta.DurationSec = totalDur - offset
		}
		if subMeta.Start != "" {
			if t, e := time.Parse(time.RFC3339, subMeta.Start); e == nil {
				subMeta.Start = t.Add(time.Duration(offset * float64(time.Second))).Format(time.RFC3339)
			}
		}
		offset = subMeta.DanmakuUntil
		// 第 1 组用原来的 meta 目录；其余组各自一个子目录，避免 meta.json 互相覆盖。
		// meta.MetaDir 仍指向原始会话目录（弹幕 jsonl 在那里）。
		sessDir := s.metaDir
		if gi > 0 {
			sessDir = filepath.Join(s.metaDir, fmt.Sprintf("c%d", gi+1))
			if err := os.MkdirAll(sessDir, 0o755); err != nil {
				logErr("创建分段元数据目录失败: %v", err)
				sessDir = s.metaDir
			}
		}
		m := subMeta // 取地址：每轮一个新变量
		saveMeta(sessDir, &m)
		logInf("[录制结束] 第 %d/%d 段 编码=%s 素材=%s 时长=%.0fs 弹幕窗口=%.0f~%.0fs",
			gi+1, len(groups), codecOfFile(merged), filepath.Base(merged), m.DurationSec, m.DanmakuOffset, m.DanmakuUntil)

		s.engine.addHistory(&m)
		if !s.cfg.Encoding.Enabled {
			m.EncodeStatus = "skipped"
			saveMeta(sessDir, &m)
			logInf("自动压制已关闭，仅保留原素材与弹幕: %s", s.origDir)
			continue
		}
		s.engine.enqueueEncode(&EncodeJob{SessionDir: sessDir, Meta: &m})
	}
}

// codecOfFile 返回某个 .ts 的探测编码，探测失败返回 "未知"。仅用于日志展示。
func codecOfFile(path string) string {
	if c, ok := tsVideoCodecOf(path); ok && c != "" {
		return c
	}
	return "未知"
}
