package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DouyinState 房间实时状态（抖音/B站共用）
type DouyinState struct {
	Platform    string // douyin | bilibili
	Referer     string // 拉流时需要的 Referer
	RoomID      string
	WebRID      string
	Nickname    string
	Title       string
	IsLive      bool
	Status      int
	StreamURL   string // 实际录制使用的流地址（FLV 或 HLS）
	FlvURL      string // FLV 拉流地址（部分房间是 HEVC-in-FLV，通用 ffmpeg 解不了）
	HLSURL      string // HLS(m3u8) 拉流地址，作为通用兜底
	QualityKeys []string
	UpdatedAt   time.Time
}

// fetchRoomState 按平台分发：抖音走 douyin.go，B站走 bilibili.go。
func fetchRoomState(platform, rid, cookie string) (*DouyinState, error) {
	if platform == "bilibili" {
		return fetchBilibiliRoomFn(rid, cookie)
	}
	return fetchDouyinRoom(rid, cookie)
}

// fetchBilibiliRoomFn 通过变量注入便于测试替换
var fetchBilibiliRoomFn = fetchBilibiliRoom

// platformName 返回平台中文名
func platformName(platform string) string {
	if platform == "bilibili" {
		return "B站"
	}
	return "抖音"
}

// streamReferer 录制拉流时使用的 Referer
func streamReferer(platform string) string {
	if platform == "bilibili" {
		return "https://live.bilibili.com/"
	}
	return "https://live.douyin.com/"
}

func streamUA(platform string) string {
	if platform == "bilibili" {
		return biliUA
	}
	return douyinUA
}

var (
	dyClientMu sync.Mutex
	dyClient   *http.Client
	dyTTWID    string
	dyTTWIDAt  time.Time
	dyPushID   string // 匿名会话的 user_unique_id（直播间根页面下发，弹幕 websocket 需要）
)

const douyinUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// douyinPushID 返回最近一次根页面会话里拿到的 user_unique_id。
func douyinPushID() string {
	dyClientMu.Lock()
	defer dyClientMu.Unlock()
	return dyPushID
}

// douyinDo 发送请求并读取响应体（自动处理 gzip）。
func douyinDo(req *http.Request) (string, error) {
	resp, err := getDouyinClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, gerr := gzip.NewReader(resp.Body)
		if gerr == nil {
			defer gz.Close()
			reader = gz
		}
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func getDouyinClient() *http.Client {
	dyClientMu.Lock()
	defer dyClientMu.Unlock()
	if dyClient == nil {
		jar, _ := cookiejar.New(nil)
		dyClient = &http.Client{
			Timeout: 20 * time.Second,
			Jar:     jar,
		}
	}
	return dyClient
}

func douyinGet(url, cookie string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", douyinUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://live.douyin.com/")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	return douyinDo(req)
}

// douyinPost 带表单的 POST（用于 /webcast/room/web/enter/，该接口只接受 POST）。
func douyinPost(url, form, cookie string) (string, error) {
	req, err := http.NewRequest("POST", url, strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", douyinUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://live.douyin.com/")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	return douyinDo(req)
}

func ensureTTWID(cookie string) (string, error) {
	dyClientMu.Lock()
	if dyTTWID != "" && time.Since(dyTTWIDAt) < 30*time.Minute {
		c := dyTTWID
		dyClientMu.Unlock()
		logDebug("[抖音] 复用缓存的 ttwid")
		return composeDouyinCookie(c, cookie), nil
	}
	dyClientMu.Unlock()
	logDebug("[抖音] 请求根页面刷新 ttwid")

	req, err := http.NewRequest("GET", "https://live.douyin.com/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", douyinUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	resp, err := getDouyinClient().Do(req)
	if err != nil {
		return "", err
	}
	var bodyReader io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		if gz, gerr := gzip.NewReader(resp.Body); gerr == nil {
			defer gz.Close()
			bodyReader = gz
		}
	}
	bodyBytes, _ := io.ReadAll(bodyReader)
	resp.Body.Close()
	ttwid := ""
	for _, c := range resp.Cookies() {
		if c.Name == "ttwid" {
			ttwid = c.Value
		}
	}
	if ttwid == "" {
		for _, sc := range resp.Header.Values("Set-Cookie") {
			if strings.Contains(sc, "ttwid=") {
				part := sc[strings.Index(sc, "ttwid=")+len("ttwid="):]
				if i := strings.Index(part, ";"); i >= 0 {
					part = part[:i]
				}
				ttwid = part
				break
			}
		}
	}
	if ttwid == "" {
		return "", errors.New("未获取到 ttwid cookie")
	}
	pushID := ""
	if m := reDyUserUnique.FindSubmatch(bodyBytes); len(m) >= 2 {
		pushID = string(m[1])
	}
	dyClientMu.Lock()
	dyTTWID = ttwid
	dyTTWIDAt = time.Now()
	if pushID != "" {
		dyPushID = pushID
	}
	dyClientMu.Unlock()
	return composeDouyinCookie(ttwid, cookie), nil
}

// composeDouyinCookie 把匿名 ttwid 和用户 Cookie 拼成完整 Cookie 头（用户 Cookie 已含 ttwid 时用用户的）。
func composeDouyinCookie(ttwid, cookie string) string {
	if cookie != "" {
		if strings.Contains(cookie, "ttwid=") {
			return cookie
		}
		return "ttwid=" + ttwid + "; " + cookie
	}
	return "ttwid=" + ttwid
}

var (
	reStatus    = regexp.MustCompile(`id_str\\":\\"(\d+)\\",\\"status\\":(\d+),\\"status_str\\":\\"(\d+)\\",\\"title\\":\\"(.*?)\\",\\"user_count_str\\":\\"(.*?)\\"`)
	reWebRID    = regexp.MustCompile(`web_rid\\":\\"(\d+)\\"`)
	reRoomID    = regexp.MustCompile(`roomId\\":\\"(\d+)\\"`)
	reNickname  = regexp.MustCompile(`\\"nickname\\":\\"([^"\\]{1,80})\\"`)
	reFlvURL     = regexp.MustCompile(`\\"(FULL_HD1|HD1|SD1|SD2|LD1)\\":\\"((?:[^"\\]|\\.)*?)\\"`)
	reWebStream  = regexp.MustCompile(`\\"web_stream_url\\":\{\\"flv_pull_url\\":\{(.*?)\}\}`)
	reStreamURL  = regexp.MustCompile(`\\"stream_url\\":\{\\"flv_pull_url\\":\{(.*?)\}\}`)
	reHLSMap     = regexp.MustCompile(`\\"hls_pull_url_map\\":\{(.*?)\}`)
	reHLSSingle  = regexp.MustCompile(`\\"hls_pull_url\\":\\"((?:[^"\\]|\\.)*?)\\"`)
	// 根页面内嵌的匿名用户唯一 ID（弹幕 websocket 的 user_unique_id / push_id）
	reDyUserUnique = regexp.MustCompile(`user_unique_id\\":\\"(\d+)\\"`)
)

func unescapeDouyinURL(u string) string {
	u = strings.ReplaceAll(u, `\/`, "/")
	// 处理 \uXXXX 形式（如 \u0026 -> &、\u003d -> =）
	if strings.Contains(u, `\u`) {
		var b strings.Builder
		for i := 0; i < len(u); {
			if i+6 <= len(u) && u[i] == '\\' && u[i+1] == 'u' {
				if v, err := strconv.ParseUint(u[i+2:i+6], 16, 32); err == nil {
					b.WriteRune(rune(v))
					i += 6
					continue
				}
			}
			b.WriteByte(u[i])
			i++
		}
		u = b.String()
	}
	u = strings.ReplaceAll(u, `\u0026`, "&")
	return u
}

// fetchDouyinRoom 抓取直播间页面，解析状态、房间号、主播名和拉流地址。
// 通过包级变量便于测试注入模拟实现。
var fetchDouyinRoom = fetchDouyinRoomReal

// 以下三个包级变量用于把网络调用隔离成可测试的钩子（生产环境即真实实现）
var (
	douyinGetFn       = douyinGet
	ensureTTWIDFn     = ensureTTWID
	fetchDouyinEnterFn = fetchDouyinRoomEnter
)

// resetDouyinSession 清掉缓存的 ttwid 与带 cookie jar 的 HTTP 客户端，
// 用于页面返回空壳/风控时换一套干净会话重试。
func resetDouyinSession() {
	dyClientMu.Lock()
	dyClient = nil
	dyTTWID = ""
	dyTTWIDAt = time.Time{}
	dyPushID = ""
	dyClientMu.Unlock()
}

// parseDouyinPage 把直播间页面里内嵌的 JSON 解析进 state；返回是否识别出了房间信息。
func parseDouyinPage(state *DouyinState, body string) bool {
	matched := false
	if m := reRoomID.FindStringSubmatch(body); len(m) >= 2 && m[1] != "" {
		state.RoomID = m[1]
		matched = true
	}
	if m := reWebRID.FindStringSubmatch(body); len(m) >= 2 {
		state.WebRID = m[1]
	}
	if m := reStatus.FindStringSubmatch(body); len(m) >= 6 {
		state.RoomID = m[1]
		fmt.Sscanf(m[2], "%d", &state.Status)
		state.IsLive = state.Status == 2
		state.Title = strings.ReplaceAll(m[4], `\"`, `"`)
		if state.Title == "" {
			state.Title = m[4]
		}
		matched = true
	}
	if state.Nickname == "" {
		for _, m := range reNickname.FindAllStringSubmatch(body, -1) {
			if len(m) < 2 {
				continue
			}
			n := strings.TrimSpace(m[1])
			if n == "" || n == "$undefined" || strings.HasPrefix(n, "$") {
				continue
			}
			state.Nickname = n
			matched = true
			break
		}
	}
	if state.IsLive {
		if m := reWebStream.FindStringSubmatch(body); len(m) >= 2 {
			state.FlvURL, state.QualityKeys = pickFlv(m[1])
		}
		if state.FlvURL == "" {
			if m := reStreamURL.FindStringSubmatch(body); len(m) >= 2 {
				state.FlvURL, state.QualityKeys = pickFlv(m[1])
			}
		}
		state.HLSURL = pickHLS(body)
		// FLV 优先（兼容性最好）；但抖音部分房间的 FLV 视频编码是通用 ffmpeg 不支持的
		// HEVC-in-FLV（报 "Video codec (c) is not implemented"），这种情况改用 HLS。
		if state.FlvURL != "" && ffmpegReadsFLV(state.WebRID, state.FlvURL) {
			state.StreamURL = state.FlvURL
		} else if state.HLSURL != "" {
			state.StreamURL = state.HLSURL
			logInf("[%s] FLV 流编码不受本机 ffmpeg 支持，改用 HLS 地址录制", state.WebRID)
		} else if state.FlvURL != "" {
			state.StreamURL = state.FlvURL
		}
	}
	return matched
}

// dyParseFailLogs 记录每个房间上次打印“页面解析失败”日志的时间，避免每 15 秒轮询刷一条。
var (
	dyParseFailLogMu sync.Mutex
	dyParseFailLogs  = map[string]time.Time{}
)

func dyLogParseFail(webRID, format string, args ...any) {
	dyParseFailLogMu.Lock()
	last, ok := dyParseFailLogs[webRID]
	now := time.Now()
	should := !ok || now.Sub(last) > 10*time.Minute
	if should {
		dyParseFailLogs[webRID] = now
	}
	dyParseFailLogMu.Unlock()
	if should {
		logWrn(format, args...)
	}
}

// douyinEnterResp 是 /webcast/room/web/enter/ 接口返回中我们用到的字段。
type douyinEnterResp struct {
	StatusCode int `json:"status_code"`
	Data       struct {
		User struct {
			Nickname string `json:"nickname"`
		} `json:"user"`
		Data []struct {
			IDStr  string `json:"id_str"`
			Status int    `json:"status"`
			Title  string `json:"title"`
			Owner  struct {
				Nickname string `json:"nickname"`
			} `json:"owner"`
			StreamURL struct {
				FlvPullURL      map[string]string `json:"flv_pull_url"`
				HlsPullURL      map[string]string `json:"hls_pull_url_map"`
				HlsSingle       string            `json:"hls_pull_url"`
				LiveCoreSDKData struct {
					PullData struct {
						StreamData string `json:"stream_data"`
					} `json:"pull_data"`
				} `json:"live_core_sdk_data"`
			} `json:"stream_url"`
		} `json:"data"`
	} `json:"data"`
}

// parseDouyinEnter 把 /webcast/room/web/enter/ 的 JSON 解析进 state；返回是否识别出房间。
func parseDouyinEnter(state *DouyinState, body string) bool {
	var resp douyinEnterResp
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return false
	}
	if resp.StatusCode != 0 || len(resp.Data.Data) == 0 {
		return false
	}
	room := resp.Data.Data[0]
	if room.IDStr == "" {
		return false
	}
	state.RoomID = room.IDStr
	state.Status = room.Status
	state.IsLive = room.Status == 2
	state.Title = room.Title
	state.Nickname = room.Owner.Nickname
	if state.Nickname == "" {
		state.Nickname = resp.Data.User.Nickname
	}
	if !state.IsLive {
		return true
	}
	state.FlvURL, state.HLSURL, state.QualityKeys = pickDouyinStreams(
		room.StreamURL.FlvPullURL, room.StreamURL.HlsPullURL, room.StreamURL.HlsSingle,
		room.StreamURL.LiveCoreSDKData.PullData.StreamData)
	chooseDouyinStream(state)
	return true
}

// pickDouyinStreams 从 enter 接口的 stream_url 各字段里挑 FLV/HLS 地址。
// 优先 live_core_sdk_data.pull_data.stream_data 里的 origin 档（比 flv_pull_url 的档位更全），
// 其次按 FULL_HD1 → HD1 → SD1 → SD2 → LD1 的顺序。
func pickDouyinStreams(flvMap, hlsMap map[string]string, hlsSingle, streamData string) (flv, hls string, keys []string) {
	order := []string{"FULL_HD1", "HD1", "SD1", "SD2", "LD1"}
	originFlv, originHls := douyinOriginStreams(streamData)
	if originFlv != "" {
		flv = originFlv
	}
	for _, k := range order {
		if flv == "" && flvMap[k] != "" {
			flv = flvMap[k]
		}
	}
	if originHls != "" {
		hls = originHls
	}
	for _, k := range order {
		if hls == "" && hlsMap[k] != "" {
			hls = hlsMap[k]
		}
	}
	if hls == "" {
		hls = hlsSingle
	}
	for k := range flvMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return flv, hls, keys
}

// chooseDouyinStream 在 FLV 与 HLS 之间决定实际录制地址（FLV 优先，HEVC-in-FLV 回退 HLS）。
func chooseDouyinStream(state *DouyinState) {
	if state.FlvURL != "" && ffmpegReadsFLV(state.WebRID, state.FlvURL) {
		state.StreamURL = state.FlvURL
	} else if state.HLSURL != "" {
		state.StreamURL = state.HLSURL
	} else if state.FlvURL != "" {
		state.StreamURL = state.FlvURL
	}
}

// douyinOriginStreams 从 live_core_sdk_data.pull_data.stream_data 里取 origin 档的 FLV/HLS 地址。
func douyinOriginStreams(streamData string) (flv, hls string) {
	if streamData == "" {
		return "", ""
	}
	var sd struct {
		Data map[string]struct {
			Main struct {
				Flv string `json:"flv"`
				Hls string `json:"hls"`
			} `json:"main"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(streamData), &sd); err != nil {
		return "", ""
	}
	if v, ok := sd.Data["origin"]; ok {
		flv = v.Main.Flv
		hls = v.Main.Hls
	}
	return flv, hls
}

// fetchDouyinRoomEnter 走 POST /webcast/room/web/enter/ 接口获取房间信息。
// 直播间页面（live.douyin.com/<rid>）对部分出口 IP 有较强风控，会返回不含房间数据的空壳页；
// 该接口同样公开、无需登录，但风控宽松得多，作为页面解析失败时的兜底。
func fetchDouyinRoomEnter(webRID, cookie string) (*DouyinState, error) {
	state := &DouyinState{
		Platform:  "douyin",
		Referer:   "https://live.douyin.com/",
		WebRID:    webRID,
		UpdatedAt: time.Now(),
	}
	form := url.Values{"web_rid": {webRID}, "aid": {"6383"}}.Encode()
	body, err := douyinPost("https://live.douyin.com/webcast/room/web/enter/", form, cookie)
	if err != nil {
		logDebug("[抖音] enter 接口请求失败 rid=%s: %v", webRID, err)
		return state, fmt.Errorf("抖音 enter 接口请求失败: %v", err)
	}
	logDebug("[抖音] enter 接口返回 rid=%s 字节=%d", webRID, len(body))
	if !parseDouyinEnter(state, body) {
		return state, fmt.Errorf("抖音 enter 接口返回 %d 字节但未解析出房间数据", len(body))
	}
	if state.IsLive && state.StreamURL == "" {
		return state, errors.New("未提取到有效流地址")
	}
	return state, nil
}

// fetchDouyinRoomReal 获取抖音房间信息，三层兜底（任一层成功即返回）：
//
//  1. 首选 POST /webcast/room/web/enter/ 接口：公开、无需登录，对出口 IP 的风控宽松得多
//     （页面被风控时该接口通常仍能拿到房间信息与流地址）；
//  2. enter 失败 → 请求直播间页面 live.douyin.com/<rid>（双栈，系统按优先级选 v4/v6）；
//     解析失败时重置会话重试页面一次；
//  3. 页面仍失败 → 强制只走 IPv6 再请求一次页面（容器用 host 网络模式时拥有 IPv6 路由，
//     而抖音对 IPv6 出口的页面风控较宽松）。这一层在 enter 与页面都被封时救回。
//
// 每层都有明确日志，便于排查是哪条路径在生效。
func fetchDouyinRoomReal(webRID, cookie string) (*DouyinState, error) {
	ck, err := ensureTTWIDFn(cookie)
	if err != nil {
		return nil, err
	}
	newState := func() *DouyinState {
		return &DouyinState{
			Platform:  "douyin",
			Referer:   "https://live.douyin.com/",
			WebRID:    webRID,
			UpdatedAt: time.Now(),
		}
	}
	pageURL := "https://live.douyin.com/" + webRID
	state := newState()

	// 第一层：直播间页面（页面优先；enter 接口仅作兜底）
	if body, perr := douyinGetFn(pageURL, ck); perr == nil {
		logDebug("[抖音] 页面返回 rid=%s 字节=%d", webRID, len(body))
		if parseDouyinPage(state, body) {
			if state.IsLive && state.StreamURL == "" {
				return state, errors.New("未提取到有效流地址")
			}
			logDebug("[抖音] 页面解析成功 rid=%s nick=%s live=%v", webRID, state.Nickname, state.IsLive)
			return state, nil
		}
		logDebug("[抖音] 页面解析失败 rid=%s 字节=%d", webRID, len(body))
		dyLogParseFail(webRID, "抖音页面未解析出房间信息（页面 %d 字节），重置会话后重试 rid=%s", len(body), webRID)
	} else {
		logDebug("[抖音] 页面请求失败 rid=%s: %v", webRID, perr)
	}
	// 重置会话后重试页面一次
	resetDouyinSession()
	ck2, err2 := ensureTTWIDFn(cookie)
	if err2 != nil {
		return state, fmt.Errorf("获取抖音会话失败: %v", err2)
	}
	if body2, err3 := douyinGetFn(pageURL, ck2); err3 == nil {
		state = newState()
		if parseDouyinPage(state, body2) {
			if state.IsLive && state.StreamURL == "" {
				return state, errors.New("未提取到有效流地址")
			}
			logDebug("[抖音] 重试页面解析成功 rid=%s nick=%s live=%v", webRID, state.Nickname, state.IsLive)
			return state, nil
		}
		logDebug("[抖音] 重试页面解析失败 rid=%s", webRID)
	}

	// 第二层兜底：enter 接口（页面两次都失败时才走，避免无谓请求加重风控）
	est, eerr := fetchDouyinEnterFn(webRID, ck2)
	if eerr == nil && est != nil {
		if est.IsLive && est.StreamURL == "" {
			eerr = errors.New("enter 接口未提取到有效流地址")
		} else {
			logDebug("[抖音] enter 接口获取成功 rid=%s nick=%s live=%v", webRID, est.Nickname, est.IsLive)
			return est, nil
		}
	}
	if eerr == nil {
		eerr = errors.New("enter 接口无结果")
	}
	logDebug("[抖音] enter 接口失败 rid=%s: %v", webRID, eerr)

	// 第三层兜底：强制只走 IPv6 再请求一次页面
	if v6state, v6ok := tryDouyinPageV6(pageURL, ck2, webRID); v6ok {
		return v6state, nil
	}
	dyLogParseFail(webRID, "抖音页面、enter 接口与强制 IPv6 均未解析出房间信息 rid=%s", webRID)
	return state, fmt.Errorf("解析抖音直播间失败：页面与 enter 接口均未解析出房间数据（enter: %v）", eerr)
}

// tryDouyinPageV6 第三层兜底：强制只走 IPv6 请求直播间页面并解析。
// 容器需有 IPv6 路由（host 网络模式）才会成功；bridge 模式下无 IPv6 路由会直接失败，不影响现有逻辑。
func tryDouyinPageV6(pageURL, cookie, webRID string) (*DouyinState, bool) {
	body, err := douyinGetV6(pageURL, cookie)
	if err != nil {
		// 没有 IPv6 路由 / 域名无 AAAA 记录时安静降级，不刷屏
		logDebug("[抖音] 强制 IPv6 页面请求失败 rid=%s: %v", webRID, err)
		return nil, false
	}
	logDebug("[抖音] 强制 IPv6 页面返回 rid=%s 字节=%d", webRID, len(body))
	st := &DouyinState{
		Platform:  "douyin",
		Referer:   "https://live.douyin.com/",
		WebRID:    webRID,
		UpdatedAt: time.Now(),
	}
	if !parseDouyinPage(st, body) {
		logWrn("抖音强制 IPv6 页面返回 %d 字节但未解析出房间信息 rid=%s", len(body), webRID)
		return nil, false
	}
	logInf("抖音 enter 与页面均失败（IPv4 风控），已改走强制 IPv6 获取房间信息 rid=%s nick=%s live=%v", webRID, st.Nickname, st.IsLive)
	return st, true
}

// douyinV6Client 缓存的“只拨 IPv6”HTTP 客户端（net.Dialer 可并发复用，sync.Once 保证只建一次）。
var (
	douyinV6ClientOnce sync.Once
	douyinV6Client     *http.Client
)

func getDouyinV6Client() *http.Client {
	douyinV6ClientOnce.Do(func() {
		dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		transport := &http.Transport{
			// 自定义 DialContext：解析域名后只连 IPv6 地址，跳过 IPv4，实现“强制 IPv6”。
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				var firstErr error
				for _, a := range addrs {
					if a.IP.To4() != nil {
						continue // 跳过 IPv4
					}
					conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(a.IP.String(), port))
					if err == nil {
						return conn, nil
					}
					if firstErr == nil {
						firstErr = err
					}
				}
				if firstErr != nil {
					return nil, firstErr
				}
				return nil, fmt.Errorf("域名 %s 未解析到 IPv6 地址（容器可能未启用 IPv6）", host)
			},
		}
		douyinV6Client = &http.Client{Transport: transport, Timeout: 20 * time.Second}
	})
	return douyinV6Client
}

// douyinGetV6 强制走 IPv6 的 GET 请求，自动处理 gzip。
func douyinGetV6(url, cookie string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", douyinUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://live.douyin.com/")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := getDouyinV6Client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		if gz, gerr := gzip.NewReader(resp.Body); gerr == nil {
			defer gz.Close()
			reader = gz
		}
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// pickHLS 从直播间页面提取 HLS(m3u8) 地址：优先 hls_pull_url_map 的 FULL_HD1，其次 hls_pull_url 单字段。
func pickHLS(body string) string {
	if m := reHLSMap.FindStringSubmatch(body); len(m) >= 2 {
		u, _ := pickFlv(m[1])
		if u != "" {
			return u
		}
	}
	if m := reHLSSingle.FindStringSubmatch(body); len(m) >= 2 {
		return unescapeDouyinURL(m[1])
	}
	return ""
}

// flvCodecCache 记录每个房间的 FLV 可用性（key=webRID），避免每次轮询都探测。
type flvProbeEntry struct {
	ok        bool
	checkedAt time.Time
}

var (
	flvProbeMu sync.Mutex
	flvProbe   = map[string]flvProbeEntry{}
)

// ffmpegReadsFLV 用 ffprobe 快速探测 FLV 流是否能被本机 ffmpeg 识别出视频流。
// 探测失败（或超时）时返回 false，让调用方回退到 HLS；结果按房间缓存 10 分钟。
func ffmpegReadsFLV(webRID, url string) bool {
	flvProbeMu.Lock()
	if e, hit := flvProbe[webRID]; hit && time.Since(e.checkedAt) < 10*time.Minute {
		flvProbeMu.Unlock()
		return e.ok
	}
	flvProbeMu.Unlock()

	ok := probeFLV(url)
	flvProbeMu.Lock()
	if len(flvProbe) > 64 {
		flvProbe = map[string]flvProbeEntry{}
	}
	flvProbe[webRID] = flvProbeEntry{ok: ok, checkedAt: time.Now()}
	flvProbeMu.Unlock()
	return ok
}

// forceReprobeDouyinFLV 清掉某个房间的 FLV 探测缓存，让下次选流重新 ffprobe 探测。
// 用于录制中途发现码流损坏（比如 HLS 拉流中途换了编码）后，强制重新选择地址。
func forceReprobeDouyinFLV(webRID string) {
	flvProbeMu.Lock()
	delete(flvProbe, webRID)
	flvProbeMu.Unlock()
}

// probeFLV 运行 ffprobe 探测 FLV 是否含可识别的视频流（H.264/HEVC 等）。
func probeFLV(url string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	args := []string{
		"-v", "error",
		"-headers", "Referer: https://live.douyin.com/\r\n",
		"-user_agent", douyinUA,
		"-rw_timeout", "8000000",
		"-show_entries", "stream=codec_type,codec_name",
		"-of", "csv=p=0",
		url,
	}
	cmd := exec.CommandContext(ctx, "ffprobe", args...)
	out, _ := cmd.CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "video,") {
			name := strings.TrimPrefix(line, "video,")
			if name != "" && name != "unknown" && name != "none" {
				return true
			}
		}
	}
	return false
}

func pickFlv(dict string) (string, []string) {
	pairs := reFlvURL.FindAllStringSubmatch(dict, -1)
	if len(pairs) == 0 {
		return "", nil
	}
	flvURLs := map[string]string{}
	var keys []string
	hlsURLs := map[string]string{}
	for _, p := range pairs {
		k := p[1]
		u := unescapeDouyinURL(p[2])
		isHLS := strings.Contains(strings.ToLower(u), ".m3u8")
		if isHLS {
			if _, ok := hlsURLs[k]; !ok {
				hlsURLs[k] = u
			}
			continue
		}
		if _, ok := flvURLs[k]; !ok {
			keys = append(keys, k)
			flvURLs[k] = u
		}
	}
	order := []string{"FULL_HD1", "HD1", "SD1", "SD2", "LD1"}
	for _, k := range order {
		if u, ok := flvURLs[k]; ok {
			return u, keys
		}
	}
	if len(hlsURLs) > 0 {
		for _, k := range order {
			if u, ok := hlsURLs[k]; ok {
				return u, keys
			}
		}
	}
	return "", keys
}
