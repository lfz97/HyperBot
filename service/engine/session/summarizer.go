package session

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"embed"
	"fmt"
	"regexp"
	"strings"
	"sync"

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

	return summary.NewSummarizer(
		newSummarizerModel(m),
		summarizerOptions(sink, thresholdPercent)...,
	)
}

func newSummarizerModel(m config.Model) model.Model {
	mdl, err := models.New(m)
	if err != nil {
		return nil
	}
	return mdl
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
