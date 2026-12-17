/*
tools.go 定义 read_file / write_file / edit_file / terminal 四个工具；
schema 从参数结构体 tag 反射生成（json 定名、desc 描述、omitempty 定非必填）。
*/
package filetools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/xuanlv2002/ezloop/event"
	"github.com/xuanlv2002/ezloop/types"
)

/* EventToolOutput 是 terminal 执行中的实时输出事件（Data 为 ToolOutputData）。 */
const EventToolOutput = event.EventType("tool.output")

/* ToolOutputData 是 tool.output 的载荷：本次调用 + 增量文本。 */
type ToolOutputData struct {
	CallID string `json:"callId"`
	Name   string `json:"name"`
	Text   string `json:"text"`
}

/* termLiveInterval 是实时输出的最小事件间隔：长任务高频输出不塞满事件队列。 */
const termLiveInterval = 150 * time.Millisecond

/*
terminal 是"几秒出结果的一次性命令"专用：默认 60s、上限 5 分钟。会跑更久的
（下载、构建、dev server、容器）必须走共享终端——同步等待期间模型看不见
进度、被终止时只剩尾部输出，用户也不知道要等多久。上限写死不给调：模型
遇到超时就该换工具，而不是把等待时间越调越长。
*/
const (
	terminalDefaultTimeoutS = 60
	terminalMaxTimeoutS     = 300
)

/*
	termOutHead / termOutTail 是同步命令输出保留的头尾字节数：中间折叠成一行

省略说明。一次性命令的输出超过这个量，说明它本来就不该用同步方式跑。
*/
const (
	termOutHead = 16 << 10
	termOutTail = 8 << 10
)

const readDefaultLines = 2000     // 默认读取行数，防大文件一次撑爆上下文
const readMaxChars = 200_000      // 单次结果字符上限：分页限行不限字节，单行超长（minified）文件需另行设防
const readMaxImageBytes = 8 << 20 // 图片字节上限：超出不进上下文（多模态请求体积防线）

type readArgs struct {
	Path        string `json:"path" desc:"文件路径"`
	Offset      int    `json:"offset,omitempty" desc:"起始行号，1 起，默认 1"`
	Limit       int    `json:"limit,omitempty" desc:"读取行数，默认 2000"`
	LineNumbers bool   `json:"line_numbers,omitempty" desc:"每行前缀「行号+Tab」，供引用行号或 #L 锚点；编辑时不要把前缀抄进 old_text"`
	Note        string `json:"note,omitempty" desc:"读取图片时写明这次看图要确认什么；目的会随图片一起写入上下文。文本读取忽略"`
}

/* readMeta 是文本读取结果末尾的统一元信息（总行数/本次区间/续读 offset），warning 非空时带「!」提醒。 */
func readMeta(total, from, to, next int, warning string) string {
	read := ""
	if from > 0 && to >= from {
		read = fmt.Sprintf("%d-%d", from, to)
	}
	nextAttr := ""
	if next > 0 {
		nextAttr = fmt.Sprintf(` next_offset="%d"`, next)
	}
	warnAttr := ""
	if warning != "" {
		warnAttr = fmt.Sprintf(` warning="! %s"`, warning)
	}
	return fmt.Sprintf(`<read_file_meta total_lines="%d" read="%s"%s%s/>`, total, read, nextAttr, warnAttr)
}

/*
readTool 按行分页读取：offset/limit 缺省时读前 2000 行；尾部固定附
read_file_meta 元信息（总行数、本次行区间、续读 offset），模型据此
翻页——大文件对模型不再是只有前半截的黑盒。行数之外另有整段字符
上限（readMaxChars）：少数超长行文件（压缩 JS、单行大 JSON）行数不多
但体量巨大，按字符截断兜底。
图片文件走魔数判定的独立分支（文本分页对图片是乱码）：默认返回
imageLoadingMark 标记，由本 hook 的 OnLoop 在回边转换为持久化的
user 图片消息（全协议经 user+Images 通道携带）；装配 WithImageHandler
时由回调决定（loadAsImage=false 返回宿主文案，如无视觉引导）。
*/
func readTool(h *Hook) types.Tool {
	fsys := h.fsys
	return types.NewTool("read_file", "按行读取文件内容（默认第 1 行起 2000 行，可指定 offset/limit 翻页；单次最多返回 200000 字符，超出截断；需要引用行号或交付 file://...#L128 锚点时设 line_numbers=true，每行前缀「行号+Tab」；文本结果末尾固定附 <read_file_meta total_lines=\"总行数\" read=\"本次完整返回的起-止行\" next_offset=\"续读位置\" warning=\"!提醒\"/> 元信息（warning 为截断/越界等提醒），不是文件内容；图片文件作为图片消息进入上下文，不返回文本——用 note 写明这次看图要确认什么，目的会随图片一起写入上下文；二进制文件（pdf/ppt/压缩包/可执行等）暂不支持读取）",
		func(ctx context.Context, in *readArgs) (string, error) {
			if in.Path == "" {
				return "", errors.New("path is required")
			}
			if in.Offset <= 0 {
				in.Offset = 1
			}
			if in.Limit <= 0 {
				in.Limit = readDefaultLines
			}
			data, err := fsys.Read(ctx, in.Path)
			if err != nil {
				return "", err
			}
			if mime := imageMime(data); mime != "" {
				if len(data) > readMaxImageBytes {
					return fmt.Sprintf("[图片 %s 大小 %d 字节，超出 %d 字节上限，无法加载进上下文；请改用文件路径引用或外部识别工具]",
						in.Path, len(data), readMaxImageBytes), nil
				}
				if h.onImage != nil {
					if text, load := h.onImage(in.Path, mime); !load {
						return text, nil
					}
				}
				return imageLoadingMark(in.Path, in.Note), nil
			}
			// 二进制兜底：乱码干爆上下文，直接拒读
			if kind, bin := binaryKind(in.Path, data); bin {
				return fmt.Sprintf("read_file 当前暂不支持读取 %s 类型文件（%s）", kind, in.Path), nil
			}
			lines := splitLines(string(data))
			total := len(lines)
			if total == 0 {
				return readMeta(0, 0, 0, 0, ""), nil
			}
			if in.Offset > total {
				return readMeta(total, 0, 0, 0, fmt.Sprintf("offset %d 超出文件总行数 %d", in.Offset, total)), nil
			}
			from, to := in.Offset, min(in.Offset-1+in.Limit, total)
			window := lines[from-1 : to]
			if in.LineNumbers {
				window = slices.Clone(window)
				for i := range window {
					window[i] = fmt.Sprintf("%d\t%s", from+i, window[i])
				}
			}
			out := strings.Join(window, "\n")
			warning := ""
			if runes := utf8.RuneCountInString(out); runes > readMaxChars {
				out = string([]rune(out)[:readMaxChars])
				to = from + strings.Count(out, "\n") - 1 // 只算完整行，截断行留给续读
				warning = fmt.Sprintf("本次内容共 %d 字符，超出单次 %d 字符上限已截断；如需其余部分请分批次使用读取", runes, readMaxChars)
			}
			next := 0
			if to >= from && to < total {
				next = to + 1
			}
			return out + "\n" + readMeta(total, from, to, next, warning), nil
		})
}

/*
两个标签各表一件事，名字上是“进行”与“完成”的区别：

  - image_loading：工具结果里的**请求标记**（自闭合）。它只说明「请把这张图
    加载进上下文」，此刻还没有图片数据。失败时改成带 error 属性的同标签。
  - image_loaded：真正的**图片消息**（user 角色，Images 携 base64）。

为什么必须分开：两者曾共用 image_loaded，模型看到工具结果里的标记会以为自己
已经拿到了图，然后凭空描述一张没看到的图。
*/
const (
	imageLoadingTag = "image_loading" // 工具结果内的请求标记
	imageLoadedTag  = "image_loaded"  // 已加载的图片消息（Images 携 base64）
)

/*
imageLoadingMark 是工具结果内的机器标记：OnLoop 识别并转换为

user 图片消息（只在"结果入史→回边"窗口存在，历史里保留原样）。
note 非空时写入标记，OnLoop 会把它带到图片消息里。
*/
func imageLoadingMark(path, note string) string {
	if note = markerNote(note); note != "" {
		return fmt.Sprintf(`<%s path=%q note="%s"/>`, imageLoadingTag, path, note)
	}
	return fmt.Sprintf(`<%s path=%q/>`, imageLoadingTag, path)
}

/*
	markerNote 把看图目的压成单行标记属性值（空白折叠、双引号换单引号，

属性正则才安全）。
*/
func markerNote(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), `"`, `'`)
}

/* imageMarkRe 解析请求标记里的路径与可选目的（只认 image_loading，不认已加载后的 image_loaded）。 */
var imageMarkRe = regexp.MustCompile(`<image_loading path="([^"]*)"(?: note="([^"]*)")?\s*/>`)

/* imageMime 按魔数判定常见图片格式（覆盖多模态 API 的主流接受集）。 */
func imageMime(b []byte) string {
	switch {
	case len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "image/jpeg"
	case len(b) > 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(b) > 6 && (string(b[:6]) == "GIF87a" || string(b[:6]) == "GIF89a"):
		return "image/gif"
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

/* splitLines 按 \n 切行并剥掉 \r；结尾换行不产生末尾空行。 */
func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func writeTool(h *Hook) types.Tool {
	return types.NewTool("write_file", "写入文件（覆盖），自动创建目录",
		func(ctx context.Context, in *writeArgs) (string, error) {
			if in.Path == "" {
				return "", errors.New("path is required")
			}
			unlock := h.lockPath(in.Path)
			defer unlock()
			if err := h.fsys.Write(ctx, in.Path, []byte(in.Content)); err != nil {
				return "", err
			}
			return fmt.Sprintf("written %d bytes to %s", len(in.Content), in.Path), nil
		})
}

type editOp struct {
	OldText    string `json:"old_text" desc:"要替换的原文（可多行）；须与文件内容精确一致（含缩进、空行；CRLF/LF 自动归一）"`
	NewText    string `json:"new_text" desc:"替换后的文本；空串表示删除这段文本"`
	ReplaceAll bool   `json:"replace_all,omitempty" desc:"old_text 命中多处时全部替换；默认多处报错"`
}

type editArgs struct {
	Path  string   `json:"path"`
	Edits []editOp `json:"edits" desc:"按顺序应用的替换列表；整批原子，任一失败则不落盘"`
}

func editTool(h *Hook) types.Tool {
	return types.NewTool("edit_file",
		"对现有文件做一处或多处查找替换（整批原子）：edits 按顺序在内存中应用，任一失败则整批不落盘；返回每处的替换次数与行号。"+
			"old_text 必须与原文精确一致（含缩进与空行；CRLF/LF 自动归一），不命中直接报错；默认要求唯一，多处命中报错，要全部替换设 replace_all。",
		func(ctx context.Context, in *editArgs) (string, error) {
			if in.Path == "" || len(in.Edits) == 0 {
				return "", errors.New("path and edits are required")
			}
			for i := range in.Edits {
				if in.Edits[i].OldText == "" {
					return "", fmt.Errorf("edits[%d].old_text is required", i)
				}
			}
			unlock := h.lockPath(in.Path)
			defer unlock()
			data, err := h.fsys.Read(ctx, in.Path)
			if err != nil {
				return "", err
			}
			content := string(data)
			crlf := strings.Contains(content, "\r\n")
			if crlf {
				content = strings.ReplaceAll(content, "\r\n", "\n")
			}
			notes := make([]string, 0, len(in.Edits))
			for i, e := range in.Edits {
				oldText := strings.ReplaceAll(e.OldText, "\r\n", "\n")
				newText := strings.ReplaceAll(e.NewText, "\r\n", "\n")
				n := strings.Count(content, oldText)
				if n == 0 {
					return "", fmt.Errorf("edits[%d]: old_text 未精确命中；请重新 read_file，并按原文（含缩进、空行与换行）复制", i+1)
				}
				if n > 1 && !e.ReplaceAll {
					return "", fmt.Errorf("edits[%d]: old_text 命中 %d 处（%s），请补足上下文使其唯一，或设 replace_all=true",
						i+1, n, formatLineLabel(content, oldText))
				}
				where := formatLineLabel(content, oldText)
				content = strings.ReplaceAll(content, oldText, newText)
				notes = append(notes, fmt.Sprintf("#%d %s：替换 %d 处", i+1, where, n))
			}
			if crlf {
				content = strings.ReplaceAll(content, "\n", "\r\n")
			}
			if err := h.fsys.Write(ctx, in.Path, []byte(content)); err != nil {
				return "", err
			}
			return fmt.Sprintf("已编辑 %s：%s", in.Path, strings.Join(notes, "；")), nil
		})
}

/* formatLineLabel 返回 oldText 每次命中的行区间，压缩成「第 12-14、48 行」；超过 10 处截断。 */
func formatLineLabel(content, oldText string) string {
	span := lineSpan(oldText)
	var parts []string
	line, pos := 1, 0
	for {
		i := strings.Index(content[pos:], oldText)
		if i < 0 {
			break
		}
		abs := pos + i
		line += strings.Count(content[pos:abs], "\n")
		if len(parts) == 10 {
			parts = append(parts, "…")
			break
		}
		if span > 1 {
			parts = append(parts, fmt.Sprintf("%d-%d", line, line+span-1))
		} else {
			parts = append(parts, strconv.Itoa(line))
		}
		pos = abs + len(oldText)
		line += strings.Count(content[abs:pos], "\n")
	}
	return "第 " + strings.Join(parts, "、") + " 行"
}

/* lineSpan 返回文本覆盖的行数；末尾换行只是块结束符，不额外算一行。 */
func lineSpan(s string) int {
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

type terminalArgs struct {
	Command  string `json:"command" desc:"完整终端命令，语法须与当前系统一致"`
	TimeoutS int    `json:"timeout_s,omitempty" desc:"总超时秒数（默认 60，上限 300）。超时杀进程树，已产出输出与超时标记照常返回"`
	Tail     int    `json:"tail,omitempty" desc:"只返回输出末尾 N 行（0 = 全量）。输出很长时用它限行，不必拼 head/tail 管道"`
}

/*
terminalTool 在系统原生终端执行单条命令：Windows 是 cmd，类 Unix 是 sh。
workDir 为执行目录（空 = 进程 cwd）——宿主可把终端锚定到用户工作目录，
同时提示模型用绝对路径，命令不再依赖进程 cwd。
Windows 下命令前预置 chcp 65001（控制台与重定向文件转 UTF-8；审批按
模型提交的原始命令判定，不受此包装影响），且整条命令行经
SysProcAttr.CmdLine 原样传入（exec.Args 的 EscapeArg 会把模型命令里
的双引号写成 \"，cmd 不认反斜杠转义，带引号参数会被解析坏，见
terminalcmd_windows.go）。仍按 OEM 代码页输出的老程序由 decodeOutput
兜底解码。不做 shell 探测与切换——设计立场是
"模型适配环境"：工具描述与 system 注入都标明当前系统，模型据此书写
对应语法（Windows 写 dir/type/findstr，类 Unix 写 ls/cat/grep）。
输出为 stdout+stderr 合并，进上下文前做不丢信息的清理（cleanOutput）：
剥 ANSI 转义、合并 \r 进度覆盖。退出码恒在末行（[exit code N]，成功也带
0）；退出码非零时输出与退出码一并作为正常结果返回（不报工具错误）——
真实报错信息是模型自纠的依据，仅执行失败（无法启动）才是 error。
用户手动停止/打断本轮时父 ctx 被取消、进程被杀，此时的退出码不成立，
改写为明确的中断说明（不带 exit code），避免模型下一轮当成命令失败重试。
命令留下后台子进程（& 启动的服务、dev server、容器）时管道写端被占，
进程退出后 I/O 不会结束——这不影响已拿到的输出与退出码，照常返回并
注明（此前被当成执行失败，整段输出被丢掉）。
*/
func terminalTool(workDir string) types.Tool {
	return types.NewTool("terminal", terminalDesc(),
		func(ctx context.Context, in *terminalArgs) (string, error) {
			if strings.TrimSpace(in.Command) == "" {
				return "", errors.New("command is required")
			}
			timeout := clampTimeoutS(in.TimeoutS)
			tctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			cmd := terminalCmd(tctx, in.Command, workDir)
			// 边跑边发 tool.output（宿主实时展示），全量字节仍留给最终结果
			stream := newStreamWriter(ctx)
			cmd.Stdout, cmd.Stderr = stream, stream
			err := cmd.Run()
			stream.close()
			out := strings.TrimSpace(capTerminalOutput(cleanOutput(stream.bytes())))
			if errors.Is(tctx.Err(), context.DeadlineExceeded) {
				// 超时与退出码同权：作为正常结果返回（已产出输出 + 标记），
				// 模型据此改用 term_* 或调大 timeout_s 重跑，不误判命令失败
				return tailLines(out, in.Tail) + fmt.Sprintf("\n[超时 %s 后终止：命令未跑完。terminal 只用于几秒内出结果的命令；会跑较久的（下载/构建/dev server/容器）改用 term_action 的 run 动作——不阻塞、能看进度、可取最终结果]", timeout), nil
			}
			if ctx.Err() != nil {
				// 用户手动停止/打断本轮：进程被杀留下的退出码不是命令的结果，
				// 不能写成 [exit code 1] 让模型误判失败并重试
				return tailLines(out, in.Tail) + "\n[本轮已被用户手动停止（或打断），命令在执行中被中断，结果不完整——不是命令执行失败，无需重试]", nil
			}
			if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
				// ErrWaitDelay = 进程已退出、只是 I/O 没收口（后台子进程占着管道）：
				// 输出与退出码都有效，不算失败
				if code := exitCodeOf(err); code >= 0 {
					return tailLines(out, in.Tail) + fmt.Sprintf("\n[exit code %d]", code), nil
				}
				return tailLines(out, in.Tail), fmt.Errorf("run: %w", err)
			}
			return tailLines(out, in.Tail) + fmt.Sprintf("\n[exit code %d]", cmd.ProcessState.ExitCode()), nil
		})
}

/* exitCodeOf 取执行失败结果里的退出码（非退出类错误返回 -1）。 */
func exitCodeOf(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

/* tailLines 取输出末尾 n 行（n<=0 原样返回）；截掉前面部分时标出省略行数。 */
func tailLines(out string, n int) string {
	if n <= 0 {
		return out
	}
	lines := strings.Split(out, "\n")
	if len(lines) <= n {
		return out
	}
	return fmt.Sprintf("…（前面 %d 行已省略）\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

var (
	/* ansiRe：ESC 开头的转义序列（颜色、光标、清屏、字符集等） */
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()#][0-9A-Za-z]|\x1b[@-Z\\-_]`)
	/* bareCSIRe：采集层丢了 ESC 的裸序列（[33m、[0m、[2J、[?25l）。必须以数字
	   起头、以字母结尾，正文里的方括号（[main abc]、[2024-01-01]）不会误伤 */
	bareCSIRe = regexp.MustCompile(`\[\??[0-9][0-9;]*[A-Za-z~]`)
)

/* stripANSI 剥掉 ANSI 转义序列（含丢了 ESC 的裸 [33m 形式）。 */
func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b") && !strings.Contains(s, "[") {
		return s
	}
	s = ansiRe.ReplaceAllString(s, "")
	s = bareCSIRe.ReplaceAllString(s, "")
	return s
}

/*
mergeCR 合并 \r 进度覆盖：同一物理行里 \r 之前的内容被后面覆写，只留最后
一段。行尾的 \r（CRLF 换行）直接去掉，不算覆盖。终端里人看到的是一行
"progress 99%"，进上下文不应是几十次拼接。
*/
func mergeCR(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if k := strings.LastIndex(line, "\r"); k >= 0 {
			line = line[k+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

/* cleanOutput 是 terminal 输出进上下文前的清理：剥 ANSI → 合并 \r。 */
func cleanOutput(b []byte) string {
	return mergeCR(stripANSI(decodeOutput(b)))
}

/* clampTimeoutS 归一总超时：0/负 = 默认 10 分钟，上限 1 小时。 */
func clampTimeoutS(s int) time.Duration {
	if s <= 0 {
		s = terminalDefaultTimeoutS
	}
	if s > terminalMaxTimeoutS {
		s = terminalMaxTimeoutS
	}
	return time.Duration(s) * time.Second
}

/*
streamWriter 接管 terminal 的 stdout/stderr：全量字节留给最终结果，同时
每 termLiveInterval 把新增文本作为 tool.output 发给宿主（长构建不再像
卡死）。stdout/stderr 由不同 goroutine 写，加锁；截断在多字节字符中间
的尾部留在 pending 等下一批，避免实时区闪出乱码。
*/
type streamWriter struct {
	ctx     context.Context
	mu      sync.Mutex
	all     bytes.Buffer
	pending []byte
	done    chan struct{}
}

func newStreamWriter(ctx context.Context) *streamWriter {
	w := &streamWriter{ctx: ctx, done: make(chan struct{})}
	go w.tick()
	return w
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.all.Write(p)
	w.pending = append(w.pending, p...)
	return len(p), nil
}

/* tick 定时冲刷 pending：没有换行的进度条/慢输出也能持续可见。 */
func (w *streamWriter) tick() {
	t := time.NewTicker(termLiveInterval)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-t.C:
			w.mu.Lock()
			w.flushLocked()
			w.mu.Unlock()
		}
	}
}

func (w *streamWriter) flushLocked() {
	if len(w.pending) == 0 {
		return
	}
	prefix, rest := splitCompleteUTF8(w.pending)
	if len(prefix) == 0 {
		return
	}
	w.pending = append([]byte(nil), rest...)
	text := mergeCR(stripANSI(decodeOutput(prefix)))
	if strings.TrimSpace(text) == "" {
		return
	}
	inv := types.ToolInvocationFromContext(w.ctx)
	if inv == nil || inv.Call == nil {
		return // 无宿主事件出口（直接 Invoke/测试）：只留全量结果
	}
	types.EmitEvent(w.ctx, EventToolOutput, ToolOutputData{CallID: inv.Call.ID, Name: "terminal", Text: text})
}

/* splitCompleteUTF8 切出完整 UTF-8 前缀；尾部若停在多字节字符中间则留下。 */
func splitCompleteUTF8(b []byte) ([]byte, []byte) {
	if utf8.Valid(b) {
		return b, nil
	}
	for i := 1; i <= 3 && i < len(b); i++ {
		if utf8.Valid(b[:len(b)-i]) {
			return b[:len(b)-i], b[len(b)-i:]
		}
	}
	return b, nil
}

/* close 停止定时器并冲刷残余。 */
func (w *streamWriter) close() {
	close(w.done)
	w.mu.Lock()
	w.flushLocked()
	w.mu.Unlock()
}

func (w *streamWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.all.Bytes()...)
}

/*
	decodeOutput 把命令输出归一为 UTF-8：Windows 控制台程序可能按 OEM

代码页（简中 GBK）输出，非 UTF-8 字节按 GB18030（GBK 超集）解码，
失败再剥离无效字节（原文输出不可强求）。chcp 65001 重定向会带 BOM，一并剥掉。

逐行独立判定：命令输出常是多个程序拼接（UTF-8 为主，个别老程序吐 GBK），
按整段判定时一个坏字节就会把整段中文重解成乱码。
*/
func decodeOutput(b []byte) string {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(b) {
		return string(b)
	}
	return decodeLines(b)
}

/*
decodeLines 逐行判定解码：命令输出常是多个程序拼接（UTF-8 为主，个别老程序
吐 GBK）。某一行不是合法 UTF-8 才按 GB18030 解这一行，解不出就只剔该行的
无效字节——按整段判定时，一个坏字节就会把整段中文重解成乱码。
*/
func decodeLines(b []byte) string {
	lines := strings.Split(string(b), "\n")
	for i, line := range lines {
		if utf8.ValidString(line) {
			continue
		}
		if out, err := simplifiedchinese.GB18030.NewDecoder().Bytes([]byte(line)); err == nil && utf8.Valid(out) {
			lines[i] = string(out)
			continue
		}
		lines[i] = strings.ToValidUTF8(line, "")
	}
	return strings.Join(lines, "\n")
}

/* terminalDesc 按当前系统给模型提示对应 shell 语法；GOOS 进程内恒定。 */
func terminalDesc() string {
	if runtime.GOOS == "windows" {
		return "执行一条很快出结果的命令（当前系统 Windows，cmd 语法：dir、type、findstr、&、&&、|）。" +
			"只用于几秒内返回的一次性命令：查状态、读版本、小脚本。" +
			"**会跑较久的一律不要用它**（下载、安装依赖、构建、测试套件、dev server、容器）——同步等待期间看不到进度、被终止只剩尾部输出；这类用 term_action 的 run 动作。" +
			"默认 60 秒超时（timeout_s 上限 300 秒），超时终止并带回已产出输出。" +
			"末行恒带 [exit code N]（成功为 0）；输出很长用 tail 只取末尾 N 行"
	}
	return "执行一条很快出结果的命令（当前系统 " + runtime.GOOS + "，POSIX sh 语法：ls、cat、grep、管道与 &&）。" +
		"只用于几秒内返回的一次性命令：查状态、读版本、小脚本。" +
		"**会跑较久的一律不要用它**（下载、安装依赖、构建、测试套件、dev server、容器）——同步等待期间看不到进度、被终止只剩尾部输出；这类用 term_action 的 run 动作。" +
		"默认 60 秒超时（timeout_s 上限 300 秒），超时终止并带回已产出输出。" +
		"末行恒带 [exit code N]（成功为 0）；输出很长用 tail 只取末尾 N 行"
}

/*
	capTerminalOutput 同步命令的输出封顶：超过 头+尾 保留量时，中间折叠成一行

省略说明（保留首尾——开头的报错与结尾的结果都要在）。
*/
func capTerminalOutput(s string) string {
	if len(s) <= termOutHead+termOutTail {
		return s
	}
	head, tail := s[:termOutHead], s[len(s)-termOutTail:]
	return head + "\n…（中间省略 " + strconv.Itoa(len(s)-termOutHead-termOutTail) + " 字节；输出这么长说明该用共享终端或 tail/重定向）…\n" + tail
}
