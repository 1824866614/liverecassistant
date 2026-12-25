package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMigrateOldLayout 验证旧版（<时间>/source.ts + *_encoded.mp4 + meta.json + danmaku.*）
// 能迁移为新版：原始素材/<name>.ts+.ass、压制成品/<name>_encoded.mp4、sessions/.../meta.json+danmaku.jsonl。
func TestMigrateOldLayout(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	saveRoot := filepath.Join(dataDir, "recordings")
	old := filepath.Join(saveRoot, "测试主播", "2026-12-16", "02-56-57")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(name string, size int) {
		p := filepath.Join(old, name)
		b := make([]byte, size)
		for i := range b {
			b[i] = byte(i)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("source.ts", 4096)
	writeFile("danmaku.ass", 512)
	writeFile("测试主播_2026-12-16_02-56-57_encoded.mp4", 8192)
	writeFile("danmaku.jsonl", 128)
	writeFile("meta.json", 64)

	n := migrateRecordings(dataDir, saveRoot)
	if n != 1 {
		t.Fatalf("期望迁移 1 个会话，实际 %d", n)
	}
	name := "测试主播_2026-12-16_02-56-57"
	origDir := filepath.Join(saveRoot, "测试主播", "原始素材")
	finalDir := filepath.Join(saveRoot, "测试主播", "压制成品")
	metaDir := filepath.Join(dataDir, "sessions", "测试主播", "2026-12-16", "02-56-57")
	for _, p := range []string{
		filepath.Join(origDir, name+".ts"),
		filepath.Join(origDir, name+".ass"),
		filepath.Join(finalDir, name+"_encoded.mp4"),
		filepath.Join(metaDir, "meta.json"),
		filepath.Join(metaDir, "danmaku.jsonl"),
	} {
		if !fileExists(p) {
			t.Errorf("迁移后缺少文件: %s", p)
		}
	}
	if fileExists(old) {
		t.Errorf("旧会话目录未清理: %s", old)
	}
	m, err := loadMeta(metaDir)
	if err != nil {
		t.Fatalf("读取迁移后的 meta 失败: %v", err)
	}
	t.Logf("迁移后 meta: name=%s source=%s encoded=%s status=%s", m.Name, m.SourceFile, m.OutputFile, m.EncodeStatus)
	if m.Name != name || m.EncodedBytes == 0 {
		t.Fatalf("meta 未正确回填: %+v", m)
	}
	// 录像目录内只允许 .ts/.mp4/.ass
	checkRecordingsOnlyMedia(t, saveRoot)
	// 幂等：第二次运行不会再迁移
	if n2 := migrateRecordings(dataDir, saveRoot); n2 != 0 {
		t.Fatalf("第二次迁移应为 0，实际 %d", n2)
	}
}

// TestMigrateDateLayer 验证 1.2.14 的 <主播>/<日期>/原始素材|压制成品 布局
// 会被上移为 <主播>/原始素材|压制成品，日期目录移除，meta 中旧路径同步修正。
func TestMigrateDateLayer(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	saveRoot := filepath.Join(dataDir, "recordings")
	name := "测试主播_2026-12-19_20-00-00"
	dayOrig := filepath.Join(saveRoot, "测试主播", "2026-12-19", "原始素材")
	dayFinal := filepath.Join(saveRoot, "测试主播", "2026-12-19", "压制成品")
	metaDir := filepath.Join(dataDir, "sessions", "测试主播", "2026-12-19", "20-00-00")
	for _, d := range []string{dayOrig, dayFinal, metaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dayOrig, name+".ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dayOrig, name+".ass"), []byte("ass"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dayFinal, name+"_encoded.mp4"), []byte("mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	saveMeta(metaDir, &SessionMeta{
		Dir:       filepath.Join(saveRoot, "测试主播", "2026-12-19"),
		Name:      name,
		OrigDir:   dayOrig,
		FinalDir:  dayFinal,
		MetaDir:   metaDir,
		Nickname:  "测试主播",
		EncodeStatus: "done",
	})

	if n := migrateRecordings(dataDir, saveRoot); n == 0 {
		t.Fatalf("期望发生迁移，实际 0")
	}
	origDir := filepath.Join(saveRoot, "测试主播", "原始素材")
	finalDir := filepath.Join(saveRoot, "测试主播", "压制成品")
	for _, p := range []string{
		filepath.Join(origDir, name+".ts"),
		filepath.Join(origDir, name+".ass"),
		filepath.Join(finalDir, name+"_encoded.mp4"),
	} {
		if !fileExists(p) {
			t.Errorf("上移后缺少文件: %s", p)
		}
	}
	if fileExists(filepath.Join(saveRoot, "测试主播", "2026-12-19")) {
		t.Errorf("日期目录应被移除: %s", filepath.Join(saveRoot, "测试主播", "2026-12-19"))
	}
	m, err := loadMeta(metaDir)
	if err != nil {
		t.Fatalf("读取 meta 失败: %v", err)
	}
	if m.OrigDir != origDir || m.FinalDir != finalDir || m.Dir != filepath.Join(saveRoot, "测试主播") {
		t.Errorf("meta 路径未修正: %+v", m)
	}
	checkRecordingsOnlyMedia(t, saveRoot)
	if n2 := migrateRecordings(dataDir, saveRoot); n2 != 0 {
		t.Fatalf("第二次迁移应为 0，实际 %d", n2)
	}
}
