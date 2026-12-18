package session

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	sqlitesession "trpc.group/trpc-go/trpc-agent-go/session/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

const (
	summaryAsyncWorkers = 2
	summaryQueueSize    = 100
	summaryJobTimeout   = 600 * time.Second
)

// NewMemorySessionService 创建支持自动摘要的内存会话服务。
func NewMemorySessionService(summarizer summary.SessionSummarizer) *inmemory.SessionService {
	return inmemory.NewSessionService(
		inmemory.WithSummarizer(summarizer),
		inmemory.WithAsyncSummaryNum(summaryAsyncWorkers),
		inmemory.WithSummaryQueueSize(summaryQueueSize),
		inmemory.WithSummaryJobTimeout(summaryJobTimeout),
	)
}

// NewSQLiteSessionService 创建基于 SQLite 的持久化会话服务（要求父目录已存在，DSN 参数约束见 memory/sqlite.go）。
func NewSQLiteSessionService(dbPath string, summarizer summary.SessionSummarizer) (*sqlitesession.Service, error) {
	dsn := dbPath + "?_journal_mode=WAL&_busy_timeout=15000&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	service, err := sqlitesession.NewService(
		db,
		sqlitesession.WithSummarizer(summarizer),
		sqlitesession.WithAsyncSummaryNum(summaryAsyncWorkers),
		sqlitesession.WithSummaryQueueSize(summaryQueueSize),
		sqlitesession.WithSummaryJobTimeout(summaryJobTimeout),
	)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create sqlite session service: %w", err)
	}
	return service, nil
}
