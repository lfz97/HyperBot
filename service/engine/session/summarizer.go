package session

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"context"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

//go:embed prompt/*
var promptFiles embed.FS

var reThink = regexp.MustCompile(`<think>[\s\S]*?<\/think>`)

var tokenCounterOnce sync.Once

const (
	// CheckTokenThresholdPercent 自动摘要触发水位，配合 0.75 pre-LLM 同步压缩护栏在长任务中持续滚动压缩。
	CheckTokenThresholdPercent float64 = 0.70
	maxSummaryWords            int     = 5000
)

// mustReadPrompt 读取编译期嵌入的提示词，路径缺失属于构建错误直接 panic。
func mustReadPrompt(name string) string {
	b, err := promptFiles.ReadFile(name)
	if err != nil {
		panic(fmt.Sprintf("read embedded summarizer prompt %s: %v", name, err))
	}
	return string(b)
}

// summarySink 接收生成的摘要文本，解耦 session 与 TUI。
type summarySink interface {
	AppendSummary(text string)
}

func NewSummarizer(m config.Model, sink summarySink) summary.SessionSummarizer {
	return NewSummarizerWithThreshold(m, sink, CheckTokenThresholdPercent)
}

// NewSummarizerWithThreshold 使用指定上下文阈值百分比创建会话摘要器。
func NewSummarizerWithThreshold(m config.Model, sink summarySink, thresholdPercent float64) summary.SessionSummarizer {
	// summary.SetTokenCounter 写包级全局变量，用 sync.Once 避免多 Agent 并发动态解析产生数据竞争
	tokenCounterOnce.Do(func() {
		counter, _ := tiktoken.New(m.Model)
		summary.SetTokenCounter(counter)
	})

	mdl := newSummarizerModel(m)
	if shouldWrapSummaryEffortFallback(m, mdl) {
		mdl = &summaryEffortFallbackModel{inner: mdl}
	}
	return summary.NewSummarizer(
		mdl,
		summarizerOptions(sink, thresholdPercent)...,
	)
}

func shouldWrapSummaryEffortFallback(m config.Model, mdl model.Model) bool {
	return mdl != nil && strings.EqualFold(strings.TrimSpace(m.APIType), config.APITypeOpenAI)
}

func newSummarizerModel(m config.Model) model.Model {
	mdl, err := models.New(m)
	if err != nil {
		return nil
	}
	return mdl
}

// summaryEffortFallbackModel 默认为 OpenAI 摘要请求注入 reasoning_effort="none" 以关闭冗余思考；
// 若后端不支持该参数并报错，则自动记忆并在本次及后续请求中回退为不携带 reasoning_effort。
type summaryEffortFallbackModel struct {
	inner       model.Model
	disableNone atomic.Bool
}

func (m *summaryEffortFallbackModel) Info() model.Info {
	if m == nil || m.inner == nil {
		return model.Info{}
	}
	return m.inner.Info()
}

// InputTokenBudget 透传底层模型的可选输入预算接口，保持摘要输入裁切与主模型一致。
func (m *summaryEffortFallbackModel) InputTokenBudget(ctx context.Context, req *model.Request) int {
	if m == nil || m.inner == nil {
		return 0
	}
	type inputTokenBudgeter interface {
		InputTokenBudget(context.Context, *model.Request) int
	}
	if budgeter, ok := m.inner.(inputTokenBudgeter); ok {
		return budgeter.InputTokenBudget(ctx, req)
	}
	return 0
}

func (m *summaryEffortFallbackModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	if m == nil || m.inner == nil {
		return nil, errors.New("summarizer model is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.disableNone.Load() || req == nil || req.GenerationConfig.ReasoningEffort != nil {
		return m.inner.GenerateContent(ctx, req)
	}

	cloned := *req
	none := "none"
	cloned.GenerationConfig.ReasoningEffort = &none

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	ch, err := m.inner.GenerateContent(attemptCtx, &cloned)
	if err != nil {
		cancelAttempt()
		if ctx.Err() == nil && isReasoningEffortUnsupportedErr(err.Error()) {
			m.disableAndLogOnce(ctx, err.Error())
			return m.inner.GenerateContent(ctx, req)
		}
		return nil, err
	}
	if ch == nil {
		cancelAttempt()
		return nil, nil
	}

	out := make(chan *model.Response, max(cap(ch), 1))
	go m.forwardWithFallback(ctx, cancelAttempt, req, ch, out)
	return out, nil
}

func (m *summaryEffortFallbackModel) forwardWithFallback(
	ctx context.Context,
	cancelAttempt context.CancelFunc,
	origReq *model.Request,
	in <-chan *model.Response,
	out chan<- *model.Response,
) {
	defer close(out)
	defer cancelAttempt()

	var buffered []*model.Response
	seenContent := false
	shouldRetry := false

readLoop:
	for {
		select {
		case <-ctx.Done():
			return
		case resp, ok := <-in:
			if !ok {
				break readLoop
			}
			if resp == nil {
				if seenContent && !sendResponse(ctx, out, nil) {
					return
				}
				continue
			}
			if seenContent {
				if !sendResponse(ctx, out, resp) {
					return
				}
				continue
			}
			if resp.Error != nil {
				errMsg := formatResponseErrorText(resp.Error)
				if ctx.Err() == nil && isReasoningEffortUnsupportedErr(errMsg) {
					shouldRetry = true
					m.disableAndLogOnce(ctx, errMsg)
					break readLoop
				}
				if !flushResponses(ctx, out, buffered) || !sendResponse(ctx, out, resp) {
					return
				}
				buffered = nil
				seenContent = true
				continue
			}
			if resp.IsValidContent() || resp.Done {
				seenContent = true
				if !flushResponses(ctx, out, buffered) || !sendResponse(ctx, out, resp) {
					return
				}
				buffered = nil
				continue
			}
			buffered = append(buffered, resp)
		}
	}

	if !shouldRetry {
		flushResponses(ctx, out, buffered)
		return
	}

	// 先取消首轮请求，避免已忽略的流在后台继续阻塞发送。
	cancelAttempt()
	retryCh, err := m.inner.GenerateContent(ctx, origReq)
	if err != nil {
		sendResponse(ctx, out, &model.Response{
			Error: model.ResponseErrorFromError(err, model.ErrorTypeAPIError),
			Done:  true,
		})
		return
	}
	if retryCh == nil {
		return
	}
	forwardResponses(ctx, out, retryCh)
}

func (m *summaryEffortFallbackModel) disableAndLogOnce(ctx context.Context, reason string) {
	if !m.disableNone.Swap(true) {
		log.WarnfContext(
			ctx,
			"[SUMMARY] model=%q rejected reasoning_effort=none (%s); falling back to omitted reasoning_effort",
			m.Info().Name,
			reason,
		)
	}
}

func isReasoningEffortUnsupportedErr(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "reasoning_effort") {
		return true
	}
	if strings.Contains(lower, "none") {
		for _, marker := range []string{"invalid", "unsupported", "not supported", "bad request", "400"} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func formatResponseErrorText(e *model.ResponseError) string {
	if e == nil {
		return ""
	}
	var parts []string
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.Type != "" {
		parts = append(parts, e.Type)
	}
	if e.Param != nil && *e.Param != "" {
		parts = append(parts, *e.Param)
	}
	if e.Code != nil && *e.Code != "" {
		parts = append(parts, *e.Code)
	}
	return strings.Join(parts, " ")
}

func sendResponse(ctx context.Context, out chan<- *model.Response, resp *model.Response) bool {
	select {
	case out <- resp:
		return true
	case <-ctx.Done():
		return false
	}
}

func flushResponses(ctx context.Context, out chan<- *model.Response, resps []*model.Response) bool {
	for _, r := range resps {
		if !sendResponse(ctx, out, r) {
			return false
		}
	}
	return true
}

func forwardResponses(ctx context.Context, out chan<- *model.Response, in <-chan *model.Response) {
	for {
		select {
		case <-ctx.Done():
			return
		case resp, ok := <-in:
			if !ok {
				return
			}
			if !sendResponse(ctx, out, resp) {
				return
			}
		}
	}
}

func summarizerOptions(sink summarySink, thresholdPercent float64) []summary.Option {
	opts := []summary.Option{
		// 勿与其他 threshold 选项混用：框架 checks 为 AND 短路求值，叠加会导致触发条件过严
		summary.WithContextThreshold(
			summary.WithContextThresholdRatio(thresholdPercent),
		),
		summary.WithMaxSummaryWords(maxSummaryWords), // 单位为词（非 token）
		summary.WithSystemPrompt(mustReadPrompt("prompt/system.md")),
		summary.WithPrompt(mustReadPrompt("prompt/user.md")),
		summary.WithToolResultFormatter(func(msg model.Message) string {
			content := strings.TrimSpace(msg.Content)
			runes := []rune(content)
			if len(runes) > 1000 {
				head := string(runes[:500])
				tail := string(runes[len(runes)-500:])
				content = head + "\n...[output truncated]...\n" + tail
			}
			return fmt.Sprintf("[%s returned: %s]", msg.ToolName, content)
		}),
	}
	if sink != nil {
		opts = append(opts, summary.WithPostSummaryHook(func(s *summary.PostSummaryHookContext) error {
			sink.AppendSummary(reThink.ReplaceAllString(s.Summary, ""))
			return nil
		}))
	}
	return opts
}
