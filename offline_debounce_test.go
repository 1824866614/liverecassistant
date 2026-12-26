package main

import (
	"testing"
	"time"
)

// TestOfflineDebouncer 验证探活防抖：
//   - 单次 live=false 不结束（不再重复 live=false 时一直不算下播）；
//   - 相隔不足 recheck 的第二次 false 不计数；
//   - 隔够 recheck 后的第二次 false 才判定下播；
//   - 中间出现 live=true 会把票数清零（一次抖动不算数）。
func TestOfflineDebouncer(t *testing.T) {
	t0 := time.Now()
	d := &offlineDebouncer{recheck: 10 * time.Second}

	// 1) 单次 false → 不判定下播
	if d.observe(false, t0) {
		t.Fatal("单次 live=false 不应判定下播")
	}
	if !d.pending() {
		t.Error("看到一次 false 后应处于 pending 状态")
	}

	// 2) 5 秒后再来一次 false（不足 recheck）→ 不计数、不判定
	if d.observe(false, t0.Add(5*time.Second)) {
		t.Fatal("间隔不足 recheck 的第二次 false 不应判定下播")
	}
	if d.strikes != 1 {
		t.Errorf("间隔不足时 strikes 应仍为 1，实际 %d", d.strikes)
	}

	// 3) 间隔够 recheck 的第二次 false → 判定下播
	if !d.observe(false, t0.Add(11*time.Second)) {
		t.Fatal("间隔 ≥ recheck 的第二次 live=false 应判定下播")
	}

	// 4) 中间出现 live=true 清零
	d2 := &offlineDebouncer{recheck: 10 * time.Second}
	d2.observe(false, t0)
	d2.observe(true, t0.Add(2*time.Second))
	if d2.strikes != 0 || d2.pending() {
		t.Errorf("live=true 应清零计数，实际 strikes=%d pending=%v", d2.strikes, d2.pending())
	}
	// 清零后再来一次 false（间隔很久）仍只是第 1 次
	if d2.observe(false, t0.Add(60*time.Second)) {
		t.Fatal("清零后的首次 false 不应直接判定下播")
	}

	// 5) 一直 live=true → 永不判定
	d3 := &offlineDebouncer{recheck: 10 * time.Second}
	for i := 0; i < 5; i++ {
		if d3.observe(true, t0.Add(time.Duration(i)*30*time.Second)) {
			t.Fatal("live=true 不应判定下播")
		}
	}
}

// TestOfflineDebouncerZeroValue 零值 recheck 也不应 panic 或误判。
func TestOfflineDebouncerZeroValue(t *testing.T) {
	d := &offlineDebouncer{}
	now := time.Now()
	if d.observe(false, now) {
		t.Fatal("首次 false 不应判定下播")
	}
	// recheck=0 时任意时间间隔都满足，第二次 false 判下播
	if !d.observe(false, now.Add(time.Second)) {
		t.Fatal("第二次 false 应判定下播")
	}
}
