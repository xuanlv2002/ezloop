/*
Package filetools 提供文件读写、编辑、搜索与终端工具，经 StartHook 注入；
依赖 fs.FileSystem 最小接口，写类操作按路径串行化，终端有真实副作用。
*/
package filetools

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/xuanlv2002/ezloop/ext/fs"
	"github.com/xuanlv2002/ezloop/types"
)

type Hook struct {
	fsys    fs.FileSystem
	workDir string                                                  // terminal 执行目录（空 = 进程 cwd）
	onImage func(path, mime string) (text string, loadAsImage bool) // 图片分支裁决（nil = 默认插图）

	mu    sync.Mutex
	locks map[string]*sync.Mutex // per-path 修改队列
}

/*
	New 创建文件与终端工具 hook；WithWorkDir 可指定 terminal 执行目录，

WithImageHandler 可裁决 read_file 的图片分支。
*/
func New(fsys fs.FileSystem, opts ...Option) *Hook {
	h := &Hook{fsys: fsys, locks: make(map[string]*sync.Mutex)}
	for _, o := range opts {
		o(h)
	}
	return h
}

/* Option 是 hook 装配选项。 */
type Option func(*Hook)

/* WithWorkDir 设定 terminal 工具的执行目录（空串保持进程 cwd）。 */
func WithWorkDir(dir string) Option {
	return func(h *Hook) { h.workDir = dir }
}

/*
	WithImageHandler 裁决 read_file 的图片分支：读到图片（魔数判定）时

不再按文本分页（乱码）。loadAsImage=true 走默认的标记→OnLoop 转换
（持久化 user 图片消息）；false 返回 text 作为普通工具结果（如无视觉
模型引导改用识别工具）。
*/
func WithImageHandler(fn func(path, mime string) (text string, loadAsImage bool)) Option {
	return func(h *Hook) { h.onImage = fn }
}

func (h *Hook) Name() string { return "filetools" }

/* OnStart 注册文件五件套工具（OS 提示走 Guide 声明）。 */
func (h *Hook) OnStart(_ context.Context, state *types.LoopState) error {
	state.Tools.Register(readTool(h))
	state.Tools.Register(writeTool(h))
	state.Tools.Register(editTool(h))
	state.Tools.Register(grepTool(h))
	state.Tools.Register(terminalTool(h.workDir))
	return nil
}

/* Guide 声明系统环境提示：terminal 按当前 OS 的原生 shell 语法写命令（引擎组装期统一追加）。 */
func (h *Hook) Guide() string {
	return "# 系统环境\n当前操作系统：" + runtime.GOOS +
		"（terminal 工具用系统原生 shell 执行，Windows 请写 cmd 语法 dir/type，" +
		"类 Unix 请写 POSIX 语法 ls/cat；文件内容搜索用内置 grep 工具，不要用 terminal 跑 findstr/grep）"
}

/*
OnLoop 把本轮工具批的 image_loaded 标记转换为持久化的 user 图片消息。

本轮批的边界由消息结构天然划定：从尾部向前收集 tool 消息，遇到第一条
assistant 停止（批内 tool_use 的载体）。批内全部标记对应的图片合并为
一条 user 消息：

	<image_loaded>
	C:/路径1
	目的：这次看图要确认什么
	C:/路径2
	</image_loaded>

（Images 携带 base64），插在批的最后一条 tool 消息之后，随历史落盘
——重启后 provider 直接带图。目的行紧跟在对应路径之后，让模型后续
回看时知道每张图当时为何存在。

已加载成功的 tool 结果不改写：标记文本自解释（图片消息紧随其后）。
加载**失败**的标记会被改写成带 error 属性的说明（见下）——原逻辑留着
原标记不管，但模型看到 `<image_loaded path="..."/>` 会以为自己拿到了
图，然后凭空描述一张没看到的图；恢复旧会话时尤其常见（标记在历史里，
附件早已被清理）。
assistant（tool_use）才有 tool 结果，上一批之后必有新的 assistant
边界挡住回扫；取消轮残留进历史的标记不补偿。
*/
func (h *Hook) OnLoop(ctx context.Context, state *types.LoopState) error {
	var toolIdx []int // 本轮批的 tool 消息下标（从尾往前收集）
	for i := len(state.Messages) - 1; i >= 0; i-- {
		if state.Messages[i].Role == types.RoleAssistant {
			break
		}
		if state.Messages[i].Role == types.RoleTool {
			toolIdx = append(toolIdx, i)
		}
	}
	if len(toolIdx) == 0 {
		return nil
	}
	slices.Reverse(toolIdx) // 恢复批内时间序（与 tool_use 对应顺序一致）
	var imgs []types.ImagePart
	var paths, notes []string
	for _, i := range toolIdx {
		content := state.Messages[i].Content
		locs := imageMarkRe.FindAllStringSubmatchIndex(content, -1)
		if len(locs) == 0 {
			continue
		}
		// 失败标记的改写位置：收集后从后往前替换，避免索引偏移
		type repl struct {
			start, end int
			text       string
		}
		var repls []repl
		for _, loc := range locs {
			path := content[loc[2]:loc[3]]
			note := ""
			if loc[4] >= 0 {
				note = content[loc[4]:loc[5]]
			}
			img, err := h.loadImage(ctx, path)
			if err != nil {
				/* 加载失败必须把请求标记改成明确说明：留着原标记的话，模型看到
				   <image_loading path="..."/> 会以为自己拿到了图，然后凭空描述
				   一张没看到的图。典型场景是恢复旧会话——标记在历史里，而
				   附件早被清理。改写后的标记带 error 属性，不再匹配
				   imageMarkRe（path 后不是 note 也不是 />），不会被重复处理。 */
				repls = append(repls, repl{
					start: loc[0], end: loc[1],
					text: fmt.Sprintf(`<%s path=%q error=%q/>`, imageLoadingTag, path, err.Error()),
				})
				continue
			}
			imgs = append(imgs, img)
			paths = append(paths, path)
			notes = append(notes, note)
		}
		for j := len(repls) - 1; j >= 0; j-- { // 从后往前改，前面位置不受影响
			r := repls[j]
			content = content[:r.start] + r.text + content[r.end:]
		}
		if len(repls) > 0 {
			state.Messages[i].Content = content
		}
	}
	if len(imgs) == 0 {
		return nil
	}
	var body strings.Builder
	for i, p := range paths {
		body.WriteString("\n" + p)
		if notes[i] != "" {
			body.WriteString("\n目的：" + notes[i])
		}
	}
	last := toolIdx[len(toolIdx)-1] // 恢复正序后，末位即批内最大下标
	msg := types.Message{
		Role:    types.RoleUser,
		Content: "<" + imageLoadedTag + ">" + body.String() + "\n</" + imageLoadedTag + ">",
		Images:  imgs,
	}
	state.Messages = slices.Insert(state.Messages, last+1, msg)
	return nil
}

/* loadImage 读盘并转为 ImagePart（魔数推 MIME、上限校验）。失败时返回原因给调用方改写标记。 */
func (h *Hook) loadImage(ctx context.Context, path string) (types.ImagePart, error) {
	data, err := h.fsys.Read(ctx, path)
	if err != nil {
		return types.ImagePart{}, fmt.Errorf("文件读取失败（可能已被删除或路径不对），图片未加载进上下文")
	}
	if len(data) > readMaxImageBytes {
		return types.ImagePart{}, fmt.Errorf("图片 %d 字节，超过 %d 字节上限，未加载进上下文；请先缩小或改用路径引用",
			len(data), readMaxImageBytes)
	}
	mime := imageMime(data)
	if mime == "" {
		return types.ImagePart{}, fmt.Errorf("不是可识别的图片格式，未加载进上下文")
	}
	return types.ImagePart{MimeType: mime, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

/* lockPath 返回路径级修改队列锁：同一文件的修改串行，不同文件并行。 */
func (h *Hook) lockPath(path string) func() {
	h.mu.Lock()
	l, ok := h.locks[path]
	if !ok {
		l = &sync.Mutex{}
		h.locks[path] = l
	}
	h.mu.Unlock()
	l.Lock()
	return l.Unlock
}
