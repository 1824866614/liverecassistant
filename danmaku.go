package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jwwsjlm/douyinLive/v2/generated"
	"github.com/jwwsjlm/douyinLive/v2/generated/new_douyin"
	"google.golang.org/protobuf/proto"
)

// DanmakuEvent 一条弹幕事件，时间 t 为相对录制开始的秒数。
type DanmakuEvent struct {
	T float64 `json:"t"`
	U string  `json:"u"`
	M string  `json:"m"`
	K string  `json:"k"` // chat | gift | enter
}

// DanmakuCollector 监听直播间弹幕，实时写入 JSONL 文件。
type DanmakuCollector struct {
	platform   string // douyin | bilibili
	webRID     string
	cookie     string
	cfg        DanmakuConfig
	start      time.Time
	file       *os.File
	w          *bufio.Writer
	wmu        sync.Mutex
	stopCh     chan struct{}
	doneCh     chan struct{}
	biliConn   func() // 关闭当前的 B站 websocket 连接（可为 nil）
	biliMu     sync.Mutex
	count      int64
	filtered   int64
	lastEmit   time.Time
	lastByUser map[string]time.Time
	lastMsg    string
	failCount  int // 连续连接失败次数，用于重连退避（连上并收到消息后重置为 0）
	dyUASlot   int // 抖音弹幕连接连续失败时轮换的 UA 槽位（0 = 默认 douyinUA）

	// stateFn 可选的本地状态源（由录制会话注入），返回该会话已知的最新房间状态。
	// 弹幕采集器查询开播状态/room_id 时优先读它，避免与录制侧重复请求平台接口。
	stateMu sync.Mutex
	stateFn func() *DouyinState
}

// setStateFn 注入本地状态源（录制会话提供），可为 nil。
func (c *DanmakuCollector) setStateFn(fn func() *DouyinState) {
	c.stateMu.Lock()
	c.stateFn = fn
	c.stateMu.Unlock()
}

// localState 取本地已知房间状态；未注入或拿不到时返回 nil。
func (c *DanmakuCollector) localState() *DouyinState {
	c.stateMu.Lock()
	fn := c.stateFn
	c.stateMu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// backoffDelay 计算重连退避时长：第 n 次失败返回 base*2^(n-1)，上限 max；n<=1 返回 base。
// 用于弹幕 WebSocket 连接失败后的退避，避免无间隔高频重连导致空转或被服务端封 IP。
func backoffDelay(n int, base, max time.Duration) time.Duration {
	if n <= 1 {
		return base
	}
	d := base
	for i := 1; i < n; i++ {
		d *= 2
		if d >= max {
			return max
		}
	}
	if d > max {
		return max
	}
	return d
}

func NewDanmakuCollector(platform, webRID, cookie string, cfg DanmakuConfig, jsonlPath string, start time.Time) (*DanmakuCollector, error) {
	if platform == "" {
		platform = "douyin"
	}
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	c := &DanmakuCollector{
		platform:   platform,
		webRID:     webRID,
		cookie:     cookie,
		cfg:        cfg,
		start:      start,
		file:       f,
		w:          bufio.NewWriterSize(f, 16*1024),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		lastByUser: map[string]time.Time{},
	}
	go c.run()
	return c, nil
}

func (c *DanmakuCollector) Stop() {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	select {
	case <-c.doneCh:
	case <-time.After(12 * time.Second):
	}
	c.wmu.Lock()
	_ = c.w.Flush()
	_ = c.file.Close()
	c.wmu.Unlock()
}

func (c *DanmakuCollector) Count() int64 {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.count
}

func (c *DanmakuCollector) run() {
	if c.platform == "bilibili" {
		c.runBilibili()
		close(c.doneCh)
		return
	}
	c.runDouyin()
	close(c.doneCh)
}

func (c *DanmakuCollector) onMessage(ev *new_douyin.Webcast_Im_Message) {
	if ev == nil {
		return
	}
	switch ev.Method {
	case "WebcastChatMessage", "WebcastEmojiChatMessage", "WebcastGiftMessage", "WebcastMemberMessage":
	default:
		return
	}
	msg, err := generated.GetMessageInstance(ev.Method)
	if err != nil {
		return
	}
	if err := proto.Unmarshal(ev.Payload, msg); err != nil {
		return
	}
	switch m := msg.(type) {
	case *new_douyin.Webcast_Im_ChatMessage:
		user := ""
		if u := m.GetUser(); u != nil {
			user = u.GetNickname()
		}
		c.emit("chat", user, strings.TrimSpace(m.GetContent()))
	case *new_douyin.Webcast_Im_EmojiChatMessage:
		if !c.cfg.FilterPureEmoji {
			user := ""
			if u := m.GetUser(); u != nil {
				user = u.GetNickname()
			}
			txt := m.GetDefaultContent()
			if txt == "" && m.GetEmojiContent() != nil {
				txt = m.GetEmojiContent().GetDefaultPattern()
			}
			c.emit("chat", user, strings.TrimSpace(txt))
		}
	case *new_douyin.Webcast_Im_GiftMessage:
		if !c.cfg.ShowGifts || m.GetRepeatEnd() == 1 {
			return
		}
		user := ""
		if u := m.GetUser(); u != nil {
			user = u.GetNickname()
		}
		name := ""
		if g := m.GetGift(); g != nil {
			name = g.GetName()
		}
		cnt := m.GetRepeatCount()
		if cnt == 0 {
			cnt = 1
		}
		if name != "" {
			c.emit("gift", user, fmt.Sprintf("送出 %s x%d", name, cnt))
		}
	case *new_douyin.Webcast_Im_MemberMessage:
		if !c.cfg.ShowEnter {
			return
		}
		user := ""
		if u := m.GetUser(); u != nil {
			user = u.GetNickname()
		}
		if user != "" {
			c.emit("enter", user, user+" 来了")
		}
	}
}

func (c *DanmakuCollector) emit(kind, user, text string) {
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")
	if strings.TrimSpace(text) == "" {
		return
	}
	if kind == "chat" {
		if c.filteredOut(user, text) {
			c.filtered++
			logDebug("[弹幕] 丢弃(命中过滤规则) room=%s user=%s text=%.40q", c.webRID, user, text)
			return
		}
	}
	now := time.Now()
	// 限速
	if c.cfg.MaxPerSecond > 0 {
		minGap := time.Second / time.Duration(c.cfg.MaxPerSecond)
		if now.Sub(c.lastEmit) < minGap {
			c.filtered++
			logDebug("[弹幕] 丢弃(限速) room=%s 每秒上限=%d", c.webRID, c.cfg.MaxPerSecond)
			return
		}
	}
	if c.cfg.UserCooldown > 0 && user != "" {
		if last, ok := c.lastByUser[user]; ok && now.Sub(last) < time.Duration(c.cfg.UserCooldown)*time.Second {
			logDebug("[弹幕] 丢弃(同用户冷却) room=%s user=%s", c.webRID, user)
			return
		}
	}
	if c.cfg.Cooldown > 0 && kind == "chat" && text == c.lastMsg {
		logDebug("[弹幕] 丢弃(重复内容) room=%s text=%.40q", c.webRID, text)
		return
	}
	ev := DanmakuEvent{
		T: time.Since(c.start).Seconds(),
		U: user,
		M: text,
		K: kind,
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	c.wmu.Lock()
	_, _ = c.w.Write(append(line, '\n'))
	_ = c.w.Flush()
	c.count++
	c.wmu.Unlock()
	c.lastEmit = now
	c.lastMsg = text
	if user != "" {
		c.lastByUser[user] = now
	}
	logDebug("[弹幕] 写入 room=%s kind=%s user=%s text=%.40q count=%d", c.webRID, kind, user, text, c.count)
}

func (c *DanmakuCollector) filteredOut(user, text string) bool {
	if c.cfg.FilterShortMsg && len([]rune(text)) < c.cfg.FilterShortLen {
		return true
	}
	for _, kw := range c.cfg.FilterKeywords {
		if kw != "" && strings.Contains(text, kw) {
			return true
		}
	}
	if c.cfg.FilterRepeat {
		limit := c.cfg.FilterRepeatLen
		if limit <= 0 {
			limit = 5
		}
		var prev rune
		run := 0
		for _, r := range text {
			if r == prev {
				run++
			} else {
				prev, run = r, 1
			}
			if run >= limit {
				return true
			}
		}
	}
	if c.cfg.FilterPureEmoji {
		if isPureEmoji(text) {
			return true
		}
	}
	return false
}

func isPureEmoji(s string) bool {
	// 去掉 [xxx] 形式的表情名与标点空白后，若没有汉字/字母/数字则视为纯表情
	var b strings.Builder
	inBracket := false
	for _, r := range s {
		switch {
		case r == '[':
			inBracket = true
		case r == ']':
			inBracket = false
		case inBracket:
		case unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r):
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String()) == ""
}

// ---------------- ASS 生成 ----------------

type assItem struct {
	start, end float64
	text       string
	width      float64
}

func alphaHex(opacity float64) string {
	if opacity <= 0 {
		opacity = 1
	}
	a := int(math.Round((1 - opacity) * 255))
	if a < 0 {
		a = 0
	}
	if a > 255 {
		a = 255
	}
	return fmt.Sprintf("%02X", a)
}

func assTime(t float64) string {
	if t < 0 {
		t = 0
	}
	h := int(t) / 3600
	m := (int(t) % 3600) / 60
	s := int(t) % 60
	cs := int((t - math.Floor(t)) * 100)
	return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, cs)
}

func assEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "＼")
	s = strings.ReplaceAll(s, "{", "｛")
	s = strings.ReplaceAll(s, "}", "｝")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func textWidth(text string, fontSize float64) float64 {
	w := 0.0
	for _, r := range text {
		if r > 0x2E80 {
			w += fontSize
		} else {
			w += fontSize * 0.55
		}
	}
	return w
}

// BuildASS 根据弹幕事件生成 ASS 文件。width/height 为视频实际尺寸。
func BuildASS(events []DanmakuEvent, cfg DanmakuConfig, width, height int, outPath string, title string, tsStart time.Time, enableTimestamp bool, videoDuration float64) (int, error) {
	playX, playY := 1920, 1080
	if height > width {
		playX, playY = 1080, 1920
	}
	fontSize := float64(cfg.FontSize)
	if fontSize <= 0 {
		fontSize = 41
	}
	// 字号以“画面短边 = 1080”为基准：横屏 PlayRes 1920x1080、竖屏 PlayRes 1080x1920 的短边都是 1080，
	// 因此同一个字号数值在横竖屏上的相对大小一致，不需要额外缩放（之前竖屏乘 0.703 会把字缩小，是错的）。
	font := cfg.Font
	if font == "" {
		font = "Noto Sans CJK SC"
	}
	alpha := alphaHex(cfg.Opacity)
	b := cfg.Opacity
	boldVal := 0
	if b >= 0 {
		boldVal = 0
	}
	if cfg.Bold {
		boldVal = -1
	}
	dur := cfg.Duration
	if dur <= 0 {
		dur = 20
	}
	topMargin := cfg.TopMargin
	if topMargin < 0 {
		topMargin = 0
	}
	lineH := int(fontSize * 1.15)
	ratio := cfg.MaxScreenRatio
	if ratio <= 0 || ratio > 1 {
		ratio = 0.4
	}
	maxTracks := int(float64(playY) * ratio / float64(lineH))
	if maxTracks < 1 {
		maxTracks = 1
	}
	maxTracks = maxInt(maxTracks, 1)
	if maxTracks > 25 {
		maxTracks = 25
	}

	var sb strings.Builder
	sb.WriteString("[Script Info]\n")
	sb.WriteString("Title: " + title + "\n")
	sb.WriteString("ScriptType: v4.00+\n")
	sb.WriteString(fmt.Sprintf("PlayResX: %d\n", playX))
	sb.WriteString(fmt.Sprintf("PlayResY: %d\n", playY))
	sb.WriteString("WrapStyle: 2\n")
	sb.WriteString("ScaledBorderAndShadow: yes\n")
	sb.WriteString("\n[V4+ Styles]\n")
	sb.WriteString("Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n")
	sb.WriteString(fmt.Sprintf("Style: Default,%s,%d,&H%sFFFFFF,&H%sFFFFFF,&H%s000000,&H%s000000,%d,0,0,0,100,100,0,0,1,1,1,7,20,20,20,1\n",
		font, int(fontSize), alpha, alpha, alpha, alpha, boldVal))
	sb.WriteString(fmt.Sprintf("Style: _OnlineCount,%s,24,&H33FFFFFF,&H33FFFFFF,&H00000000,&H00000000,1,0,0,0,100,100,0,0,1,0,2,8,0,0,0,1\n", font))
	sb.WriteString(fmt.Sprintf("Style: _Timestamp,%s,22,&H80FFFFFF,&H80FFFFFF,&H80000000,&H80000000,0,0,0,0,100,100,0,0,1,1,0,9,0,0,0,1\n", font))
	sb.WriteString("\n[Events]\n")
	sb.WriteString("Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")

	type trackState struct {
		start, endTime, speed float64
		lastW                 float64
	}
	tracks := make([]trackState, maxTracks)
	trackUsed := make([]bool, maxTracks)

	count := 0
	lastEnd := 0.0
	for _, ev := range events {
		if ev.K != "chat" {
			continue
		}
		text := ev.M
		if cfg.ShowUsername && ev.U != "" {
			text = ev.U + ": " + text
		}
		text = assEscape(text)
		if strings.TrimSpace(text) == "" {
			continue
		}
		w := textWidth(text, fontSize)
		speed := (float64(playX) + w) / dur
		start := ev.T
		if start < 0 {
			start = 0
		}
		if start < lastEnd {
			// 保证时间单调
			if start < 0 {
				start = 0
			}
		}
		// 找轨道
		track := -1
		for i := 0; i < maxTracks; i++ {
			if !trackUsed[i] {
				track = i
				break
			}
			prev := tracks[i]
			// 前一条完全进入屏幕且新弹幕不会追上
			entered := (start-prev.start)*prev.speed >= prev.lastW
			tailFree := start+dur >= prev.endTime
			if entered && tailFree {
				track = i
				break
			}
		}
		if track < 0 {
			continue
		}
		y := topMargin + track*lineH
		endTime := start + dur
		// endTime 记录为尾巴完全离开屏幕时间
		trackUsed[track] = true
		tracks[track] = trackState{start: start, endTime: endTime, speed: speed, lastW: w}
		x1 := float64(playX)
		x2 := -w
		sb.WriteString(fmt.Sprintf("Dialogue: 0,%s,%s,Default,,0,0,0,,{\\move(%d,%d,%d,%d)}%s\n",
			assTime(start), assTime(endTime), int(math.Round(x1)), y, int(math.Round(x2)), y, text))
		count++
		lastEnd = start + 0.01
	}

	if enableTimestamp {
		// 每秒打一条右上角时间戳（由录制起始时间推算）
		startOffset := tsStart
		total := videoDuration
		if total <= 0 && len(events) > 0 {
			total = events[len(events)-1].T
		}
		for t := 0.0; t <= total; t += 1.0 {
			ts := startOffset.Add(time.Duration(t * float64(time.Second)))
			line := fmt.Sprintf("Dialogue: 0,%s,%s,_Timestamp,,0,0,0,,{\\pos(%d,%d)}%s\n",
				assTime(t), assTime(t+1), playX-20, topMargin+4, ts.Format("2006-01-02 15:04:05"))
			sb.WriteString(line)
		}
	}

	if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
		return 0, err
	}
	return count, nil
}

func loadDanmakuEvents(path string) ([]DanmakuEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []DanmakuEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev DanmakuEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		events = append(events, ev)
	}
	return events, sc.Err()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
