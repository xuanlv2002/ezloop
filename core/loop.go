package core

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xuanlv2002/ezloop/event"
	"github.com/xuanlv2002/ezloop/hook"
	"github.com/xuanlv2002/ezloop/provider"
	"github.com/xuanlv2002/ezloop/types"
	"github.com/xuanlv2002/ezloop/warp"
)

/*
Run 驱动整个 loop：model ↔ tool 循环，直到模型不再发起 tool call、

达到 MaxIterations、hook 置 Stop 或出错。EndHook 无论成败都会执行。
消息序列构造顺序：system 提示词 → WithHistory 历史 → 本次 input →
startHook 组装（工具注册、skill 等动态注入）→ GuideHook 声明统一追加。
*/
func (a *Agent) Run(ctx context.Context, input string, runOpts ...RunOption) (state *types.LoopState, err error) {
	// 把自身注入 ctx：hook 经 AgentFromContext 取回引擎能力（如 task 的 Fork）。
	ctx = context.WithValue(ctx, agentCtxKey{}, a)

	state = &types.LoopState{
		Input:         input,
		Tools:         types.NewToolRegistry(),
		MaxIterations: a.params.MaxIterations,
		Metadata:      make(map[string]any),
		StartedAt:     time.Now(),
		Emitter:       a.onEvent,
	}
	// per-Run 事件出口与 warp 组装：模型/工具两条链注入同一 Emitter，
	// warp 实例 per-Run 独立（状态不跨 Run 共享）。
	em := event.Emitter(func(typ event.EventType, data any) {
		a.emit(state, typ, data)
	})
	// 先挂 tool warp，再注册静态工具，保证两者都会被包装。
	if len(a.toolWarps) > 0 {
		state.Tools.SetWarp(func(t types.Tool) types.Tool {
			return warp.Tool(em, t, a.toolWarps...)
		})
	}
	for _, t := range a.tools {
		state.Tools.Register(t)
	}
	if a.systemPrompt != "" {
		state.Messages = append([]types.Message{{
			Role:    types.RoleSystem,
			Content: a.systemPrompt,
		}}, state.Messages...)
	}
	for _, opt := range runOpts {
		opt(state)
	}
	a.emit(state, event.EventLoopStart, input)

	model := a.provider
	if len(a.modelWarps) > 0 {
		model = warp.Model(em, a.provider, a.modelWarps...)
	}
	// 流式降级警告：Warp 链可能擦除 Stream 能力（包装者只实现了 Invoke），
	// 显式发事件而非静默变更行为。
	if a.streaming {
		if _, ok := model.(provider.StreamProvider); !ok {
			a.emit(state, event.EventStreamFallback,
				"streaming requested but provider does not implement StreamProvider; falling back to Invoke")
		}
	}

	// 捕获 panic，保证 EndHook 执行。
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ezloop: panic: %v", r)
			if ctx.Err() != nil {
				state.StopReason = types.StopCancelled
			} else {
				state.StopReason = types.StopError
				state.LastError = err
				// 发送错误事件，便于外部日志记录。
				a.emit(state, event.EventError, err)
			}
		}

		// 运行结束，执行 EndHook。用脱离取消的 ctx：
		// 收尾清理（关连接、写快照）不应随请求取消而失败。
		if endErr := a.runEndHooks(context.WithoutCancel(ctx), state); endErr != nil && err == nil {
			err = endErr
		}
		state.EndedAt = time.Now()
		a.emit(state, event.EventLoopEnd, state.StopReason)
	}()

	state.AppendMessage(types.Message{Role: types.RoleUser, Content: input, Images: state.InputImages})

	for _, h := range a.startHooks {
		if err = a.runHook(h, "OnStart", func() error { return h.OnStart(ctx, state) }); err != nil {
			return state, a.fail(ctx, state, err)
		}
	}
	a.appendGuides(state)

	for state.Iteration < state.MaxIterations && !state.Stop {
		if ctx.Err() != nil {
			state.StopReason = types.StopCancelled
			return state, ctx.Err()
		}
		state.Iteration++

		for _, h := range a.modelStartHooks {
			if err = a.runHook(h, "OnModelStart", func() error { return h.OnModelStart(ctx, state) }); err != nil {
				return state, a.fail(ctx, state, err)
			}
		}
		if state.Stop {
			break
		}

		resp, err := a.callModel(ctx, model, state)
		if err != nil {
			return state, a.fail(ctx, state, err)
		}
		state.LastResponse = resp
		state.Usage.Add(resp.Usage)

		state.AppendMessage(types.Message{
			Role:               types.RoleAssistant,
			Content:            resp.Content,
			ToolCalls:          resp.ToolCalls,
			Reasoning:          resp.Reasoning,
			ReasoningSignature: resp.ReasoningSignature,
		})
		a.emit(state, event.EventModelEnd, resp)

		for _, h := range a.modelEndHooks {
			if err = a.runHook(h, "OnModelEnd", func() error { return h.OnModelEnd(ctx, state) }); err != nil {
				return state, a.fail(ctx, state, err)
			}
		}
		if state.Stop {
			break
		}

		if len(resp.ToolCalls) == 0 {
			state.StopReason = types.StopCompleted
			break
		}
		state.PendingToolCalls = resp.ToolCalls

		if err = a.execToolCalls(ctx, state); err != nil {
			return state, a.fail(ctx, state, err)
		}
		if state.Stop {
			break
		}
		for _, h := range a.loopHooks {
			if err = a.runHook(h, "OnLoop", func() error { return h.OnLoop(ctx, state) }); err != nil {
				return state, a.fail(ctx, state, err)
			}
		}
		a.emit(state, event.EventIterationEnd, state.Iteration)
	}

	if state.StopReason == "" {
		if state.Stop {
			state.StopReason = types.StopAborted
		} else {
			state.StopReason = types.StopMaxIteration
		}
	}
	// 迭代上限软收尾：不硬截断——注入收尾提醒再调一次模型（不带工具），
	// 让它基于已做的一切给用户一个总结性答复。StopReason 保持不变。
	if state.StopReason == types.StopMaxIteration && ctx.Err() == nil {
		if err := a.finalWrap(ctx, model, state); err != nil {
			return state, a.fail(ctx, state, err)
		}
	}
	return state, nil
}

/*
appendGuides 组装期收集 GuideHook 声明的静态附录：按注册序拼到 system

尾部；system 缺席且有附录时创建（guide 依附 system——无 system 的组装
里 filetools 的 OS 提示同样成立）。幂等是结构性的：每次 Run 的 system
刚被 WithSystemPrompt 或 startHook 重建，追加恰发生一次；fork 的 seed
已含附录且 guideHooks 已置空，不会重复。
*/
func (a *Agent) appendGuides(state *types.LoopState) {
	parts := make([]string, 0, len(a.guideHooks))
	for _, h := range a.guideHooks {
		if s := h.Guide(); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return
	}
	joined := strings.Join(parts, "\n\n")
	if len(state.Messages) > 0 && state.Messages[0].Role == types.RoleSystem {
		state.Messages[0].Content += "\n\n" + joined
		return
	}
	state.Messages = append([]types.Message{{
		Role:    types.RoleSystem,
		Content: joined,
	}}, state.Messages...)
}

/*
EventFinalWrap 是软收尾开始事件（Data 为 MaxIterations）——消费方据此
在 UI 上标明"正在总结收尾"（否则与普通模型调用无区别，看不出轮即将结束）。
*/
const EventFinalWrap = event.EventType("final_wrap")

/*
finalWrap 迭代上限到达后的收尾调用：追加一条 user 提醒（工具到此为止、
直接输出最终总结），随后发一次不带工具的模型请求，答复入史。失败按模型
调用失败处理（软收尾是尽力而为，但静默丢弃收尾会让轮以半截状态落盘）。
*/
func (a *Agent) finalWrap(ctx context.Context, model provider.ModelProvider, state *types.LoopState) error {
	a.emit(state, EventFinalWrap, state.MaxIterations)
	state.AppendMessage(types.Message{Role: types.RoleUser, Content: wrapNotice(state.MaxIterations)})
	resp, err := a.callModelNoTools(ctx, model, state)
	if err != nil {
		return err
	}
	state.Usage.Add(resp.Usage)
	state.AppendMessage(types.Message{
		Role:               types.RoleAssistant,
		Content:            resp.Content,
		Reasoning:          resp.Reasoning,
		ReasoningSignature: resp.ReasoningSignature,
	})
	a.emit(state, event.EventModelEnd, resp)
	return nil
}

/* wrapNotice 渲染收尾提醒（role=user 的系统记录，随轮落盘）。 */
func wrapNotice(maxIter int) string {
	return "（系统提醒：本轮已达到最大迭代次数 " + strconv.Itoa(maxIter) +
		"，工具调用到此为止。请基于以上全部过程，直接输出给用户的最终总结答复——" +
		"说明已完成什么、还剩什么未完成，不要再请求任何工具。）"
}

/*
callModelNoTools 与 callModel 同构但请求不带工具：收尾调用专用的强制收敛——
模型没有任何工具可调，只能输出文本结束。
*/
func (a *Agent) callModelNoTools(ctx context.Context, model provider.ModelProvider, state *types.LoopState) (*types.ModelResponse, error) {
	req := &types.ModelRequest{Messages: state.Messages}
	a.emit(state, event.EventModelStart, nil)
	if a.streaming {
		if sp, ok := model.(provider.StreamProvider); ok {
			var partial types.ModelResponse
			resp, err := sp.Stream(ctx, req, func(c types.ModelChunk) error {
				if c.ReasoningDelta != "" {
					partial.Reasoning += c.ReasoningDelta
					a.emit(state, event.EventReasoningChunk, c.ReasoningDelta)
				}
				if c.ContentDelta != "" {
					partial.Content += c.ContentDelta
					a.emit(state, event.EventModelChunk, c.ContentDelta)
				}
				return nil
			})
			if err != nil && ctx.Err() != nil &&
				(partial.Content != "" || partial.Reasoning != "") {
				state.AppendMessage(types.Message{
					Role:      types.RoleAssistant,
					Content:   partial.Content,
					Reasoning: partial.Reasoning,
				})
			}
			return resp, err
		}
	}
	return model.Invoke(ctx, req)
}

/*
execToolCalls 执行本轮全部工具调用：每个调用是独立单元——toolStart

判定 → warp 壳内执行 → toolEnd 后处理，整链跟随调用并发（SerialTools 时
串行）；tool_start/tool_end 事件随调用即时发出（到达顺序不保证，消费方以
CallID 关联）；全部完成后按原始顺序汇总写入消息历史。

不变量：无论本轮以何种方式结束（完成/Skip/Abort/hook 报错/取消），每个
已写入历史的 tool_call 都有对应的 tool 结果消息——发给模型的消息序列永远
协议完整，持久化恢复无需理解断点。任一 Abort/hook 报错联动取消其余调用，
未完成的按占位结果补全。
*/
func (a *Agent) execToolCalls(ctx context.Context, state *types.LoopState) error {
	calls := state.PendingToolCalls
	results := make([]*types.ToolResult, len(calls))

	var (
		mu      sync.Mutex
		hookErr error
		aborted bool
	)
	callCtx, cancelCalls := context.WithCancel(ctx)
	defer cancelCalls()

	process := func(i int) {
		call := &calls[i]
		result := &types.ToolResult{CallID: call.ID, Name: call.Name}
		// 事件随调用即时发出（并发、到达顺序不保证）——
		// 消费方以 CallID 关联调用，顺序不是可靠性的来源。
		a.emit(state, event.EventToolStart, call)

		// 记录终止原因并联动取消其余调用；已有原因时后续错误多为联动取消，忽略。
		fail := func(err error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case aborted || hookErr != nil:
			case ctx.Err() != nil:
				hookErr = err // 外部取消
			default:
				hookErr = err
				cancelCalls()
			}
		}

		// 判定：toolStart hooks（单调用内串行，Skip 保留首个结果文案并短路：
		// 后续 hook 不再评估——approve 拒绝必须拦下 task 等"OnToolStart
		// 内执行工作"的 hook，否则拒绝形同虚设）。
		proceed := true
	hooks:
		for _, h := range a.toolStartHooks {
			action, err := a.runToolStartHook(h, callCtx, state, call)
			if err != nil {
				fail(err)
				return
			}
			switch action.Kind {
			case hook.KindSkip:
				proceed = false
				if result.Content == "" {
					result.Content = action.Result
				}
				break hooks
			case hook.KindAbort:
				mu.Lock()
				aborted = true
				mu.Unlock()
				cancelCalls()
				return
			}
		}

		// 执行：warp 壳内 Invoke（工具错误不终止 loop，回传模型自纠）。
		if proceed {
			func() {
				defer func() {
					if r := recover(); r != nil {
						result.Err = fmt.Errorf("tool %q panicked: %v", call.Name, r)
					}
				}()
				tool, err := state.Tools.Lookup(call.Name)
				if err != nil {
					result.Err = err
					return
				}
				// 调用信息与事件出口进 ctx：工具可发带 CallID 的流式观察事件。
				inv := &types.ToolInvocation{
					Call: call,
					Emit: func(typ event.EventType, data any) { a.emit(state, typ, data) },
				}
				content, err := tool.Invoke(types.WithToolInvocation(callCtx, inv), call.Args)
				if err != nil {
					result.Err = err
					return
				}
				result.Content = content
			}()
		} else if result.Content == "" {
			result.Content = "skipped by tool-start hook: " + call.Name
		}

		// 后处理：toolEnd hooks（与调用绑定、随调用并发，可改写 result）。
		// hook 报错终止 loop，但结果仍按真实内容入史——工具副作用已发生，
		// "not executed" 会误导模型重复执行；tool_end 事件同步补发保持成对。
		finish := func() {
			a.emit(state, event.EventToolEnd, result)
			results[i] = result
		}
		for _, h := range a.toolEndHooks {
			if herr := a.runHook(h, "OnToolEnd", func() error { return h.OnToolEnd(callCtx, state, result) }); herr != nil {
				finish()
				fail(herr)
				return
			}
		}
		finish()
	}

	if a.params.SerialTools {
		for i := range calls {
			process(i)
			if hookErr != nil || aborted {
				break
			}
		}
	} else {
		var wg sync.WaitGroup
		for i := range calls {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				process(i)
			}(i)
		}
		wg.Wait()
	}

	// 汇总：严格按调用顺序写消息（消息历史的确定性在此兑现；
	// 已完成调用的事件已随调用即时发出，未完成的在此补发，保持事件成对）。
	for i := range calls {
		if results[i] == nil { // abort / hook 报错后未完成的调用
			results[i] = &types.ToolResult{
				CallID:  calls[i].ID,
				Name:    calls[i].Name,
				Content: "not executed: " + calls[i].Name,
			}
			a.emit(state, event.EventToolEnd, results[i])
		}
		result := results[i]
		errText := ""
		if result.Err != nil {
			errText = result.Err.Error()
		}
		state.AppendMessage(types.Message{
			Role:       types.RoleTool,
			ToolCallID: calls[i].ID,
			Content:    result.Content,
			Err:        errText,
		})
	}
	if aborted {
		state.Stop = true
		state.StopReason = types.StopAborted
	}
	return hookErr
}

/*
	callModel 发起一次模型调用：流式时 chunk 经事件实时透出（正文与思考分路）。

取消抢救：ctx 打断流式时，provider 不会返回部分响应——已流到消费方的
半截内容若不入史，用户"看过模型说过的话"下轮却消失。回调侧累积正文
与思考，取消时以 assistant 消息补入历史（残缺的工具调用参数不可执行、
协议要求 tool_calls 与结果成对，一律丢弃）。
*/
func (a *Agent) callModel(ctx context.Context, model provider.ModelProvider, state *types.LoopState) (*types.ModelResponse, error) {
	req := &types.ModelRequest{Messages: state.Messages, Tools: state.Tools.List()}
	a.emit(state, event.EventModelStart, nil)

	if a.streaming {
		if sp, ok := model.(provider.StreamProvider); ok {
			var partial types.ModelResponse
			resp, err := sp.Stream(ctx, req, func(c types.ModelChunk) error {
				if c.ReasoningDelta != "" {
					partial.Reasoning += c.ReasoningDelta
					a.emit(state, event.EventReasoningChunk, c.ReasoningDelta)
				}
				if c.ContentDelta != "" {
					partial.Content += c.ContentDelta
					a.emit(state, event.EventModelChunk, c.ContentDelta)
				}
				for _, d := range c.ToolCalls {
					a.emit(state, event.EventToolChunk, d)
				}
				return nil
			})
			if err != nil && ctx.Err() != nil &&
				(partial.Content != "" || partial.Reasoning != "") {
				state.AppendMessage(types.Message{
					Role:      types.RoleAssistant,
					Content:   partial.Content,
					Reasoning: partial.Reasoning,
				})
			}
			return resp, err
		}
	}
	return model.Invoke(ctx, req)
}

/* runEndHooks 依次执行 EndHook，错误经事件透出后终止。 */
func (a *Agent) runEndHooks(ctx context.Context, state *types.LoopState) error {
	for _, h := range a.endHooks {
		if err := a.runHook(h, "OnEnd", func() error { return h.OnEnd(ctx, state) }); err != nil {
			a.emit(state, event.EventError, err)
			return err
		}
	}
	return nil
}

/*
runHook 是引擎对每次 hook 调用的标准包裹：panic 恢复为 error，

error 附带 hook 名——单个扩展的崩溃不会炸掉 loop。
*/
func (a *Agent) runHook(h hook.Hook, phase string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("hook %q panicked in %s: %v", h.Name(), phase, r)
		}
	}()
	if err := fn(); err != nil {
		return fmt.Errorf("hook %q: %w", h.Name(), err)
	}
	return nil
}

/* runToolStartHook 与 runHook 同款包裹，额外保证 panic 时不吞掉 Action（返回 Proceed 走常规错误路径）。 */
func (a *Agent) runToolStartHook(h hook.ToolStartHook, ctx context.Context, state *types.LoopState, call *types.ToolCall) (action hook.Action, err error) {
	defer func() {
		if r := recover(); r != nil {
			action, err = hook.Proceed, fmt.Errorf("hook %q panicked in OnToolStart: %v", h.Name(), r)
		}
	}()
	action, err = h.OnToolStart(ctx, state, call)
	if err != nil {
		err = fmt.Errorf("hook %q: %w", h.Name(), err)
	}
	return action, err
}

/*
fail 是所有错误路径的统一出口：取消/超时归类 cancelled（不发错误事件），

其余归类 error。hook 因 ctx 取消而报错同样走这里，归类保持一致。
*/
func (a *Agent) fail(ctx context.Context, state *types.LoopState, err error) error {
	state.Stop = true
	if ctx.Err() != nil {
		state.StopReason = types.StopCancelled
		return err
	}
	state.StopReason = types.StopError
	state.LastError = err
	a.emit(state, event.EventError, err)
	return err
}

/* emit 发送引擎事件，结构性带上 state.ForkID（fork 子循环事件归属）。 */
func (a *Agent) emit(state *types.LoopState, typ event.EventType, data any) {
	if a.onEvent == nil {
		return
	}
	a.onEvent(event.Event{
		Type:      typ,
		Timestamp: time.Now(),
		Iteration: state.Iteration,
		ForkID:    state.ForkID,
		Data:      data,
	})
}
