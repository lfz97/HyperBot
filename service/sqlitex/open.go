package sqlitex

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open 打开或创建 SQLite 数据库（含 0700 目录与 0600 文件权限）、启用 WAL 与外键约束，
// 并自动迁移传入的 GORM 模型表结构。
func Open(path string, models ...any) (*gorm.DB, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("sqlite db path is required")
	}

	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:")
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}

	var dsn string
	if !isMemory {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create sqlite directory %s: %w", dir, err)
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("prepare sqlite db file %s: %w", path, err)
		}
		_ = f.Close()
		if runtime.GOOS != "windows" {
			_ = os.Chmod(path, 0o600)
		}
		dsn = path + sep + "_journal_mode=WAL&_busy_timeout=15000&_txlock=immediate&_foreign_keys=on"
	} else {
		dsn = path + sep + "_foreign_keys=on&_busy_timeout=15000"
	}

	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:         logger.Discard,
		TranslateError: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open sqlite db %s: %w", path, err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get underlying sql.DB for %s: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(1)

	if len(models) > 0 {
		if err := db.AutoMigrate(models...); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("auto migrate sqlite db %s: %w", path, err)
		}
	}
	return db, nil
}

// Close 安全关闭 GORM 底层连接池；nil 参数直接返回 nil。
func Close(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
