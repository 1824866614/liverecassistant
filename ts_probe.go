package main

import "os"

// tsVideoCodecOf 读 .ts 文件开头的 PMT，返回其中视频流的编码（"h264" / "hevc"）。
// 找不到或解析失败返回 ("", false)。
//
// 【用途：只能做「分段之间」的编码比对，不能做「分段之内」的巡检】
//
// 实测结论（2026-12-25，1.2.32 的教训）：
//
//  1. ffmpeg -c copy 写出的 TS，PMT 里的 stream_type 固定在开段时那个编码，
//     源流中途 H.264→HEVC 时输出文件的 PMT 仍然是 0x1B(h264)。所以「每 2 秒
//     读输出文件尾部的 PMT 看编码变没变」这条巡逻是死代码（1.2.32 已删）。
//     段内换编码目前只能靠 1.2.31 的损坏行判据（PPS id out of range 等）来发现。
//
//  2. 但「整段都是同一种编码」时，PMT 反映的是真实编码：
//     整段 HEVC 的源 → 输出 TS 的 PMT 就是 0x24(hevc)。
//     所以「合并前逐段探 PMT」能发现「第 1 段 h264 + 第 2 段 hevc」这种跨段换编码——
//     这种拼法压出来会得到「视频轨 3 秒、音频轨 4 秒」的坏成品（1.2.33 修）。
//
// tsVideoCodecTail 是旧名（1.2.32 尾部扫描版），保留为别名供测试与兼容调用。
func tsVideoCodecTail(path string, _ int64) (string, bool) {
	return tsVideoCodecOf(path)
}

// tsVideoCodecOf 读文件开头一小段，找到 PMT 包并返回视频流编码。
func tsVideoCodecOf(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]byte, 512*1024)
	n, err := f.Read(buf)
	if n < 188*3 {
		return "", false
	}
	buf = buf[:n]
	// 顺序扫（头部第一个 PMT 就是该段开头写进去的编码）
	for i := 0; i+188 <= len(buf); i += 188 {
		if buf[i] != 0x47 { // 同步字节
			continue
		}
		if codec, ok := parseTSVideoCodecPMT(buf[i : i+188]); ok {
			return codec, true
		}
	}
	return "", false
}

// parseTSVideoCodecPMT 检查单个 188 字节 TS 包，若是 PMT 且含视频流描述则返回其编码。
func parseTSVideoCodecPMT(pkt []byte) (string, bool) {
	if len(pkt) != 188 || pkt[0] != 0x47 {
		return "", false
	}
	afc := (pkt[3] >> 4) & 0x03
	if afc == 0 || afc == 2 {
		return "", false // 无负载
	}
	off := 4
	if afc == 3 {
		off = 5 + int(pkt[4])
		if off >= 188 {
			return "", false
		}
	}
	if pkt[1]&0x40 == 0 {
		return "", false // 只看负载单元的起始包（PSI 段起点）
	}
	payload := pkt[off:]
	if len(payload) < 4 {
		return "", false
	}
	ptr := int(payload[0])
	if 1+ptr+3 > len(payload) {
		return "", false
	}
	sec := payload[1+ptr:]
	if sec[0] != 0x02 { // PMT 的 table_id
		return "", false
	}
	sectionLen := int(uint16(sec[1]&0x0F)<<8 | uint16(sec[2]))
	end := 3 + sectionLen
	if end > len(sec) {
		end = len(sec)
	}
	if end < 16 {
		return "", false
	}
	// PMT 固定头 12 字节：table_id(1) + section_len(2) + prog_num(2) + version(1) + sec_num(1) + last(1) + PCR_PID(2) + prog_info_len(2)
	pil := int(uint16(sec[10]&0x0F)<<8 | uint16(sec[11]))
	pos := 12 + pil
	for pos+5 <= end {
		stype := sec[pos]
		eil := int(uint16(sec[pos+3]&0x0F)<<8 | uint16(sec[pos+4]))
		switch stype {
		case 0x1B:
			return "h264", true
		case 0x24:
			return "hevc", true
		}
		pos += 5 + eil
	}
	return "", false
}

// groupPartsByCodec 把同一会话的分段按「连续相同视频编码」分组（保持录制时间顺序）。
//
// 例：段序列 [h264, h264, hevc, h264] → [[p1,p2], [p3], [p4]]。
// 探测不出编码的分段（读不到 PMT）沿用上一段的编码；全部探测失败则视为一组（照旧合并）。
//
// 为什么要分组：不同编码的分段用 concat -c copy 拼进同一个 .ts 后，文件头 PMT 只保留
// 第一段的编码，后面的段全部解不出来；压制时 CFR 会把空洞压平，产出「视频轨比音频轨
// 短一大截」的成品（2026-12-24 事故就是这个形态）。拆开各自存、各自压制就没有这个问题。
func groupPartsByCodec(parts []string) [][]string {
	if len(parts) <= 1 {
		return [][]string{append([]string(nil), parts...)}
	}
	var groups [][]string
	var cur []string
	curCodec := ""
	for _, p := range parts {
		c, ok := tsVideoCodecOf(p)
		if !ok || c == "" {
			// 探测失败：归入当前组（不因为读不到就拆散）
			cur = append(cur, p)
			continue
		}
		if len(cur) == 0 {
			cur = append(cur, p)
			curCodec = c
			continue
		}
		if c == curCodec {
			cur = append(cur, p)
			continue
		}
		groups = append(groups, cur)
		cur = []string{p}
		curCodec = c
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	if len(groups) == 0 {
		return [][]string{append([]string(nil), parts...)}
	}
	return groups
}
