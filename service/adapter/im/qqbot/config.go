package qqbot

import (
	"net/http"

	"HyperBot/service/api"

	qqapi "github.com/ProgramCX/GoQQBot/pkg/api"
)

const (
	// DefaultBaseURL 是 QQ 机器人官方 OpenAPI 接入域名。
	DefaultBaseURL = qqapi.BaseURL

	// PlatformName 是该渠道在 Gateway 中上报的平台标识。
	PlatformName = api.IMPlatformQQ

	// MaxDirectUploadBytes 是旧版 base64 file_data 上传回退阈值（5 MB）。
	MaxDirectUploadBytes = 5 * 1024 * 1024

	// DefaultChunkRunes 是单条 QQ 文本消息的拆分阈值。
	DefaultChunkRunes = 2000
)

// Config 描述构造单个 QQ 官方 Bot 渠道实例所需的连接参数。
type Config struct {
	ID         string
	AppID      string
	AppSecret  string
	BaseURL    string
	HTTPClient *http.Client
	Logger     func(format string, args ...any)
	OnReady    func(botID, username string)
}
