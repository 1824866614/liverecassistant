package main

import (
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

var (
	memoryLimitBytes int64 // 0 表示未设置（跟随环境变量/Go 默认）
	memoryGCPercent  int   // 实际生效的 GOGC（-1 表示由环境变量决定）
)

// initMemoryTuning 在进程启动时收紧 Go 运行时内存占用：
//   - 默认 GOGC=50（比默认 100 更早触发 GC，降低常驻堆；环境变量 GOGC 已设置时不覆盖）
//   - 默认软内存上限 160MiB（GOMEMLIMIT 可覆盖；到限前 Go 会加大 GC 频率而不是 OOM）
//
// 空闲时还有 memoryReclaimer 定时调 debug.FreeOSMemory() 把内存还给操作系统。
func initMemoryTuning() {
	if os.Getenv("GOGC") == "" {
		memoryGCPercent = 50
		debug.SetGCPercent(50)
	} else {
		memoryGCPercent = -1
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		memoryLimitBytes = 160 << 20
		debug.SetMemoryLimit(memoryLimitBytes)
	}
}

// processRSSMB 读取 /proc/self/status 的 VmRSS（当前实际占用的物理内存，MB）。
// 读不到（非 Linux 或权限问题）时返回 0。
func processRSSMB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
					return kb / 1024
				}
			}
			break
		}
	}
	return 0
}

// MemoryInfo 供 /api/debug/info 展示的运行时内存快照。
type MemoryInfo struct {
	RSSMB       float64 `json:"rss_mb"`
	HeapAllocMB float64 `json:"heap_alloc_mb"`
	HeapInuseMB float64 `json:"heap_inuse_mb"`
	HeapSysMB   float64 `json:"heap_sys_mb"`
	SysMB       float64 `json:"sys_mb"`
	NumGC       uint32  `json:"num_gc"`
	Goroutines  int     `json:"goroutines"`
	GOGC        int     `json:"gogc"`
	MemLimitMB  float64 `json:"mem_limit_mb"`
}

func readMemoryInfo() MemoryInfo {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return MemoryInfo{
		RSSMB:       round1(processRSSMB()),
		HeapAllocMB: round1(float64(ms.HeapAlloc) / (1 << 20)),
		HeapInuseMB: round1(float64(ms.HeapInuse) / (1 << 20)),
		HeapSysMB:   round1(float64(ms.HeapSys) / (1 << 20)),
		SysMB:       round1(float64(ms.Sys) / (1 << 20)),
		NumGC:       ms.NumGC,
		Goroutines:  runtime.NumGoroutine(),
		GOGC:        memoryGCPercent,
		MemLimitMB:  round1(float64(memoryLimitBytes) / (1 << 20)),
	}
}

func round1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

// FreeOSMemory 在空闲时把已释放的堆内存还给操作系统。
func releaseOSMemory() {
	debug.FreeOSMemory()
}
