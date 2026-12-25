package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// TestHistoryDeleteAndClear 验证历史记录的 id 生成、单条删除、清空全部，以及 /api/history 的 DELETE 接口。
func TestHistoryDeleteAndClear(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	root := e.Config().Recording.SavePath

	// 造 3 条历史（模拟录制会话收尾/压制完成时的 addHistory 调用）
	m1 := &SessionMeta{
		WebRID: "111", Nickname: "主播A", Dir: filepath.Join(root, "主播A"),
		OrigDir: filepath.Join(root, "主播A", "原始素材"), FinalDir: filepath.Join(root, "主播A", "压制成品"),
		SourceFile: filepath.Join(root, "主播A", "原始素材", "主播A_2026-12-23_00-00-01.ts"),
		OutputFile: filepath.Join(root, "主播A", "压制成品", "主播A_2026-12-23_00-00-01_encoded.mp4"),
		Start:      "2026-12-23T00:00:01+08:00", End: "2026-12-23T00:10:01+08:00",
		DurationSec: 600, DanmakuCount: 10, SourceBytes: 1000, EncodedBytes: 500,
		EncodeStatus: "done",
	}
	m2 := &SessionMeta{
		WebRID: "222", Nickname: "主播B", Dir: filepath.Join(root, "主播B"),
		OrigDir: filepath.Join(root, "主播B", "原始素材"), FinalDir: filepath.Join(root, "主播B", "压制成品"),
		SourceFile: filepath.Join(root, "主播B", "原始素材", "主播B_2026-12-23_01-00-01.ts"),
		Start:      "2026-12-23T01:00:01+08:00", End: "2026-12-23T01:05:01+08:00",
		DurationSec: 300, DanmakuCount: 5, SourceBytes: 800, EncodedBytes: 0,
		EncodeStatus: "pending",
	}
	m3 := &SessionMeta{
		WebRID: "333", Nickname: "主播C", Dir: filepath.Join(root, "主播C"),
		OrigDir: filepath.Join(root, "主播C", "原始素材"), FinalDir: filepath.Join(root, "主播C", "压制成品"),
		SourceFile: filepath.Join(root, "主播C", "原始素材", "主播C_2026-12-23_02-00-01.ts"),
		OutputFile: filepath.Join(root, "主播C", "压制成品", "主播C_2026-12-23_02-00-01_encoded.mp4"),
		Start:      "2026-12-23T02:00:01+08:00", End: "2026-12-23T02:20:01+08:00",
		DurationSec: 1200, DanmakuCount: 20, SourceBytes: 2000, EncodedBytes: 1200,
		EncodeStatus: "done",
	}
	e.addHistory(m1)
	e.addHistory(m2)
	e.addHistory(m3)

	hist := e.History()
	if len(hist) != 3 {
		t.Fatalf("期望 3 条历史，实际 %d", len(hist))
	}
	// 每条都应有 ID；且带成品的条目应带相对路径
	var id1, id2 string
	for _, h := range hist {
		if h.ID == "" {
			t.Fatalf("历史条目缺少 id: %+v", h)
		}
		if h.Name == "主播A" {
			id1 = h.ID
			if h.SourceRel == "" || h.OutputRel == "" {
				t.Fatalf("主播A 应有 source_rel/output_rel，实际 %+v", h)
			}
			if h.OutputRel != "主播A/压制成品/主播A_2026-12-23_00-00-01_encoded.mp4" {
				t.Fatalf("output_rel 错误: %q", h.OutputRel)
			}
		}
		if h.Name == "主播B" {
			id2 = h.ID
			if h.OutputRel != "" {
				t.Fatalf("无成品不应有 output_rel: %q", h.OutputRel)
			}
			if h.SourceRel == "" {
				t.Fatalf("应有 source_rel: %+v", h)
			}
		}
	}

	// 单条删除
	if !e.DeleteHistory(id1) {
		t.Fatal("删除主播A历史应成功")
	}
	if e.DeleteHistory("不存在的id") {
		t.Fatal("删除不存在的 id 应返回 false")
	}
	if len(e.History()) != 2 {
		t.Fatalf("删除 1 条后应剩 2 条，实际 %d", len(e.History()))
	}

	// HTTP 接口 DELETE 单条（id 含 '+'，必须像前端一样做 URL 编码）
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/history?id="+url.QueryEscape(id2), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE 单条应返回 200，实际 %d", resp.StatusCode)
	}
	if len(e.History()) != 1 {
		t.Fatalf("DELETE 后应剩 1 条，实际 %d", len(e.History()))
	}

	// 不存在的 id 应 404，缺 id 应 400
	for _, c := range []struct {
		url  string
		want int
	}{
		{srv.URL + "/api/history?id=nope", 404},
		{srv.URL + "/api/history", 400},
	} {
		req2, _ := http.NewRequest(http.MethodDelete, c.url, nil)
		r2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		if r2.StatusCode != c.want {
			t.Fatalf("%s 应返回 %d，实际 %d", c.url, c.want, r2.StatusCode)
		}
	}

	// 清空全部
	req3, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/history?all=1", nil)
	r3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(r3.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["cleared"].(float64) != 1 {
		t.Fatalf("应清空 1 条，实际 %v", out["cleared"])
	}
	if len(e.History()) != 0 {
		t.Fatalf("清空后应无历史，实际 %d", len(e.History()))
	}

	// GET 仍返回数组（空数组，不是 null）
	req4, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/history", nil)
	r4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	defer r4.Body.Close()
	var got []HistoryItem
	if err := json.NewDecoder(r4.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("清空后 GET 应返回空数组，实际 %d 条", len(got))
	}
}

// TestEncodeHistorySeparation 验证「录制历史」与「压制历史」互相独立：
// 压制完成写入压制历史、不影响录制历史；/api/encode-history 的 GET/DELETE 正常。
func TestEncodeHistorySeparation(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	root := e.Config().Recording.SavePath
	orig := filepath.Join(root, "主播A", "原始素材", "主播A_2026-12-23_00-00-01.ts")
	out := filepath.Join(root, "主播A", "压制成品", "主播A_2026-12-23_00-00-01_encoded.mp4")

	// 录制结束：写录制历史（此时还没有成品）
	rec := &SessionMeta{
		WebRID: "111", Nickname: "主播A", Dir: filepath.Join(root, "主播A"),
		OrigDir: filepath.Join(root, "主播A", "原始素材"), FinalDir: filepath.Join(root, "主播A", "压制成品"),
		SourceFile: orig, Start: "2026-12-23T00:00:01+08:00", End: "2026-12-23T00:10:01+08:00",
		DurationSec: 600, DanmakuCount: 10, SourceBytes: 1000, EncodeStatus: "pending",
	}
	e.addHistory(rec)
	if len(e.History()) != 1 || len(e.EncodeHistory()) != 0 {
		t.Fatalf("录制结束后：录制历史应 1 条、压制历史应 0 条，实际 %d/%d", len(e.History()), len(e.EncodeHistory()))
	}

	// 压制完成：写压制历史，录制历史不新增
	done := *rec
	done.OutputFile = out
	done.EncodedBytes = 500
	done.EncodeStatus = "done"
	done.EncoderUsed = "硬件编码(h264_vaapi)"
	e.addEncodeHistory(&done)
	if len(e.History()) != 1 || len(e.EncodeHistory()) != 1 {
		t.Fatalf("压制完成后：录制历史应 1 条、压制历史应 1 条，实际 %d/%d", len(e.History()), len(e.EncodeHistory()))
	}
	eh := e.EncodeHistory()[0]
	if eh.OutputRel != "主播A/压制成品/主播A_2026-12-23_00-00-01_encoded.mp4" {
		t.Fatalf("压制历史 output_rel 错误: %q", eh.OutputRel)
	}
	if eh.OutputRel == "" || eh.SourceRel == "" {
		t.Fatalf("压制历史应带成品与原素材相对路径: %+v", eh)
	}

	// GET /api/encode-history
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/encode-history")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list []HistoryItem
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Status != "done" {
		t.Fatalf("GET /api/encode-history 结果不对: %+v", list)
	}

	// DELETE 单条：只影响压制历史，录制历史不受影响
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/encode-history?id="+url.QueryEscape(eh.ID), nil)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 200 {
		t.Fatalf("DELETE 压制历史应 200，实际 %d", r2.StatusCode)
	}
	if len(e.EncodeHistory()) != 0 || len(e.History()) != 1 {
		t.Fatalf("删压制历史后：压制历史应 0、录制历史仍 1，实际 %d/%d", len(e.EncodeHistory()), len(e.History()))
	}

	// DELETE all
	e.addEncodeHistory(&done)
	req3, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/encode-history?all=1", nil)
	r3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Body.Close()
	if r3.StatusCode != 200 || len(e.EncodeHistory()) != 0 {
		t.Fatalf("清空压制历史失败，status=%d len=%d", r3.StatusCode, len(e.EncodeHistory()))
	}
	// 录制历史仍然不受影响
	if len(e.History()) != 1 {
		t.Fatalf("清空压制历史不应影响录制历史，实际 %d", len(e.History()))
	}
}

// TestRelUnderRoot 验证相对路径转换（根目录外/空路径都应返回空串）。
func TestRelUnderRoot(t *testing.T) {
	root := filepath.Join("/data", "recordings")
	cases := []struct {
		abs  string
		want string
	}{
		{filepath.Join(root, "主播A", "压制成品", "x_encoded.mp4"), "主播A/压制成品/x_encoded.mp4"},
		{filepath.Join(root, "主播A"), "主播A"},
		{"/etc/passwd", ""},
		{"", ""},
		{filepath.Join(root, "..", "other", "x.ts"), ""},
	}
	for _, c := range cases {
		if got := relUnderRoot(root, c.abs); got != c.want {
			t.Errorf("relUnderRoot(%q) = %q, want %q", c.abs, got, c.want)
		}
	}
}

// TestPruneMissingHistory 验证「清理失效记录」：
// 原素材 / 成品文件还在的保留，已被删除（stat 失败）的剔掉；没有路径的记录保留不动。
func TestPruneMissingHistory(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dataDir, "config", "config.yaml")
	e, err := NewEngine(dataDir, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	root := e.Config().Recording.SavePath
	origDir := filepath.Join(root, "主播A", "原始素材")
	finalDir := filepath.Join(root, "主播A", "压制成品")
	if err := os.MkdirAll(origDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 两条原素材：keep 的在，gone 的被删
	keepTS := filepath.Join(origDir, "keep.ts")
	goneTS := filepath.Join(origDir, "gone.ts")
	if err := os.WriteFile(keepTS, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(goneTS)

	e.addHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		SourceFile: keepTS, Start: "2026-12-23T00:00:01+08:00", EncodeStatus: "done",
	})
	e.addHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		SourceFile: goneTS, Start: "2026-12-23T01:00:01+08:00", EncodeStatus: "done",
	})
	// 没有路径的记录：不应被当成失效清掉
	e.addHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		Start: "2026-12-23T02:00:01+08:00", EncodeStatus: "pending",
	})
	if len(e.History()) != 3 {
		t.Fatalf("期望 3 条录制历史，实际 %d", len(e.History()))
	}
	n := e.PruneMissingHistory()
	if n != 1 {
		t.Fatalf("应清理 1 条失效录制历史，实际 %d", n)
	}
	after := e.History()
	if len(after) != 2 {
		t.Fatalf("清理后应剩 2 条，实际 %d", len(after))
	}
	for _, h := range after {
		if h.SourceFile == goneTS {
			t.Fatalf("被删文件的记录未被清掉: %+v", h)
		}
	}

	// 压制历史：成品在的保留、已删的剔除；没有成品路径（失败/取消）的保留
	keepMP4 := filepath.Join(finalDir, "keep_encoded.mp4")
	goneMP4 := filepath.Join(finalDir, "gone_encoded.mp4")
	if err := os.WriteFile(keepMP4, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.addEncodeHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		OutputFile: keepMP4, Start: "2026-12-23T00:00:01+08:00", EncodeStatus: "done",
	})
	e.addEncodeHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		OutputFile: goneMP4, Start: "2026-12-23T01:00:01+08:00", EncodeStatus: "done",
	})
	e.addEncodeHistory(&SessionMeta{
		WebRID: "1", Nickname: "主播A", Dir: filepath.Join(root, "主播A"), OrigDir: origDir, FinalDir: finalDir,
		Start: "2026-12-23T02:00:01+08:00", EncodeStatus: "failed",
	})
	if len(e.EncodeHistory()) != 3 {
		t.Fatalf("期望 3 条压制历史，实际 %d", len(e.EncodeHistory()))
	}
	n2 := e.PruneMissingEncodeHistory()
	if n2 != 1 {
		t.Fatalf("应清理 1 条失效压制历史，实际 %d", n2)
	}
	if len(e.EncodeHistory()) != 2 {
		t.Fatalf("清理后应剩 2 条压制历史，实际 %d", len(e.EncodeHistory()))
	}

	// 通过 HTTP 接口：DELETE ?missing=1 正常返回 pruned 字段
	srv := httptest.NewServer(newRouter(e, http.Dir(t.TempDir())))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/history?missing=1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["pruned"]; !ok {
		t.Fatalf("响应应含 pruned 字段: %+v", out)
	}
	req2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/encode-history?missing=1", nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var out2 map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil {
		t.Fatal(err)
	}
	if _, ok := out2["pruned"]; !ok {
		t.Fatalf("响应应含 pruned 字段: %+v", out2)
	}
}
