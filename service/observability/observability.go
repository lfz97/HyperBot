package observability

// Service 定义可观测后端启停接口：Start 每进程仅可调用一次，Stop 须自带超时避免阻塞退出。
type Service interface {
	Start() error
	Stop() error
}

type ServiceType string

const (
	ServiceTypeLangfuse ServiceType = "langfuse"
)

// New 按配置类型构造观测服务；未知类型返回 nil（不可 panic）。
func New(service ServiceType, publicKey string, secretKey string, host string, insecure bool) Service {
	switch service {
	case ServiceTypeLangfuse:
		return newLangfuseService(publicKey, secretKey, host, insecure)
	default:
		return nil
	}
}
