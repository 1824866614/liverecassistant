package main

import "testing"

func TestParseDouyinPage(t *testing.T) {
	// 正常页面片段（与真实页结构一致：JSON 被包在 JS 字符串里，引号前是单个反斜杠）
	good := `{"id_str\":\"7719578224405039915\",\"status\":2,\"status_str\":\"2\",\"title\":\"测试标题\",\"user_count_str\":\"123\"}` +
		` \"nickname\":\"测试主播A\"`
	st := &DouyinState{Platform: "douyin", WebRID: "900000002"}
	if !parseDouyinPage(st, good) {
		t.Fatalf("正常页面应解析成功")
	}
	if st.RoomID != "7719578224405039915" || !st.IsLive || st.Nickname != "测试主播A" || st.Title != "测试标题" {
		t.Fatalf("解析结果不符: %+v", st)
	}

	// 空壳页（风控返回 0 字节或挑战页）：必须判定为未解析出房间信息
	for _, empty := range []string{"", "<html><body>verify</body></html>", `{"nickname\":\"$undefined\"}`} {
		st2 := &DouyinState{Platform: "douyin", WebRID: "900000002"}
		if parseDouyinPage(st2, empty) {
			t.Fatalf("空壳页 %q 不应判为解析成功: %+v", empty, st2)
		}
	}
}
