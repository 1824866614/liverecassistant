package main

import "testing"

// 空闲判定：没有会话、没有压制任务、队列为空时必须为 true。
func TestIsIdle(t *testing.T) {
	e := &Engine{rooms: map[string]*roomRuntime{}, encQueue: make(chan *EncodeJob, 4)}
	if !e.isIdle() {
		t.Fatalf("空引擎应判为空闲")
	}
	e.encRunning = true
	if e.isIdle() {
		t.Fatalf("压制中不应判为空闲")
	}
	e.encRunning = false
	e.encQueue <- &EncodeJob{}
	if e.isIdle() {
		t.Fatalf("队列非空不应判为空闲")
	}
	e.encQueue = make(chan *EncodeJob, 4)
	e.rooms["k"] = &roomRuntime{session: &RecordingSession{}}
	if e.isIdle() {
		t.Fatalf("录制中不应判为空闲")
	}
}

func TestMemoryInfo(t *testing.T) {
	info := readMemoryInfo()
	if info.RSSMB < 0 || info.HeapAllocMB < 0 {
		t.Fatalf("内存数值异常: %+v", info)
	}
}
