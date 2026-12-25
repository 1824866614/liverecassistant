package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// migrateRecordings 把旧版目录布局迁移到新版：
//
// 最旧：recordings/<主播>/<YYYY-MM-DD>/<HH-MM-SS>/{source.ts, danmaku.ass, *_encoded.mp4, danmaku.jsonl, meta.json}
// 中间：recordings/<主播>/<YYYY-MM-DD>/原始素材、压制成品/
// 新（v1.2.15 起）：recordings/<主播>/原始素材/<主播>_<日期>_<时间>.{ts,ass}
//                  recordings/<主播>/压制成品/<主播>_<日期>_<时间>_encoded.mp4
//                  sessions/<主播>/<日期>/<时间>/{meta.json, danmaku.jsonl}
//
// 每次启动都会扫描一遍，幂等：
//   - 已经是“主播/原始素材”结构的目录跳过；
//   - 日期目录里的文件上移到主播级目录，空目录移除；
//   - 同步修正 sessions/<主播>/<日期>/<时间>/meta.json 里记录的旧日期路径。
func migrateRecordings(dataDir, saveRoot string) int {
	entries, err := os.ReadDir(saveRoot)
	if err != nil {
		return 0
	}
	migrated := 0
	for _, nickEntry := range entries {
		if !nickEntry.IsDir() {
			continue
		}
		nick := nickEntry.Name()
		nickDir := filepath.Join(saveRoot, nick)
		// 旧版遗留：原始素材目录里的分段文件（*_partNN.ts）移到 暂存分段/
		if n := moveLegacyParts(nickDir); n > 0 {
			migrated += n
		}
		dateEntries, err := os.ReadDir(nickDir)
		if err != nil {
			continue
		}
		for _, dateEntry := range dateEntries {
			if !dateEntry.IsDir() {
				continue
			}
			date := dateEntry.Name()
			if date == "原始素材" || date == "压制成品" || date == partsDirName {
				continue
			}
			dayDir := filepath.Join(nickDir, date)
			// 只处理形如 YYYY-MM-DD 的日期目录
			if _, err := time.Parse("2006-01-02", date); err != nil {
				continue
			}
			// 1) 中间布局：<主播>/<日期>/原始素材|压制成品 —— 文件上移到主播级目录
			if n := moveDayMedia(saveRoot, nick, dayDir); n > 0 {
				migrated += n
			}
			// 2) 最旧布局：<主播>/<日期>/<HH-MM-SS>/ —— 迁移单个会话
			sessEntries, err := os.ReadDir(dayDir)
			if err != nil {
				continue
			}
			for _, sessEntry := range sessEntries {
				if !sessEntry.IsDir() {
					continue
				}
				timeStr := sessEntry.Name()
				if timeStr == "原始素材" || timeStr == "压制成品" || timeStr == partsDirName {
					continue
				}
				oldDir := filepath.Join(dayDir, timeStr)
				if migrateOldSession(dataDir, saveRoot, nick, date, timeStr, oldDir) {
					migrated++
				}
			}
			// 日期目录已空则删除
			removeIfEmpty(dayDir)
		}
	}
	if migrated > 0 {
		fixMetaLegacyPaths(dataDir, saveRoot)
	}
	return migrated
}

// moveLegacyParts 把 <主播>/原始素材 下的 *_partNN.ts（旧版录制中的分段文件）
// 移到 <主播>/暂存分段/，避免用户在原始素材里看到 part 文件产生误解。
func moveLegacyParts(nickDir string) int {
	origDir := filepath.Join(nickDir, "原始素材")
	parts, err := filepath.Glob(filepath.Join(origDir, "*_part*.ts"))
	if err != nil || len(parts) == 0 {
		return 0
	}
	dst := filepath.Join(nickDir, partsDirName)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0
	}
	moved := 0
	for _, p := range parts {
		target := filepath.Join(dst, filepath.Base(p))
		if fileExists(target) {
			continue
		}
		if os.Rename(p, target) == nil {
			moved++
		}
	}
	return moved
}

// moveDayMedia 把 <主播>/<日期>/原始素材、压制成品 里的文件上移到 <主播>/原始素材、压制成品。
// 返回移动的文件数；同名目标已存在时跳过（不覆盖）。
func moveDayMedia(saveRoot, nick, dayDir string) int {
	moved := 0
	for _, sub := range []string{"原始素材", "压制成品", partsDirName} {
		src := filepath.Join(dayDir, sub)
		entries, err := os.ReadDir(src)
		if err != nil {
			continue
		}
		dst := filepath.Join(saveRoot, nick, sub)
		if err := os.MkdirAll(dst, 0o755); err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			target := filepath.Join(dst, e.Name())
			if fileExists(target) {
				continue
			}
			if os.Rename(filepath.Join(src, e.Name()), target) == nil {
				moved++
			}
		}
		removeIfEmpty(src)
	}
	return moved
}

// fixMetaLegacyPaths 修正 sessions 下 meta.json 里带日期层的 Dir/OrigDir/FinalDir 路径，
// 使旧会话在重新压制/展示时仍指向新的主播级目录。
func fixMetaLegacyPaths(dataDir, saveRoot string) int {
	sessRoot := filepath.Join(dataDir, "sessions")
	fixed := 0
	_ = filepath.WalkDir(sessRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "meta.json" {
			return nil
		}
		m, e := loadMeta(filepath.Dir(path))
		if e != nil || m == nil {
			return nil
		}
		changed := false
		for _, p := range []*string{&m.Dir, &m.OrigDir, &m.FinalDir} {
			if np, ok := stripDateLayer(*p, saveRoot); ok {
				*p = np
				changed = true
			}
		}
		if changed {
			saveMeta(filepath.Dir(path), m)
			fixed++
		}
		return nil
	})
	return fixed
}

// stripDateLayer 把 <saveRoot>/<主播>/<YYYY-MM-DD>[/...] 中的日期层去掉。
// 不是日期层结构时原样返回 false。
func stripDateLayer(p, saveRoot string) (string, bool) {
	if p == "" {
		return p, false
	}
	rel, err := filepath.Rel(saveRoot, p)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return p, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return p, false
	}
	if _, err := time.Parse("2006-01-02", parts[1]); err != nil {
		return p, false
	}
	out := append([]string{parts[0]}, parts[2:]...)
	return filepath.Join(saveRoot, filepath.FromSlash(strings.Join(out, "/"))), true
}

// migrateOldSession 迁移单个旧会话目录；返回是否发生了迁移。
func migrateOldSession(dataDir, saveRoot, nick, date, timeStr, oldDir string) bool {
	// 仅当像旧布局时处理：存在 source.ts / source_part*.ts / meta.json / *_encoded.mp4
	sourceTS := filepath.Join(oldDir, "source.ts")
	oldMetaPath := filepath.Join(oldDir, "meta.json")
	parts, _ := filepath.Glob(filepath.Join(oldDir, "source_part*.ts"))
	encoded, _ := filepath.Glob(filepath.Join(oldDir, "*_encoded.mp4"))
	if _, err := os.Stat(sourceTS); err != nil && len(parts) == 0 && len(encoded) == 0 {
		return false
	}

	name := nick + "_" + date + "_" + timeStr
	origDir := filepath.Join(saveRoot, nick, "原始素材")
	finalDir := filepath.Join(saveRoot, nick, "压制成品")
	partsDir := filepath.Join(saveRoot, nick, partsDirName)
	metaDir := filepath.Join(dataDir, "sessions", nick, date, timeStr)
	for _, d := range []string{origDir, finalDir, partsDir, metaDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	// 读取旧 meta（如有）
	var meta *SessionMeta
	if data, err := os.ReadFile(oldMetaPath); err == nil {
		var m SessionMeta
		if jsonUnmarshal(data, &m) == nil {
			meta = &m
		}
	}
	if meta == nil {
		start := date + "T" + strings.ReplaceAll(timeStr, "-", ":") + ":00"
		meta = &SessionMeta{
			WebRID:       "",
			Nickname:     nick,
			Start:        start,
			EncodeStatus: "done",
		}
	}
	// 文件名冲突时加序号
	for i := 1; fileExists(filepath.Join(origDir, name+".ts")) || fileExists(filepath.Join(finalDir, name+"_encoded.mp4")); i++ {
		name = nick + "_" + date + "_" + timeStr + "_" + itoa(i)
	}

	// 1) 原素材 .ts：多分段则先合并
	newTS := filepath.Join(origDir, name+".ts")
	allParts := append([]string{}, parts...)
	if fileExists(sourceTS) {
		allParts = append([]string{sourceTS}, allParts...)
	}
	if len(allParts) > 0 {
		if err := mergeOldParts(allParts, newTS); err == nil {
			for _, p := range allParts {
				_ = os.Remove(p)
			}
		}
	}
	// 2) .ass：原目录的 danmaku.ass
	oldASS := filepath.Join(oldDir, "danmaku.ass")
	newASS := filepath.Join(origDir, name+".ass")
	if fileExists(oldASS) {
		_ = os.Rename(oldASS, newASS)
		meta.ASSFile = newASS
	}
	// 3) 成品 mp4
	for _, enc := range encoded {
		dst := filepath.Join(finalDir, name+"_encoded.mp4")
		_ = os.Rename(enc, dst)
		meta.OutputFile = dst
		meta.EncodedBytes = fileSize(dst)
	}
	// 4) 元数据 & 弹幕日志
	oldJSONL := filepath.Join(oldDir, "danmaku.jsonl")
	if fileExists(oldJSONL) {
		_ = os.Rename(oldJSONL, filepath.Join(metaDir, "danmaku.jsonl"))
	}
	if fileExists(oldMetaPath) {
		_ = os.Remove(oldMetaPath)
	}
	meta.Dir = filepath.Join(saveRoot, nick)
	meta.Name = name
	meta.OrigDir = origDir
	meta.FinalDir = finalDir
	meta.PartsDir = partsDir
	meta.MetaDir = metaDir
	if meta.Nickname == "" {
		meta.Nickname = nick
	}
	if meta.Start == "" {
		meta.Start = date + "T" + strings.ReplaceAll(timeStr, "-", ":") + ":00"
	}
	if meta.SourceFile == "" && fileExists(newTS) {
		meta.SourceFile = newTS
	}
	if meta.SourceBytes == 0 && fileExists(newTS) {
		meta.SourceBytes = fileSize(newTS)
	}
	meta.DanmakuCount = countDanmaku(filepath.Join(metaDir, "danmaku.jsonl"))
	if meta.EncodedBytes == 0 && len(encoded) > 0 {
		meta.EncodedBytes = fileSize(filepath.Join(finalDir, name+"_encoded.mp4"))
	}
	if meta.EncodeStatus == "" || meta.EncodeStatus == "pending" {
		if meta.EncodedBytes > 0 {
			meta.EncodeStatus = "done"
		}
	}
	saveMeta(metaDir, meta)
	// 5) 清理空旧目录
	removeIfEmpty(oldDir)
	return true
}

func mergeOldParts(parts []string, target string) error {
	sort.Strings(parts)
	switch len(parts) {
	case 0:
		return nil
	case 1:
		return os.Rename(parts[0], target)
	default:
		return concatParts(parts, target)
	}
}

func removeIfEmpty(dir string) {
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}

func countDanmaku(path string) int64 {
	events, err := loadDanmakuEvents(path)
	if err != nil {
		return 0
	}
	return int64(len(events))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
