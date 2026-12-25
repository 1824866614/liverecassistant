package main

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestDouyinDanmakuNoDirectStatusFetch 验证弹幕采集器不再自己请求抖音接口：
// 直播间状态统一由主接口 fetchDouyinRoomReal 获取，弹幕采集只读录制会话的本地状态。
// 本地没有状态时不能退出（由录制会话结束时 Stop），且绝不能调用 enter 接口。
func TestDouyinDanmakuNoDirectStatusFetch(t *testing.T) {
	oldEnter := fetchDouyinEnterFn
	oldTTWID := ensureTTWIDFn
	defer func() { fetchDouyinEnterFn = oldEnter; ensureTTWIDFn = oldTTWID }()

	ensureTTWIDFn = func(cookie string) (string, error) { return "ttwid=abc", nil }
	var calls int32
	fetchDouyinEnterFn = func(webRID, cookie string) (*DouyinState, error) {
		atomic.AddInt32(&calls, 1)
		return &DouyinState{Platform: "douyin", WebRID: webRID, RoomID: "1234", IsLive: true}, nil
	}

	dmFile := filepath.Join(t.TempDir(), "danmaku.jsonl")
	cfg := DefaultConfig(t.TempDir()).Danmaku
	c, err := NewDanmakuCollector("douyin", "900000002", "", cfg, dmFile, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// 等待采集主循环跑过几轮重试间隔（5 秒）
	time.Sleep(1200 * time.Millisecond)

	if atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("弹幕采集器不应直接请求 enter 接口，实际调用 %d 次", atomic.LoadInt32(&calls))
	}
	// 本地无状态时应保持存活、持续重试，不能自行退出
	select {
	case <-c.doneCh:
		t.Fatalf("弹幕采集器不应因本地无状态而退出")
	default:
	}

	// 外部 Stop 后应尽快退出
	start := time.Now()
	c.Stop()
	if time.Since(start) > 10*time.Second {
		t.Fatalf("Stop 后退出过慢: %v", time.Since(start))
	}
}

// TestDouyinDanmakuReadsLocalState 验证弹幕采集器读录制会话注入的本地状态拿 room_id，
// 且不触发任何网络状态请求。
func TestDouyinDanmakuReadsLocalState(t *testing.T) {
	oldEnter := fetchDouyinEnterFn
	oldTTWID := ensureTTWIDFn
	defer func() { fetchDouyinEnterFn = oldEnter; ensureTTWIDFn = oldTTWID }()

	ensureTTWIDFn = func(cookie string) (string, error) { return "ttwid=abc", nil }
	var calls int32
	fetchDouyinEnterFn = func(webRID, cookie string) (*DouyinState, error) {
		atomic.AddInt32(&calls, 1)
		return &DouyinState{Platform: "douyin", WebRID: webRID, RoomID: "1234", IsLive: true}, nil
	}

	dmFile := filepath.Join(t.TempDir(), "danmaku.jsonl")
	cfg := DefaultConfig(t.TempDir()).Danmaku
	c, err := NewDanmakuCollector("douyin", "900000002", "", cfg, dmFile, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// 注入本地状态：room_id 已知、在播
	c.setStateFn(func() *DouyinState {
		return &DouyinState{Platform: "douyin", WebRID: "900000002", RoomID: "9999", IsLive: true}
	})

	roomID, live, err := c.douyinResolveRoom()
	if err != nil {
		t.Fatalf("读取本地状态不应报错: %v", err)
	}
	if roomID != "9999" || !live {
		t.Fatalf("应返回本地状态 room_id=9999 live=true，实际 room_id=%s live=%v", roomID, live)
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("不应请求 enter 接口，实际调用 %d 次", atomic.LoadInt32(&calls))
	}
	c.Stop()
}
