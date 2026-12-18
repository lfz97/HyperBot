package memory

import (
	"database/sql"
	"fmt"

	_ "github.com/mattn/go-sqlite3"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	memorysqlite "trpc.group/trpc-go/trpc-agent-go/memory/sqlite"
)

// NewSQLiteMemoryService 创建纯手动模式的 SQLite 记忆服务（禁用自动提取，由 agent 显式读写）。
func NewSQLiteMemoryService(dbPath string) (*memorysqlite.Service, error) {
	// WAL 保读写并发；_txlock=immediate 将写锁提到事务开头，避免延迟锁升级触发 SQLITE_BUSY 绕过 busy_timeout
	dsn := dbPath + "?_journal_mode=WAL&_busy_timeout=15000&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	// 无 extractor 模式下 Delete 工具默认关闭需显式启用，Clear 保持禁用
	service, err := memorysqlite.NewService(
		db,
		memorysqlite.WithSoftDelete(true),
		memorysqlite.WithMemoryLimit(100000),
		memorysqlite.WithToolEnabled(memory.DeleteToolName, true),
	)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create sqlite memory service: %w", err)
	}
	return service, nil
}
