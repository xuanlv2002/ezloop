package filetools

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/xuanlv2002/ezloop/ext/fs"
	"github.com/xuanlv2002/ezloop/types"
)

type fakeFS struct{ files map[string][]byte }

func (f fakeFS) Read(_ context.Context, p string) ([]byte, error) {
	if d, ok := f.files[p]; ok {
		return d, nil
	}
	return nil, errors.New("not found")
}
func (f fakeFS) Write(_ context.Context, _ string, _ []byte) error { return nil }
func (f fakeFS) List(_ context.Context, _ string) ([]fs.Entry, error) {
	return nil, nil
}
func (f fakeFS) Edit(_ context.Context, _, _, _ string) (int, error) { return 0, nil }

var png1x1 = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}

/* readTool 读图返回标记 → OnLoop 转换为插图消息（位置/格式/幂等） */
func TestOnLoopConvertsMarkToImageMessage(t *testing.T) {
	h := New(fakeFS{files: map[string][]byte{"/tmp/a.png": png1x1}})
	tool := readTool(h)
	out, err := tool.Invoke(context.Background(), mustJSON(`{"path":"/tmp/a.png"}`))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(out, `<image_loading path="/tmp/a.png"/>`) {
		t.Fatalf("read output = %q, want image_loading mark（工具结果里是“请加载”的请求，不是已加载）", out)
	}
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleUser, Content: "q"},
		{Role: types.RoleAssistant, Content: "", ToolCalls: []types.ToolCall{{ID: "c1", Name: "read_file"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: out},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 4 {
		t.Fatalf("messages = %d, want 4 (插图后)", len(state.Messages))
	}
	img := state.Messages[3]
	if img.Role != types.RoleUser || len(img.Images) != 1 || img.Images[0].MimeType != "image/png" {
		t.Fatalf("image msg = %+v", img)
	}
	if want := base64.StdEncoding.EncodeToString(png1x1); img.Images[0].Data != want {
		t.Fatalf("data mismatch")
	}
	if img.Content != "<image_loaded>\n/tmp/a.png\n</image_loaded>" {
		t.Fatalf("content = %q", img.Content)
	}
	if !strings.Contains(state.Messages[2].Content, `<image_loading path="/tmp/a.png"/>`) {
		t.Fatalf("tool result should keep the request mark verbatim: %q", state.Messages[2].Content)
	}
}

/* 批内多个标记合并为一条 user 消息（多图） */
func TestOnLoopMergesBatchMarks(t *testing.T) {
	h := New(fakeFS{files: map[string][]byte{"/tmp/a.png": png1x1, "/tmp/b.png": png1x1}})
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: "c1"}, {ID: "c2"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: imageLoadingMark("/tmp/a.png", "")},
		{Role: types.RoleTool, ToolCallID: "c2", Content: imageLoadingMark("/tmp/b.png", "")},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 4 {
		t.Fatalf("messages = %d, want 4 (一条合并消息)", len(state.Messages))
	}
	img := state.Messages[3]
	if img.Role != types.RoleUser || len(img.Images) != 2 {
		t.Fatalf("merged msg = %+v", img)
	}
	if img.Content != "<image_loaded>\n/tmp/a.png\n/tmp/b.png\n</image_loaded>" {
		t.Fatalf("content = %q", img.Content)
	}
}

/* assistant 边界：之前的残留标记（取消轮落盘）不补偿 */
func TestOnLoopStopsAtAssistantBoundary(t *testing.T) {
	h := New(fakeFS{files: map[string][]byte{"/tmp/a.png": png1x1}})
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleTool, ToolCallID: "c0", Content: imageLoadingMark("/tmp/a.png", "")}, // 上批残留
		{Role: types.RoleAssistant, Content: "answer"},
		{Role: types.RoleUser, Content: "q"},
		{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: "c1"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: imageLoadingMark("/tmp/a.png", "")},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 6 {
		t.Fatalf("messages = %d, want 6 (只处理边界后的)", len(state.Messages))
	}
	if !strings.Contains(state.Messages[0].Content, "<image_loading") {
		t.Fatalf("stale mark should be left untouched: %q", state.Messages[0].Content)
	}
	if !strings.Contains(state.Messages[5].Content, "<image_loaded>\n/tmp/a.png") {
		t.Fatalf("new mark should convert to image_loaded message: %q", state.Messages[5].Content)
	}
	/* 两者必须区分：工具结果是 image_loading（请求），转换后是 image_loaded（已加载） */
	if strings.Contains(state.Messages[5].Content, "image_loading") {
		t.Fatalf("转换后不该还带请求标记: %q", state.Messages[5].Content)
	}
}

/*
文件缺失：不插图，并把标记改写成带 error 的说明。

留着原标记的话模型会以为自己拿到了图——恢复旧会话时附件早被清、标记还在
历史里，模型就会凭空描述一张没看到的图。
*/
func TestOnLoopMissingFile(t *testing.T) {
	h := New(fakeFS{files: map[string][]byte{}})
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: "c1"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: imageLoadingMark("/gone.png", "")},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("missing file should not insert, got %d", len(state.Messages))
	}
	got := state.Messages[1].Content
	if !strings.Contains(got, `error="文件读取失败`) {
		t.Fatalf("标记应改写成带 error 的说明: %q", got)
	}
	if !strings.Contains(got, `/gone.png`) {
		t.Fatalf("改写后应保留路径: %q", got)
	}
	// 改写后的标记不能再被当成待加载标记（否则每轮都尝试一遍）
	if imageMarkRe.MatchString(got) {
		t.Fatalf("error 标记不应匹配 imageMarkRe: %q", got)
	}
}

/*
超上限的图片也改写标记，且原因要说清楚是尺寸问题。
*/
func TestOnLoopOversizeImage(t *testing.T) {
	big := make([]byte, readMaxImageBytes+1)
	copy(big, []byte("\x89PNG\r\n\x1a\n"))
	h := New(fakeFS{files: map[string][]byte{"/big.png": big}})
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: "c1"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: imageLoadingMark("/big.png", "")},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("oversize should not insert, got %d", len(state.Messages))
	}
	got := state.Messages[1].Content
	if !strings.Contains(got, "超过") || !strings.Contains(got, "上限") {
		t.Fatalf("超限原因应说明尺寸: %q", got)
	}
}

/*
一批里部分成功、部分失败：成功照常插图，失败的各自改写。
*/
func TestOnLoopPartialFailure(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 32))
	h := New(fakeFS{files: map[string][]byte{"/ok.png": png}})
	content := imageLoadingMark("/ok.png", "") + "\n" + imageLoadingMark("/missing.png", "")
	state := &types.LoopState{Messages: []types.Message{
		{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: "c1"}}},
		{Role: types.RoleTool, ToolCallID: "c1", Content: content},
	}}
	if err := h.OnLoop(context.Background(), state); err != nil {
		t.Fatalf("onloop: %v", err)
	}
	if len(state.Messages) != 3 {
		t.Fatalf("应插入一条图片消息, got %d", len(state.Messages))
	}
	if !strings.Contains(state.Messages[1].Content, `error="`) {
		t.Fatalf("失败的标记应被改写: %q", state.Messages[1].Content)
	}
	if !strings.Contains(state.Messages[1].Content, `/ok.png`) {
		t.Fatalf("成功的路径应保留: %q", state.Messages[1].Content)
	}
	if len(state.Messages[2].Images) != 1 {
		t.Fatalf("成功的那张应插图, got %d", len(state.Messages[2].Images))
	}
}

func mustJSON(s string) []byte { return []byte(s) }
