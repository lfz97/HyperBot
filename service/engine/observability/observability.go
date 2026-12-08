package observability

// ObserverService 定义可观测后端启停接口：Start 每进程仅可调用一次，Stop 须自带超时避免阻塞退出。
type ObserverService interface {
	Start() error
	Stop() error
}

type ServiceType string

const (
	Langfuse ServiceType = "langfuse"
)

// NewObservabilityService 按配置类型构造观测服务；未知类型返回 nil（不可 panic）。
func NewObservabilityService(service ServiceType, public string, secret string, host string, insecure bool) ObserverService {
	switch service {
	case Langfuse:
		return NewLangfuseService(public, secret, host, insecure)
	default:
		return nil
	}
}
