package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jwwsjlm/douyinLive/v2/generated/douyin"
	"github.com/jwwsjlm/douyinLive/v2/generated/new_douyin"
	"github.com/jwwsjlm/douyinLive/v2/jsScript"
	"github.com/jwwsjlm/douyinLive/v2/utils"
	"google.golang.org/protobuf/proto"
)

// 抖音弹幕采集（自实现 websocket 客户端）。
//
// 之前直接用 douyinLive 库的 NewDouyinLive/Start，它内部会去抓 live.douyin.com/<rid> 页面并正则提取
// roomId/user_unique_id。极空间等出口 IP 被抖音页面风控时，页面只返回 6KB 空壳，库直接返回“未开播”，
// 弹幕永远起不来。实测发现：
//   - 根页面 live.douyin.com/ 是正常的，能拿到 ttwid 与匿名 user_unique_id；
//   - POST /webcast/room/web/enter/ 接口不受页面风控影响，能拿到真实 room_id 与拉流地址；
//   - 弹幕 websocket 用 room_id + user_unique_id + sign 就能连上并收到消息（弹幕通道不受页面风控影响）。
// 所以这里自己实现弹幕连接：房间信息走 enter 接口，websocket URL 与签名复用 douyinLive 的 jsScript/utils。

const douyinWSUrlTemplate = "wss://webcast5-ws-web-lf.douyin.com/webcast/im/push/v2/" +
	"?app_name=douyin_web&version_code=180800&webcast_sdk_version=1.0.14-beta.0" +
	"&update_version_code=1.0.14-beta.0&compress=gzip&device_platform=web" +
	"&cookie_enabled=true&screen_width=1920&screen_height=1080&browser_language=zh-CN" +
	"&browser_platform=Win32&browser_name=Mozilla&browser_version=%s&browser_online=true" +
	"&tz_name=Asia/Shanghai&cursor=d-1_u-1_fh-7383731312643626035_t-1719159695790_r-1" +
	"&internal_ext=internal_src:dim|wss_push_room_id:%s|wss_push_did:%s|first_req_ms:%d" +
	"|fetch_time:%d|seq:1|wss_info:0-%d-0-0|wrds_v:7382620942951772256&host=https://live.douyin.com" +
	"&aid=6383&live_id=1&did_rule=3&endpoint=live_pc&support_wrds=1&user_unique_id=%s" +
	"&im_path=/webcast/im/fetch/&identity=audience&need_persist_msg_count=15" +
	"&insert_task_id=&live_reason=&room_id=%s&heartbeatDuration=0&signature=%s"

const douyinWSHeartbeat = 20 * time.Second

var douyinJSLoaded sync.Once

// douyinWSConn 封装一条抖音弹幕 websocket 连接。
type douyinWSConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
}

func (w *douyinWSConn) write(data []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.conn == nil {
		return errors.New("连接已关闭")
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return w.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (w *douyinWSConn) ping() error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.conn == nil {
		return errors.New("连接已关闭")
	}
	return w.conn.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(5*time.Second))
}

func (w *douyinWSConn) close() {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.conn != nil {
		_ = w.conn.Close()
	}
}

// buildDouyinWSURL 构造带签名的弹幕 websocket 地址。
// roomID 为房间真实 id_str，pushID 为匿名 user_unique_id（来自根页面）。
func buildDouyinWSURL(roomID, pushID, ua string) string {
	fetchTime := time.Now().UnixNano() / int64(time.Millisecond)
	browserInfo := ua
	if parts := strings.SplitN(ua, "Mozilla", 2); len(parts) == 2 {
		browserInfo = parts[1]
	}
	parsedBrowser := strings.ReplaceAll(browserInfo, " ", "%20")
	signature := jsScript.ExecuteJS(utils.GetxMSStub(utils.NewOrderedMap(roomID, pushID)))
	return fmt.Sprintf(douyinWSUrlTemplate,
		parsedBrowser, roomID, pushID, fetchTime, fetchTime, fetchTime,
		pushID, roomID, signature)
}

// douyinEnsureJS 初始化签名用的 goja 运行环境（全局只加载一次）。
func douyinEnsureJS() error {
	var firstErr error
	douyinJSLoaded.Do(func() {
		firstErr = jsScript.LoadGoja(douyinUA)
	})
	if firstErr != nil {
		// 加载失败时允许下次重试
		douyinJSLoaded = sync.Once{}
	}
	return firstErr
}

// 抖音弹幕 websocket 重连退避参数：
//   - 按关闭码/握手状态分类决定基准延迟（1006→1.5s、1001→2s、1012→3s、1013→5s、风控页→6s）；
//   - 连续失败按指数退避（基准 × 2^(n-1)，上限 60s），各关闭码另有保底延迟；
//   - 每次延迟再加 0~1.2s 随机抖动，避免多个房间同一秒扎堆重连；
//   - 风控页或 1013（稍后再试）轮换 UA，连续失败 >3 次重建抖音会话（换 ttwid）。
const (
	douyinReconnectMax    = 60 * time.Second
	douyinReconnectJitter = 1200 * time.Millisecond
)

// douyinUAPool 抖音弹幕连接可轮换的 UA（第 0 项与默认 douyinUA 一致）。
var douyinUAPool = []string{
	douyinUA,
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
}

// douyinConnOutcome 一次抖音弹幕连接的结果（供重连决策使用）。
type douyinConnOutcome struct {
	connected bool // 握手是否成功
	closeCode int  // websocket 关闭码（读错误为 *websocket.CloseError 时）
	httpCode  int  // 握手被拒时的 HTTP 状态码（风控/限流）
	offline   bool // 收到「直播间已关闭」控制消息
}

// douyinCurrentUA 返回当前槽位的 UA（连续失败时由 rotateDouyinUA 轮换）。
func (c *DanmakuCollector) douyinCurrentUA() string {
	slot := c.dyUASlot % len(douyinUAPool)
	if slot < 0 {
		slot = 0
	}
	return douyinUAPool[slot]
}

// rotateDouyinUA 换到下一个 UA 槽位，降低连续失败时被平台按 UA 拦截的概率。
func (c *DanmakuCollector) rotateDouyinUA() {
	c.dyUASlot = (c.dyUASlot + 1) % len(douyinUAPool)
}

// stopRequested 是否已收到停止信号。
func (c *DanmakuCollector) stopRequested() bool {
	select {
	case <-c.stopCh:
		return true
	default:
		return false
	}
}

// douyinCloseReason 按一次连接的结束原因（关闭码 / HTTP 状态 / 下播）给出重连分类与基准延迟。
func douyinCloseReason(out douyinConnOutcome) (string, time.Duration) {
	if out.offline {
		return "live_closed", 3 * time.Second
	}
	if out.httpCode == http.StatusForbidden || out.httpCode == http.StatusTooManyRequests {
		return "risk_control_page", 6 * time.Second
	}
	switch out.closeCode {
	case websocket.CloseAbnormalClosure: // 1006 异常断开
		return "abnormal_close_1006", 1500 * time.Millisecond
	case websocket.CloseGoingAway: // 1001
		return "going_away_1001", 2 * time.Second
	case websocket.CloseServiceRestart: // 1012
		return "service_restart_1012", 3 * time.Second
	case websocket.CloseTryAgainLater: // 1013
		return "try_again_later_1013", 5 * time.Second
	}
	return "network_or_unknown", 1500 * time.Millisecond
}

// douyinReconnectPlan 计算第 failCount 次连续失败后的重连延迟与动作：
// 指数退避（基准 × 2^(n-1)）封顶 60 秒，各关闭码另有保底延迟；返回是否换 UA（changeUA）与是否重建会话（rebuildHTTP）。
func douyinReconnectPlan(failCount int, reason string, base time.Duration) (delay time.Duration, changeUA, rebuildHTTP bool) {
	if base <= 0 {
		base = 1500 * time.Millisecond
	}
	d := backoffDelay(failCount, base, douyinReconnectMax)
	switch reason {
	case "going_away_1001":
		if d < 2*time.Second {
			d = 2 * time.Second
		}
	case "service_restart_1012":
		if d < 3*time.Second {
			d = 3 * time.Second
		}
	case "try_again_later_1013":
		if d < 5*time.Second {
			d = 5 * time.Second
		}
	case "risk_control_page":
		if d < 6*time.Second {
			d = 6 * time.Second
		}
	}
	changeUA = reason == "try_again_later_1013" || reason == "risk_control_page"
	rebuildHTTP = failCount > 3 || reason == "risk_control_page"
	return d, changeUA, rebuildHTTP
}

// runDouyin 抖音弹幕采集主循环：取房间 → 连弹幕 ws → 收消息 → 断线重连，直到停止或主播下播。
func (c *DanmakuCollector) runDouyin() {
	if err := douyinEnsureJS(); err != nil {
		logErr("抖音弹幕签名脚本加载失败 room=%s: %v", c.webRID, err)
	}
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		roomID, live, err := c.douyinResolveRoom()
		if err != nil {
			// 本地状态短暂不可用（会话收尾窗口等）：1 秒后重试，Stop 会立即打断
			logWrn("抖音弹幕获取房间信息失败 room=%s: %v", c.webRID, err)
			if !c.sleepStop(time.Second) {
				return
			}
			continue
		}
		logDebug("[抖音弹幕] 本地状态解析 room=%s room_id=%s live=%v", c.webRID, roomID, live)
		if !live {
			// 正常情况下本地状态存在即视为在播，不会走到这里；保留 1 秒重试作防御
			if !c.sleepStop(time.Second) {
				return
			}
			continue
		}
		out := c.runDouyinConn(roomID, c.douyinCurrentUA())
		if c.stopRequested() {
			return
		}
		// 断线原因分类 + 指数退避（含换 UA / 重建会话）
		reason, base := douyinCloseReason(out)
		c.failCount++
		delay, changeUA, rebuildHTTP := douyinReconnectPlan(c.failCount, reason, base)
		// 随机抖动 0~1.2s，避免同一秒扎堆重连
		delay += time.Duration(rand.Int63n(int64(douyinReconnectJitter)))
		if changeUA {
			c.rotateDouyinUA()
		}
		if rebuildHTTP {
			resetDouyinSession()
		}
		if c.failCount > 1 || !out.connected || out.closeCode != 0 || out.httpCode != 0 {
			logWrn("检测到需重连 [%s]，连续失败=%d，将在 %v 后尝试重连（changeUA=%v rebuildHTTP=%v）room=%s",
				reason, c.failCount, delay, changeUA, rebuildHTTP, c.webRID)
		}
		if !c.sleepStop(delay) {
			return
		}
		// 连接结束后直接回到循环开头：是否继续由录制会话的本地状态与 Stop 决定
	}
}

// douyinResolveRoom 取房间真实 id 与开播状态。
// 只读录制会话提供的本地状态，不再自己请求抖音接口：直播间状态统一由主接口
// fetchDouyinRoomReal 获取并写入会话状态（录制正在跑即主播在播，且其中已有 room_id）。
// 本地拿不到状态（会话已结束/停止）时返回错误，由调用方等待重试或随 Stop 退出。
func (c *DanmakuCollector) douyinResolveRoom() (roomID string, live bool, err error) {
	if st := c.localState(); st != nil && st.RoomID != "" {
		return st.RoomID, true, nil
	}
	return "", false, errors.New("本地无可用房间状态（录制会话未运行或已结束）")
}

// runDouyinConn 建立一条弹幕 websocket 连接并持续收消息，直到断开或收到停止信号。
// 返回本次连接的结束原因（握手是否成功、关闭码、HTTP 状态码、是否主播下播），供重连决策使用。
func (c *DanmakuCollector) runDouyinConn(roomID string, ua string) douyinConnOutcome {
	var out douyinConnOutcome
	pushID := douyinPushID()
	if pushID == "" {
		// 没拿到匿名指纹时重新取一次根页面
		if _, err := ensureTTWID(c.cookie); err != nil {
			logWrn("抖音弹幕获取 user_unique_id 失败: %v", err)
			return out
		}
		pushID = douyinPushID()
	}
	if pushID == "" {
		logWrn("抖音弹幕缺少 user_unique_id，跳过本次连接 room=%s", c.webRID)
		return out
	}
	if err := douyinEnsureJS(); err != nil {
		logErr("抖音弹幕签名脚本加载失败: %v", err)
		return out
	}
	wsURL := buildDouyinWSURL(roomID, pushID, ua)
	logDebug("[抖音弹幕] 连接 room=%s room_id=%s pushID=%s ws=%s", c.webRID, roomID, pushID, wsURL)

	hdr := http.Header{}
	hdr.Set("User-Agent", ua)
	if ck, err := ensureTTWID(c.cookie); err == nil && ck != "" {
		hdr.Set("Cookie", ck)
	}
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 10 * time.Second
	conn, resp, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		code := 0
		body := ""
		if resp != nil {
			code = resp.StatusCode
			if resp.Body != nil {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
				body = strings.TrimSpace(string(b))
				resp.Body.Close()
			}
		}
		out.httpCode = code
		out.closeCode = wsCloseCode(err)
		logWrn("抖音弹幕连接失败 room=%s code=%d err=%v body=%q url=%s", c.webRID, code, err, body, wsURL)
		return out
	}
	wc := &douyinWSConn{conn: conn}
	out.connected = true
	c.failCount = 0 // 握手成功，重置退避计数
	logInf("抖音弹幕采集已启动 room=%s room_id=%s", c.webRID, roomID)

	// 心跳
	hbStop := make(chan struct{})
	go func() {
		tk := time.NewTicker(douyinWSHeartbeat)
		defer tk.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-tk.C:
				if err := wc.ping(); err != nil {
					return
				}
			}
		}
	}()
	// 外部停止时关闭连接让读循环退出
	go func() {
		select {
		case <-c.stopCh:
			wc.close()
		case <-hbStop:
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			out.closeCode = wsCloseCode(err)
			select {
			case <-c.stopCh:
			default:
				logInf("抖音弹幕连接断开 room=%s closeCode=%d: %v", c.webRID, out.closeCode, err)
			}
			break
		}
		pf := &new_douyin.Webcast_Im_PushFrame{}
		if proto.Unmarshal(data, pf) != nil || pf.PayloadType != "msg" {
			continue
		}
		raw := pf.Payload
		if utils.HasGzipEncoding(pf.Headers) {
			zr, gerr := gzip.NewReader(bytes.NewReader(pf.Payload))
			if gerr != nil {
				continue
			}
			raw, gerr = io.ReadAll(zr)
			_ = zr.Close()
			if gerr != nil {
				continue
			}
		}
		resp := &new_douyin.Webcast_Im_Response{}
		if proto.Unmarshal(raw, resp) != nil {
			continue
		}
		if resp.NeedAck {
			ack := &new_douyin.Webcast_Im_PushFrame{LogID: pf.LogID, PayloadType: "ack", Payload: []byte(resp.InternalExt)}
			if ad, merr := proto.Marshal(ack); merr == nil {
				_ = wc.write(ad)
			}
		}
		closed := false
		for _, m := range resp.Messages {
			if m.Method == "WebcastControlMessage" {
				cm := &douyin.ControlMessage{}
				if proto.Unmarshal(m.Payload, cm) == nil && cm.Status == 3 {
					closed = true
				}
			}
			c.onMessage(m)
		}
		if closed {
			out.offline = true
			logInf("抖音直播间已关闭 room=%s", c.webRID)
			break
		}
	}
	close(hbStop)
	wc.close()
	return out
}

// wsCloseCode 从 websocket 读/握手错误里取出关闭码；非 *websocket.CloseError 时返回 0。
func wsCloseCode(err error) int {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return 0
}
