package main

import (
	"sync"
	"testing"
	"time"
)

// TestPlatformPollRotation 验证开播轮询按平台独立节拍、平台内房间轮流：
//   - 抖音 2 个房间：第一拍查房间号较小的，第二拍查另一个（各 15 秒一次，30 秒转一圈）；
//   - B站 1 个房间：自己的 15 秒节拍，每一拍都查它，不受抖音房间数影响；
//   - 节拍未到（同一时间再调 tick）不重复查任何房间。
func TestPlatformPollRotation(t *testing.T) {
	oldDy, oldBili := fetchDouyinRoom, fetchBilibiliRoomFn
	defer func() { fetchDouyinRoom, fetchBilibiliRoomFn = oldDy, oldBili }()

	var mu sync.Mutex
	calls := map[string]int{}
	fetchDouyinRoom = func(webRID, cookie string) (*DouyinState, error) {
		mu.Lock()
		calls["douyin:"+webRID]++
		mu.Unlock()
		return &DouyinState{Platform: "douyin", WebRID: webRID}, nil
	}
	fetchBilibiliRoomFn = func(rid, cookie string) (*DouyinState, error) {
		mu.Lock()
		calls["bilibili:"+rid]++
		mu.Unlock()
		return &DouyinState{Platform: "bilibili", WebRID: rid}, nil
	}

	cfg := DefaultConfig(t.TempDir())
	cfg.Recording.PollInterval = 15
	e := &Engine{
		cfg: cfg,
		rooms: map[string]*roomRuntime{
			"900000001":        {cfg: RoomConfig{Platform: "douyin", WebRID: "900000001", Enabled: true}},
			"900000002":        {cfg: RoomConfig{Platform: "douyin", WebRID: "900000002", Enabled: true}},
			"bilibili:900000003": {cfg: RoomConfig{Platform: "bilibili", WebRID: "900000003", Enabled: true}},
		},
		pollLast: map[string]time.Time{},
		pollIdx:  map[string]int{},
	}

	waitIdle := func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			busy := false
			for _, r := range e.rooms {
				if r.checking {
					busy = true
					break
				}
			}
			if !busy {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	count := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[key]
	}

	// 第一拍：抖音查排序靠前的 900000001，B站查它唯一一个房间
	e.tick()
	waitIdle()
	if count("douyin:900000001") != 1 || count("douyin:900000002") != 0 {
		t.Fatalf("第一拍抖音应只查 900000001，实际 %v", calls)
	}
	if count("bilibili:900000003") != 1 {
		t.Fatalf("第一拍B站应查 1 次，实际 %d", count("bilibili:900000003"))
	}

	// 同一时间再调 tick：两个平台节拍都未到，不应再查
	e.tick()
	waitIdle()
	if count("douyin:900000001") != 1 || count("douyin:900000002") != 0 || count("bilibili:900000003") != 1 {
		t.Fatalf("节拍未到不应重复探测: %v", calls)
	}

	// 把两个平台的节拍都回拨 16 秒（模拟过了 15 秒）：
	// 抖音轮转到第二个房间 900000002；B站仍查它自己（第 2 次）
	e.pollLast["douyin"] = time.Now().Add(-16 * time.Second)
	e.pollLast["bilibili"] = time.Now().Add(-16 * time.Second)
	e.tick()
	waitIdle()
	if count("douyin:900000002") != 1 {
		t.Fatalf("第二拍抖音应轮到 900000002，实际 %v", calls)
	}
	if count("bilibili:900000003") != 2 {
		t.Fatalf("第二拍B站应查第 2 次，实际 %d", count("bilibili:900000003"))
	}

	// 第三拍：抖音轮转回到第一个房间（30 秒一圈）
	e.pollLast["douyin"] = time.Now().Add(-16 * time.Second)
	e.tick()
	waitIdle()
	if count("douyin:900000001") != 2 {
		t.Fatalf("第三拍抖音应轮转回 900000001，实际 %v", calls)
	}
}
