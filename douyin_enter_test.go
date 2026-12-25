package main

import (
	"errors"
	"strings"
	"testing"
)

func TestParseDouyinEnter(t *testing.T) {
	// 开播中的房间：status=2，stream_url 里有 flv_pull_url + live_core_sdk_data.stream_data
	live := `{"status_code":0,"data":{"user":{"nickname":"主播名"},"data":[{"id_str":"7720321429157808950","status":2,"title":"测试标题","owner":{"nickname":"77来了"},"stream_url":{"flv_pull_url":{"FULL_HD1":"http://pull.example/full.flv?sign=1","HD1":"http://pull.example/hd.flv?sign=2"},"hls_pull_url_map":{"FULL_HD1":"http://pull.example/full.m3u8?sign=3"},"hls_pull_url":"http://pull.example/single.m3u8","live_core_sdk_data":{"pull_data":{"stream_data":"{\"data\":{\"origin\":{\"main\":{\"flv\":\"http://pull.example/origin.flv?sign=9\",\"hls\":\"http://pull.example/origin.m3u8\"}},\"hd\":{\"main\":{\"flv\":\"http://pull.example/hd2.flv\"}}}}"}}}}]}}`

	st := &DouyinState{Platform: "douyin", WebRID: "393440296089"}
	if !parseDouyinEnter(st, live) {
		t.Fatalf("开播房间应解析成功")
	}
	if st.RoomID != "7720321429157808950" || !st.IsLive || st.Status != 2 {
		t.Fatalf("状态解析不符: %+v", st)
	}
	if st.Title != "测试标题" || st.Nickname != "77来了" {
		t.Fatalf("标题/主播不符: %+v", st)
	}
	if st.FlvURL != "http://pull.example/origin.flv?sign=9" {
		t.Fatalf("FLV 应优先取 origin 档: %q", st.FlvURL)
	}
	if st.HLSURL != "http://pull.example/origin.m3u8" {
		t.Fatalf("HLS 应优先取 origin 档: %q", st.HLSURL)
	}
	if st.StreamURL == "" {
		t.Fatalf("未选出实际录制地址")
	}
	if got := strings.Join(st.QualityKeys, ","); got != "FULL_HD1,HD1" {
		t.Fatalf("QualityKeys = %q", got)
	}

	// 未开播的房间：status=4，没有 owner 也没有 stream_url，主播名回退到 data.user.nickname
	offline := `{"status_code":0,"data":{"user":{"nickname":"测试主播A"},"data":[{"id_str":"7720171594618145562","status":4,"title":"测试标题","owner":{}}]}}`
	st2 := &DouyinState{Platform: "douyin", WebRID: "900000002"}
	if !parseDouyinEnter(st2, offline) {
		t.Fatalf("未开播房间也应解析出房间信息")
	}
	if st2.IsLive || st2.Status != 4 || st2.RoomID != "7720171594618145562" {
		t.Fatalf("未开播状态不符: %+v", st2)
	}
	if st2.Nickname != "测试主播A" || st2.Title != "测试标题" {
		t.Fatalf("未开播房间主播/标题不符: %+v", st2)
	}
	if st2.StreamURL != "" || st2.FlvURL != "" {
		t.Fatalf("未开播不应有流地址: %+v", st2)
	}

	// 异常返回：空壳/错误码/非法 JSON 都应判失败
	for _, bad := range []string{"", "{}", "<html>verify</html>", `{"status_code":1}`, `{"status_code":0,"data":{"data":[]}}`} {
		st3 := &DouyinState{Platform: "douyin", WebRID: "1"}
		if parseDouyinEnter(st3, bad) {
			t.Fatalf("异常返回 %q 不应解析成功", bad)
		}
	}
}

func TestPickDouyinStreams(t *testing.T) {
	flv := map[string]string{"FULL_HD1": "f_full", "HD1": "f_hd", "SD1": "f_sd", "SD2": "f_sd2"}
	hls := map[string]string{"FULL_HD1": "h_full", "HD1": "h_hd"}
	// 无 stream_data：按 FULL_HD1 → HD1 → ... 取
	gflv, ghls, keys := pickDouyinStreams(flv, hls, "h_single", "")
	if gflv != "f_full" || ghls != "h_full" {
		t.Fatalf("流地址挑选不符: flv=%q hls=%q", gflv, ghls)
	}
	if strings.Join(keys, ",") != "FULL_HD1,HD1,SD1,SD2" {
		t.Fatalf("keys = %v", keys)
	}
	// 只有单字段 hls_pull_url 时兜底
	_, ghls2, _ := pickDouyinStreams(nil, nil, "h_single", "")
	if ghls2 != "h_single" {
		t.Fatalf("单字段 HLS 兜底失败: %q", ghls2)
	}
	// stream_data 的 origin 档优先于 flv_pull_url
	sd := `{"data":{"origin":{"main":{"flv":"o_flv","hls":"o_hls"}}}}`
	gflv3, ghls3, _ := pickDouyinStreams(flv, hls, "", sd)
	if gflv3 != "o_flv" || ghls3 != "o_hls" {
		t.Fatalf("origin 档未优先: flv=%q hls=%q", gflv3, ghls3)
	}
}

// TestDouyinPageFirst 验证页面优先：
// 页面成功时不调用 enter；页面失败时才回落到 enter 兜底。
func TestDouyinPageFirst(t *testing.T) {
	oldGet := douyinGetFn
	defer func() { douyinGetFn = oldGet }()
	oldEnter := fetchDouyinEnterFn
	defer func() { fetchDouyinEnterFn = oldEnter }()
	oldTW := ensureTTWIDFn
	defer func() { ensureTTWIDFn = oldTW }()
	ensureTTWIDFn = func(cookie string) (string, error) { return "ttwid=abc", nil }
	// 未开播页面：能解析出房间信息与主播名，不依赖流地址
	pageBody := `{"id_str\":\"7719578224405039915\",\"status\":4,\"status_str\":\"4\",\"title\":\"页面标题\",\"user_count_str\":\"1\"} \"nickname\":\"页面主播\"`

	// 1) 页面成功 → 不调用 enter
	var pageCalls, enterCalls int
	douyinGetFn = func(url, cookie string) (string, error) {
		pageCalls++
		return pageBody, nil
	}
	fetchDouyinEnterFn = func(webRID, cookie string) (*DouyinState, error) {
		enterCalls++
		return &DouyinState{Platform: "douyin", WebRID: webRID, RoomID: "x", IsLive: true, Nickname: "enter", StreamURL: "http://x/y.flv"}, nil
	}
	st, err := fetchDouyinRoomReal("393440296089", "")
	if err != nil {
		t.Fatalf("页面成功时不应失败: %v", err)
	}
	if pageCalls != 1 || enterCalls != 0 {
		t.Fatalf("页面优先应只请求页面、不调 enter，实际 page=%d enter=%d", pageCalls, enterCalls)
	}
	if st.Nickname != "页面主播" || st.IsLive {
		t.Fatalf("应返回页面解析结果: %+v", st)
	}

	// 2) 页面失败 → 回落 enter 兜底（页面首次失败 + 重置会话重试一次，共 2 次页面请求）
	pageCalls = 0
	enterCalls = 0
	douyinGetFn = func(url, cookie string) (string, error) {
		pageCalls++
		return "", errors.New("页面请求失败")
	}
	fetchDouyinEnterFn = func(webRID, cookie string) (*DouyinState, error) {
		enterCalls++
		return &DouyinState{Platform: "douyin", WebRID: webRID, RoomID: "123456", IsLive: true,
			Nickname: "enter主播", Title: "enter标题", StreamURL: "http://pull.example/x.flv"}, nil
	}
	st2, err := fetchDouyinRoomReal("393440296089", "")
	if err != nil {
		t.Fatalf("页面失败时应回落 enter: %v", err)
	}
	if pageCalls != 2 || enterCalls != 1 {
		t.Fatalf("页面失败应重试页面一次再走 enter，实际 page=%d enter=%d", pageCalls, enterCalls)
	}
	if st2.Nickname != "enter主播" || st2.RoomID != "123456" {
		t.Fatalf("应返回 enter 兜底结果: %+v", st2)
	}
}

func TestDouyinEnterFallback(t *testing.T) {
	// 页面空壳时 fetchDouyinRoomReal 应改走 enter 接口
	oldGet := douyinGetFn
	defer func() { douyinGetFn = oldGet }()
	douyinGetFn = func(url, cookie string) (string, error) {
		return "<html><body>6KB shell</body></html>", nil
	}
	oldEnter := fetchDouyinEnterFn
	defer func() { fetchDouyinEnterFn = oldEnter }()
	called := 0
	fetchDouyinEnterFn = func(webRID, cookie string) (*DouyinState, error) {
		called++
		return &DouyinState{Platform: "douyin", WebRID: webRID, RoomID: "123456", IsLive: true,
			Nickname: "兜底主播", Title: "兜底标题", StreamURL: "http://pull.example/x.flv"}, nil
	}
	oldTW := ensureTTWIDFn
	defer func() { ensureTTWIDFn = oldTW }()
	ensureTTWIDFn = func(cookie string) (string, error) { return "ttwid=abc", nil }

	st, err := fetchDouyinRoomReal("393440296089", "")
	if err != nil {
		t.Fatalf("页面风控时 enter 兜底不应失败: %v", err)
	}
	if called == 0 {
		t.Fatalf("未调用 enter 兜底")
	}
	if st.RoomID != "123456" || st.Nickname != "兜底主播" || !st.IsLive {
		t.Fatalf("兜底结果不符: %+v", st)
	}
}
