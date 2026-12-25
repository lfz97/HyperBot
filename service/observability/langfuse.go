package observability

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	alog "trpc.group/trpc-go/trpc-agent-go/log"
	lf "trpc.group/trpc-go/trpc-agent-go/telemetry/langfuse"
)

// shutdownTimeout 限制退出时同步 flush 的等待上限，避免 Langfuse 不可达阻塞退出。
const shutdownTimeout = 5 * time.Second

type langfuse struct {
	publicKey string
	secretKey string
	host      string
	insecure  bool
	clean     func(context.Context) error
}

// Start 启动 Langfuse 导出（yaml 优先、env 兜底）；每进程仅可调用一次，重复调用会双份导出 span。
func (l *langfuse) Start() error {
	// 重定向 OTel 内部错误到框架日志，防止其默认直写 stderr 撕碎 TUI
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		alog.Default.Warnf("langfuse telemetry: %v", err)
	}))

	opts := []lf.Option{}
	if l.host != "" {
		opts = append(opts, lf.WithHost(l.host))
	}
	if l.publicKey != "" {
		opts = append(opts, lf.WithPublicKey(l.publicKey))
	}
	if l.secretKey != "" {
		opts = append(opts, lf.WithSecretKey(l.secretKey))
	}
	if l.insecure {
		opts = append(opts, lf.WithInsecure())
	}
	clean, err := lf.Start(context.Background(), opts...)
	if err != nil {
		return err
	}
	l.clean = clean
	return nil
}

// Stop 同步 flush 尾批 span 并关闭导出（须使用独立超时 ctx，不能复用已取消的 turn ctx）。
func (l *langfuse) Stop() error {
	if l.clean == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return l.clean(ctx)
}

func newLangfuseService(publicKey string, secretKey string, host string, insecure bool) *langfuse {
	return &langfuse{
		publicKey: publicKey,
		secretKey: secretKey,
		host:      host,
		insecure:  insecure,
	}
}
