package main

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
)

func TestParseRoomInput(t *testing.T) {
	cases := []struct {
		in    string
		plat  string
		rid   string
	}{
		{"https://live.bilibili.com/900000003?hotRank=0&live_from=81003&spm_id_from=333.1007.partition_recommend.content.click", "bilibili", "900000003"},
		{"https://live.bilibili.com/900000003", "bilibili", "900000003"},
		{"bilibili:900000003", "bilibili", "900000003"},
		{"b站:900000003", "bilibili", "900000003"},
		{"https://live.douyin.com/900000002", "douyin", "900000002"},
		{"900000002", "douyin", "900000002"},
	}
	for _, c := range cases {
		p, r := ParseRoomInput(c.in)
		if p != c.plat || r != c.rid {
			t.Errorf("ParseRoomInput(%q) = (%q,%q), want (%q,%q)", c.in, p, r, c.plat, c.rid)
		}
	}
	if k := roomKey("bilibili", "900000003"); k != "bilibili:900000003" {
		t.Errorf("roomKey bilibili = %q", k)
	}
	if k := roomKey("douyin", "900000002"); k != "900000002" {
		t.Errorf("roomKey douyin = %q", k)
	}
}

func TestPickBiliStream(t *testing.T) {
	entries := []biliStreamEntry{
		{Protocol: "http_stream", Format: "flv", Codec: "hevc", URL: "flv-hevc"},
		{Protocol: "http_hls", Format: "ts", Codec: "hevc", URL: "hls-hevc"},
		{Protocol: "http_hls", Format: "ts", Codec: "avc", URL: "hls-avc"},
		{Protocol: "http_stream", Format: "flv", Codec: "avc", URL: "flv-avc"},
	}
	flv, hls, chosen := pickBiliStream(entries)
	if flv != "flv-avc" || hls != "hls-avc" || chosen != "flv-avc" {
		t.Fatalf("pickBiliStream = %q %q %q", flv, hls, chosen)
	}
	// 只有 HEVC 时，HLS 优先于 FLV
	hevcOnly := []biliStreamEntry{
		{Protocol: "http_stream", Format: "flv", Codec: "hevc", URL: "flv-hevc"},
		{Protocol: "http_hls", Format: "ts", Codec: "hevc", URL: "hls-hevc"},
	}
	_, _, chosen = pickBiliStream(hevcOnly)
	if chosen != "hls-hevc" {
		t.Fatalf("HEVC only chosen = %q", chosen)
	}
}

func makeBiliPacket(op int32, ver uint16, body []byte) []byte {
	buf := make([]byte, 16+len(body))
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(buf)))
	binary.BigEndian.PutUint16(buf[4:6], 16)
	binary.BigEndian.PutUint16(buf[6:8], ver)
	binary.BigEndian.PutUint32(buf[8:12], uint32(op))
	binary.BigEndian.PutUint32(buf[12:16], 1)
	copy(buf[16:], body)
	return buf
}

func TestBiliParsePackets(t *testing.T) {
	msg1 := []byte(`{"cmd":"DANMU_MSG","info":[[], "你好", [1,"观众A"]]}`)
	msg2 := []byte(`{"cmd":"DANMU_MSG:4:0:2:2:2:0","info":[[], "第二句", [2,"观众B"]]}`)
	raw := append(makeBiliPacket(5, 0, msg1), makeBiliPacket(5, 0, msg2)...)

	// 1) 明文
	var got []string
	biliParsePackets(raw, func(op int32, body []byte) {
		if op == 5 {
			got = append(got, string(body))
		}
	})
	if len(got) != 2 || got[0] != string(msg1) || got[1] != string(msg2) {
		t.Fatalf("明文解析失败: %v", got)
	}

	// 2) zlib (ver=2)
	var zb bytes.Buffer
	zw := zlib.NewWriter(&zb)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	got = nil
	biliParsePackets(makeBiliPacket(5, 2, zb.Bytes()), func(op int32, body []byte) {
		got = append(got, string(body))
	})
	if len(got) != 2 {
		t.Fatalf("zlib 解析失败: %d 条", len(got))
	}

	// 3) brotli (ver=3)
	var bb bytes.Buffer
	bw := brotli.NewWriter(&bb)
	_, _ = bw.Write(raw)
	_ = bw.Close()
	got = nil
	biliParsePackets(makeBiliPacket(5, 3, bb.Bytes()), func(op int32, body []byte) {
		got = append(got, string(body))
	})
	if len(got) != 2 {
		t.Fatalf("brotli 解析失败: %d 条", len(got))
	}
}

func TestBiliDispatch(t *testing.T) {
	c := &DanmakuCollector{
		platform:   "bilibili",
		cfg:        DanmakuConfig{MaxPerSecond: 0, FilterPureEmoji: false},
		lastByUser: map[string]time.Time{},
	}
	var out bytes.Buffer
	c.file = nil
	c.w = bufio.NewWriter(&out)

	msgs := []string{
		`{"cmd":"DANMU_MSG","info":[[],"主播好",[1,"观众A"]]}`,
		`{"cmd":"SEND_GIFT","data":{"uname":"送礼人","giftName":"辣条","num":2,"combo_send":{"combo_num":3}}}`,
		`{"cmd":"INTERACT_WORD","data":{"uname":"路人","msg_type":1}}`,
		`{"cmd":"SUPER_CHAT_MESSAGE","data":{"message":"加油","user_info":{"uname":"大佬"}}}`,
	}
	for _, m := range msgs {
		c.biliDispatchMsg([]byte(m))
	}
	// 默认 ShowGifts/ShowEnter 为 false，gift/enter 不写入；chat 与 SC 写入
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("期望 2 条事件，实际 %d: %v", len(lines), lines)
	}
	var ev DanmakuEvent
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.M != "主播好" || ev.U != "观众A" || ev.K != "chat" {
		t.Fatalf("chat 事件不符: %+v", ev)
	}
	_ = time.Now()
}

func TestFetchBilibiliRoomMock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/room/v1/Room/get_info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":900000003,"uid":3537123743370142,"live_status":1,"title":"测试标题","is_portrait":true}}`))
		case "/live_user/v1/Master/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"info":{"uname":"测试主播C"}}}`))
		case "/xlive/web-room/v2/index/getRoomPlayInfo":
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":900000003,"live_status":1,"playurl_info":{"playurl":{"stream":[{"protocol_name":"http_stream","format":[{"format_name":"flv","codec":[{"codec_name":"avc","current_qn":250,"base_url":"/live/x.flv?","url_info":[{"host":"https://a.example.com","extra":"expires=1"}]},{"codec_name":"hevc","current_qn":250,"base_url":"/live/x_hevc.flv?","url_info":[{"host":"https://a.example.com","extra":"expires=1"}]}]}]},{"protocol_name":"http_hls","format":[{"format_name":"ts","codec":[{"codec_name":"avc","current_qn":250,"base_url":"/live/x.m3u8?","url_info":[{"host":"https://b.example.com","extra":"expires=1"}]}]}]}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBase := biliAPIBase
	biliAPIBase = srv.URL
	defer func() { biliAPIBase = oldBase }()

	st, err := fetchBilibiliRoom("900000003", "")
	if err != nil {
		t.Fatalf("fetchBilibiliRoom 失败: %v", err)
	}
	if st.Platform != "bilibili" || !st.IsLive || st.Nickname != "测试主播C" || st.Title != "测试标题" {
		t.Fatalf("状态不符: %+v", st)
	}
	if st.StreamURL != "https://a.example.com/live/x.flv?expires=1" {
		t.Fatalf("StreamURL = %q", st.StreamURL)
	}
	if st.Referer != "https://live.bilibili.com/" {
		t.Fatalf("Referer = %q", st.Referer)
	}
}
