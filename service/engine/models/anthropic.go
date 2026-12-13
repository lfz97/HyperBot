package models

import (
	"HyperBot/service/engine/config"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"
	"trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// Anthropic 根据配置构造 Anthropic 协议模型实例。
func Anthropic(config config.Model) *anthropic.Model {
	clientOpts := []option.RequestOption{
		option.WithRequestTimeout(time.Duration(config.HttpTimeout) * time.Second),
	}
	opts := []anthropic.Option{
		anthropic.WithBaseURL(config.BaseURL),
		anthropic.WithContextWindow(config.ContextWindow),
	}

	hdr := strings.TrimSpace(config.AuthHeader)
	switch {
	case hdr == "" || strings.EqualFold(hdr, "X-Api-Key"):
		opts = append(opts, anthropic.WithAPIKey(config.APIKey))
	case strings.EqualFold(hdr, "Authorization"):
		// 显式删除可能从环境变量带出的 X-Api-Key，再注入 Bearer token
		token := stripBearerPrefix(config.APIKey)
		clientOpts = append(clientOpts,
			option.WithHeaderDel("X-Api-Key"),
			option.WithAuthToken(token),
		)
	default:
		hdrName, hdrVal := formatAuthHeader(hdr, config.APIKey)
		// 通过 Middleware 注入自定义头，同时合法绕过 anthropic-sdk-go 的 noCredentialsSentinel 校验
		clientOpts = append(clientOpts,
			option.WithHeaderDel("X-Api-Key"),
			option.WithHeaderDel("Authorization"),
			option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
				req.Header.Set(hdrName, hdrVal)
				return next(req)
			}),
		)
	}

	opts = append(opts, anthropic.WithAnthropicClientOptions(clientOpts...))
	return anthropic.New(config.Model, opts...)
}
