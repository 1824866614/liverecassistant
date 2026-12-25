package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/gorilla/websocket"
)

// B站直播相关实现：房间信息、拉流地址、弹幕服务器配置与弹幕协议解析。
// 所有接口均为公开 Web 接口（匿名可用；填了 Cookie 可提高清晰度上限）。

const biliUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// biliAPIBase 为测试可替换的接口根地址
var biliAPIBase = "https://api.live.bilibili.com"

// biliBuvidCache 缓存匿名 buvid3/buvid4：B站弹幕鉴权带上 buvid 后消息下发更完整。
var (
	biliBuvidMu   sync.Mutex
	biliBuvid3    string
	biliBuvid4    string
	biliBuvidTime time.Time
)

func biliEnsureBuvid() (string, string) {
	biliBuvidMu.Lock()
	if biliBuvid3 != "" && time.Since(biliBuvidTime) < 12*time.Hour {
		b3, b4 := biliBuvid3, biliBuvid4
		biliBuvidMu.Unlock()
		return b3, b4
	}
	biliBuvidMu.Unlock()

	req, err := http.NewRequest("GET", "https://api.bilibili.com/x/frontend/finger/spi", nil)
	if err != nil {
		return "", ""
	}
	req.Header.Set("User-Agent", biliUA)
	req.Header.Set("Referer", "https://live.bilibili.com/")
	resp, err := biliClient.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var f struct {
		Data struct {
			B3 string `json:"b_3"`
			B4 string `json:"b_4"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &f) != nil || f.Data.B3 == "" {
		return "", ""
	}
	biliBuvidMu.Lock()
	biliBuvid3, biliBuvid4, biliBuvidTime = f.Data.B3, f.Data.B4, time.Now()
	biliBuvidMu.Unlock()
	return f.Data.B3, f.Data.B4
}

var biliClient = &http.Client{Timeout: 20 * time.Second}

func biliGet(url, roomID, cookie string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", biliUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://live.bilibili.com/"+roomID)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := biliClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

type biliRoomInfo struct {
	RoomID     int64
	UID        int64
	LiveStatus int
	Title      string
	IsPortrait bool
}

func biliFetchRoomInfo(roomID, cookie string) (*biliRoomInfo, error) {
	url := biliAPIBase + "/room/v1/Room/get_info?room_id=" + roomID
	body, err := biliGet(url, roomID, cookie)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			RoomID     int64  `json:"room_id"`
			UID        int64  `json:"uid"`
			LiveStatus int    `json:"live_status"`
			Title      string `json:"title"`
			IsPortrait bool   `json:"is_portrait"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析 B站 房间信息失败: %w", err)
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("B站房间信息接口返回 code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data.RoomID == 0 {
		return nil, errors.New("B站房间不存在")
	}
	return &biliRoomInfo{
		RoomID:     resp.Data.RoomID,
		UID:        resp.Data.UID,
		LiveStatus: resp.Data.LiveStatus,
		Title:      resp.Data.Title,
		IsPortrait: resp.Data.IsPortrait,
	}, nil
}

func biliFetchUname(uid int64, roomID, cookie string) string {
	if uid <= 0 {
		return ""
	}
	url := biliAPIBase + "/live_user/v1/Master/info?uid=" + strconv.FormatInt(uid, 10)
	body, err := biliGet(url, roomID, cookie)
	if err != nil {
		return ""
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Info struct {
				Uname string `json:"uname"`
			} `json:"info"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return ""
	}
	return strings.TrimSpace(resp.Data.Info.Uname)
}

// biliStreamEntry 一路可用的拉流地址（已拼接 host+base_url+extra）。
type biliStreamEntry struct {
	Protocol string
	Format   string
	Codec    string
	QN       int
	URL      string
}

func biliFetchStreams(roomID, cookie string, qn int) ([]biliStreamEntry, int, error) {
	url := fmt.Sprintf("%s/xlive/web-room/v2/index/getRoomPlayInfo?room_id=%s&protocol=0,1&format=0,1,2&codec=0,1&qn=%d&platform=web&ptype=8&dolby=5&panorama=1", biliAPIBase, roomID, qn)
	body, err := biliGet(url, roomID, cookie)
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"message"`
		Data struct {
			RoomID     int64 `json:"room_id"`
			LiveStatus int   `json:"live_status"`
			PlayurlInfo *struct {
				Playurl struct {
					Stream []struct {
						ProtocolName string `json:"protocol_name"`
						Format       []struct {
							FormatName string `json:"format_name"`
							Codec      []struct {
								CodecName string `json:"codec_name"`
								CurrentQN int    `json:"current_qn"`
								AcceptQN  []int  `json:"accept_qn"`
								BaseURL   string `json:"base_url"`
								URLInfo   []struct {
									Host  string `json:"host"`
									Extra string `json:"extra"`
								} `json:"url_info"`
							} `json:"codec"`
						} `json:"format"`
					} `json:"stream"`
				} `json:"playurl"`
			} `json:"playurl_info"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, 0, fmt.Errorf("解析 B站 拉流信息失败: %w", err)
	}
	if resp.Code != 0 {
		return nil, 0, fmt.Errorf("B站拉流接口返回 code=%d msg=%s", resp.Code, resp.Msg)
	}
	var out []biliStreamEntry
	if resp.Data.PlayurlInfo == nil {
		return out, resp.Data.LiveStatus, nil
	}
	for _, s := range resp.Data.PlayurlInfo.Playurl.Stream {
		for _, f := range s.Format {
			for _, c := range f.Codec {
				if c.BaseURL == "" || len(c.URLInfo) == 0 {
					continue
				}
				// 每路取第一个 CDN 节点；失效时下一次轮询会重新取地址
				u := c.URLInfo[0].Host + c.BaseURL + c.URLInfo[0].Extra
				out = append(out, biliStreamEntry{
					Protocol: s.ProtocolName,
					Format:   f.FormatName,
					Codec:    c.CodecName,
					QN:       c.CurrentQN,
					URL:      u,
				})
			}
		}
	}
	return out, resp.Data.LiveStatus, nil
}

// pickBiliStream 从可用流里选出最适合录制的一路：
//   - 录制用 ffmpeg -c copy，不解码，但 Debian 自带 ffmpeg 5.1 的 FLV 解复用器不支持 HEVC-in-FLV，
//     所以优先 H.264：HTTP-FLV/avc > HLS(ts)/avc > HLS(fmp4)/avc > HLS hevc > FLV hevc。
func pickBiliStream(entries []biliStreamEntry) (flv, hls, chosen string) {
	rank := func(e biliStreamEntry) int {
		switch {
		case e.Protocol == "http_stream" && e.Format == "flv" && e.Codec == "avc":
			return 0
		case e.Protocol == "http_hls" && e.Format == "ts" && e.Codec == "avc":
			return 1
		case e.Protocol == "http_hls" && e.Format == "fmp4" && e.Codec == "avc":
			return 2
		case e.Protocol == "http_hls" && e.Format == "ts" && e.Codec == "hevc":
			return 3
		case e.Protocol == "http_hls" && e.Format == "fmp4" && e.Codec == "hevc":
			return 4
		case e.Protocol == "http_stream" && e.Format == "flv" && e.Codec == "hevc":
			return 5
		}
		return 99
	}
	best := -1
	bestRank := 99
	for i, e := range entries {
		if r := rank(e); r < bestRank {
			bestRank = r
			best = i
		}
		if flv == "" && e.Protocol == "http_stream" && e.Format == "flv" && e.Codec == "avc" {
			flv = e.URL
		}
		if hls == "" && e.Protocol == "http_hls" && e.Codec == "avc" {
			hls = e.URL
		}
	}
	if best >= 0 {
		chosen = entries[best].URL
	}
	return flv, hls, chosen
}

// fetchBilibiliRoom 获取 B站直播间状态与拉流地址，返回值结构与抖音侧共用。
func fetchBilibiliRoom(roomID, cookie string) (*DouyinState, error) {
	roomID = normalizeDigits(roomID)
	if roomID == "" {
		return nil, errors.New("无效的 B站房间号")
	}
	info, err := biliFetchRoomInfo(roomID, cookie)
	if err != nil {
		logDebug("[B站] 房间信息获取失败 room=%s: %v", roomID, err)
		return nil, err
	}
	logDebug("[B站] 房间信息 room=%s 真实房号=%d 状态=%d 标题=%s", roomID, info.RoomID, info.LiveStatus, info.Title)
	state := &DouyinState{
		Platform:  "bilibili",
		Referer:   "https://live.bilibili.com/",
		WebRID:    roomID,
		RoomID:    strconv.FormatInt(info.RoomID, 10),
		Nickname:  biliFetchUname(info.UID, roomID, cookie),
		Title:     info.Title,
		IsLive:    info.LiveStatus == 1,
		Status:    info.LiveStatus,
		UpdatedAt: time.Now(),
	}
	if !state.IsLive {
		return state, nil
	}
	entries, liveStatus, err := biliFetchStreams(strconv.FormatInt(info.RoomID, 10), cookie, 10000)
	if err != nil {
		return state, err
	}
	if liveStatus != 0 && liveStatus != 1 {
		state.IsLive = false
		state.Status = liveStatus
		return state, nil
	}
	flv, hls, chosen := pickBiliStream(entries)
	state.FlvURL = flv
	state.HLSURL = hls
	state.StreamURL = chosen
	logDebug("[B站] 可用流=%d 选中=%s flv=%v hls=%v", len(entries), chosen, flv != "", hls != "")
	for _, e := range entries {
		state.QualityKeys = append(state.QualityKeys, e.Protocol+"/"+e.Format+"/"+e.Codec)
	}
	if state.StreamURL == "" {
		return state, errors.New("未获取到 B站 拉流地址（可能刚开播或房间受限）")
	}
	return state, nil
}

func normalizeDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toInt(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// regexpCookieValue 从 Cookie 字符串里取指定 key 的值
func regexpCookieValue(cookie, key string) string {
	for _, part := range strings.Split(cookie, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) == key {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

// ---------------- 弹幕配置与协议 ----------------

// runBilibili 是 B站 弹幕采集主循环：取弹幕服务器配置 → 连 WebSocket → 鉴权 → 收包解析 → 断线重连。
func (c *DanmakuCollector) runBilibili() {
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		conf, err := biliFetchDanmuConf(c.webRID)
		if err != nil {
			logWrn("B站弹幕配置获取失败 room=%s: %v", c.webRID, err)
			if !c.sleepStop(5 * time.Second) {
				return
			}
			continue
		}
		logDebug("[B站弹幕] getConf 成功 room=%s 服务器数=%d token=%v", c.webRID, len(conf.Hosts), conf.Token != "")
		connected := false
		for _, host := range conf.Hosts {
			select {
			case <-c.stopCh:
				return
			default:
			}
			if c.runBiliConn(host, conf.Token) {
				connected = true
				c.failCount = 0 // 连上成功，重置退避计数
				break
			}
		}
		if !connected {
			// 所有弹幕服务器都连不上：指数退避（5s→10s→20s…上限 60s），避免高频重连空转
			c.failCount++
			delay := backoffDelay(c.failCount, 5*time.Second, 60*time.Second)
			logWrn("B站弹幕所有服务器连接失败，退避 %v 后重试 room=%s（连续 %d 次）", delay, c.webRID, c.failCount)
			if !c.sleepStop(delay) {
				return
			}
			continue
		}
		// 连接结束后：无论探测结果如何都继续重连；
		// 单次 roomLive() 返回未开播可能是瞬时抖动，由录制会话确认下播后调用 Stop() 结束。
		if !c.roomLive() {
			logWrn("B站弹幕重连前查询到未开播，继续重试 room=%s", c.webRID)
		}
		if !c.sleepStop(3 * time.Second) {
			return
		}
	}
}

// sleepStop 等待 d，期间收到停止信号返回 false。
func (c *DanmakuCollector) sleepStop(d time.Duration) bool {
	select {
	case <-c.stopCh:
		return false
	case <-time.After(d):
		return true
	}
}

// runBiliConn 连接单个弹幕服务器并持续收包，返回是否成功建立过连接。
func (c *DanmakuCollector) runBiliConn(host, token string) bool {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}
	hdr := http.Header{}
	hdr.Set("User-Agent", biliUA)
	hdr.Set("Origin", "https://live.bilibili.com")
	b3, b4 := biliEnsureBuvid()
	cookie := c.cookie
	if b3 != "" && !strings.Contains(cookie, "buvid3=") {
		if cookie != "" {
			cookie = "buvid3=" + b3 + "; buvid4=" + b4 + "; " + cookie
		} else {
			cookie = "buvid3=" + b3 + "; buvid4=" + b4
		}
	}
	if cookie != "" {
		hdr.Set("Cookie", cookie)
	}
	logDebug("[B站弹幕] 连接 host=%s room=%s", host, c.webRID)
	conn, _, err := dialer.Dial("wss://"+host+"/sub", hdr)
	if err != nil {
		logWrn("B站弹幕连接失败 host=%s: %v", host, err)
		return false
	}
	defer conn.Close()
	c.biliMu.Lock()
	c.biliConn = func() { _ = conn.Close() }
	c.biliMu.Unlock()
	defer func() {
		c.biliMu.Lock()
		c.biliConn = nil
		c.biliMu.Unlock()
	}()

	auth := map[string]any{
		"uid":      0,
		"roomid":   toInt(c.webRID),
		"protover": 3,
		"platform": "web",
		"type":     2,
		"key":      token,
	}
	if m := regexpCookieValue(cookie, "buvid3"); m != "" {
		auth["buvid"] = m
	}
	if m := regexpCookieValue(cookie, "SESSDATA"); m != "" {
		// 登录 Cookie 时带上 uid，B站会下发更完整的事件
		auth["uid"] = 0
	}
	authBody, _ := json.Marshal(auth)
	if err := conn.WriteMessage(websocket.BinaryMessage, biliBuildPacket(7, authBody)); err != nil {
		logWrn("B站弹幕鉴权包发送失败: %v", err)
		return false
	}

	// 心跳：每 30 秒发一次 op=2
	hbStop := make(chan struct{})
	defer close(hbStop)
	go func() {
		tk := time.NewTicker(30 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-tk.C:
				if err := conn.WriteMessage(websocket.BinaryMessage, biliBuildPacket(2, nil)); err != nil {
					return
				}
			}
		}
	}()
	// 外部停止时关闭连接，让读取循环退出
	go func() {
		select {
		case <-c.stopCh:
			_ = conn.Close()
		case <-hbStop:
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	started := false
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			if started {
				logInf("B站弹幕连接断开 room=%s: %v", c.webRID, err)
			} else {
				logWrn("B站弹幕读取失败 room=%s: %v", c.webRID, err)
			}
			return started
		}
		if mt != websocket.BinaryMessage && mt != websocket.TextMessage {
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		if !started {
			started = true
			logInf("B站弹幕采集已启动 room=%s host=%s", c.webRID, host)
		}
		biliParsePackets(data, func(op int32, body []byte) {
			switch op {
			case 5:
				c.biliDispatchMsg(body)
			case 3: // 人气值
				// 暂不处理
			}
		})
	}
}

// roomLive 只读录制会话注入的本地状态，不再自己请求平台接口。
// 录制会话仍在运行（有本地状态）即主播在播；未注入状态时按存活处理（由停止信号决定退出）。
func (c *DanmakuCollector) roomLive() bool {
	c.stateMu.Lock()
	hasFn := c.stateFn != nil
	c.stateMu.Unlock()
	if !hasFn {
		return true
	}
	return c.localState() != nil
}


type biliDanmuConf struct {
	Token string
	Hosts []string
}

func biliFetchDanmuConf(roomID string) (*biliDanmuConf, error) {
	url := biliAPIBase + "/room/v1/Danmu/getConf?room_id=" + roomID + "&platform=pc&player=web"
	body, err := biliGet(url, roomID, "")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Token          string `json:"token"`
			Host           string `json:"host"`
			HostServerList []struct {
				Host    string `json:"host"`
				WssPort int    `json:"wss_port"`
			} `json:"host_server_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析 B站 弹幕配置失败: %w", err)
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("B站弹幕配置接口返回 code=%d", resp.Code)
	}
	conf := &biliDanmuConf{Token: resp.Data.Token}
	for _, h := range resp.Data.HostServerList {
		if h.Host == "" {
			continue
		}
		port := h.WssPort
		if port <= 0 {
			port = 443
		}
		conf.Hosts = append(conf.Hosts, h.Host+":"+strconv.Itoa(port))
	}
	if len(conf.Hosts) == 0 && resp.Data.Host != "" {
		conf.Hosts = append(conf.Hosts, resp.Data.Host+":443")
	}
	if len(conf.Hosts) == 0 {
		return nil, errors.New("B站弹幕服务器列表为空")
	}
	return conf, nil
}

// biliBuildPacket 构造 B站 直播弹幕协议包头（16 字节）+ body。
func biliBuildPacket(op int32, body []byte) []byte {
	buf := make([]byte, 16+len(body))
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(buf)))
	binary.BigEndian.PutUint16(buf[4:6], 16)
	binary.BigEndian.PutUint16(buf[6:8], 1)
	binary.BigEndian.PutUint32(buf[8:12], uint32(op))
	binary.BigEndian.PutUint32(buf[12:16], 1)
	copy(buf[16:], body)
	return buf
}

// biliParsePackets 解析一个或多个连续的数据包；protover 2/3（zlib/brotli）会递归展开。
// emit(op, body) 只对非压缩业务消息（op=5 等）触发。
func biliParsePackets(data []byte, emit func(op int32, body []byte)) {
	for len(data) >= 16 {
		total := int(binary.BigEndian.Uint32(data[0:4]))
		hdrLen := int(binary.BigEndian.Uint16(data[4:6]))
		ver := int(binary.BigEndian.Uint16(data[6:8]))
		op := int32(binary.BigEndian.Uint32(data[8:12]))
		if hdrLen < 16 || total < hdrLen || total > len(data) {
			return
		}
		body := data[hdrLen:total]
		switch {
		case op == 5 && ver == 2:
			if r, err := zlib.NewReader(bytes.NewReader(body)); err == nil {
				inner, _ := io.ReadAll(r)
				_ = r.Close()
				biliParsePackets(inner, emit)
			}
		case op == 5 && ver == 3:
			inner, _ := io.ReadAll(brotli.NewReader(bytes.NewReader(body)))
			biliParsePackets(inner, emit)
		default:
			emit(op, body)
		}
		data = data[total:]
	}
}

// biliDispatchMsg 解析一条业务消息（JSON），转成统一的弹幕事件。
func (c *DanmakuCollector) biliDispatchMsg(body []byte) {
	var head struct {
		Cmd string `json:"cmd"`
	}
	if json.Unmarshal(body, &head) != nil {
		return
	}
	cmd := head.Cmd
	if i := strings.Index(cmd, ":"); i >= 0 {
		cmd = cmd[:i]
	}
	switch cmd {
	case "DANMU_MSG":
		var m struct {
			Info []json.RawMessage `json:"info"`
		}
		if json.Unmarshal(body, &m) != nil || len(m.Info) < 3 {
			return
		}
		var text string
		_ = json.Unmarshal(m.Info[1], &text)
		user := ""
		var userArr []json.RawMessage
		if json.Unmarshal(m.Info[2], &userArr) == nil && len(userArr) > 1 {
			_ = json.Unmarshal(userArr[1], &user)
		}
		c.emit("chat", user, strings.TrimSpace(text))
	case "SEND_GIFT":
		if !c.cfg.ShowGifts {
			return
		}
		var m struct {
			Data struct {
				Uname     string `json:"uname"`
				GiftName  string `json:"giftName"`
				Num       int    `json:"num"`
				ComboSend struct {
					ComboNum int `json:"combo_num"`
				} `json:"combo_send"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &m) != nil || m.Data.GiftName == "" {
			return
		}
		n := m.Data.Num
		if m.Data.ComboSend.ComboNum > n {
			n = m.Data.ComboSend.ComboNum
		}
		if n <= 0 {
			n = 1
		}
		c.emit("gift", m.Data.Uname, fmt.Sprintf("送出 %s x%d", m.Data.GiftName, n))
	case "INTERACT_WORD":
		if !c.cfg.ShowEnter {
			return
		}
		var m struct {
			Data struct {
				Uname   string `json:"uname"`
				MsgType int    `json:"msg_type"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &m) != nil || m.Data.Uname == "" {
			return
		}
		if m.Data.MsgType == 1 {
			c.emit("enter", m.Data.Uname, m.Data.Uname+" 来了")
		}
	case "SUPER_CHAT_MESSAGE":
		var m struct {
			Data struct {
				Message  string `json:"message"`
				UserInfo struct {
					Uname string `json:"uname"`
				} `json:"user_info"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &m) != nil || strings.TrimSpace(m.Data.Message) == "" {
			return
		}
		c.emit("chat", m.Data.UserInfo.Uname, "SC: "+strings.TrimSpace(m.Data.Message))
	}
}
