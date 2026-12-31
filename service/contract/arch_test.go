package contract_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/engine"
)

func checkPackageImports(t *testing.T, root string, validate func(file, imp string)) {
	t.Helper()
	checkPackageImportsMode(t, root, true, validate)
}

func checkDirectPackageImports(t *testing.T, root string, validate func(file, imp string)) {
	t.Helper()
	checkPackageImportsMode(t, root, false, validate)
}

func checkPackageImportsMode(t *testing.T, root string, recursive bool, validate func(file, imp string)) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if !recursive && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			validate(path, imp)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

func TestLayerImportBoundaries(t *testing.T) {
	checkPackageImports(t, filepath.Join("..", "api"), func(file, imp string) {
		firstSeg, _, _ := strings.Cut(imp, "/")
		if strings.Contains(firstSeg, ".") || imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") {
			t.Errorf("%s: service/api must depend on Go stdlib only, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "fsutil"), func(file, imp string) {
		firstSeg, _, _ := strings.Cut(imp, "/")
		if strings.Contains(firstSeg, ".") || imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") {
			t.Errorf("%s: service/fsutil must depend on Go stdlib only, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "layout"), func(file, imp string) {
		firstSeg, _, _ := strings.Cut(imp, "/")
		if strings.Contains(firstSeg, ".") || imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") {
			t.Errorf("%s: service/layout must depend on Go stdlib only, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "logx"), func(file, imp string) {
		if imp == "HyperBot/service/layout" {
			return
		}
		if imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") || strings.HasPrefix(imp, "trpc.group/") {
			t.Errorf("%s: service/logx must not import internal HyperBot (except service/layout) or trpc.group packages, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "observability"), func(file, imp string) {
		if imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") {
			t.Errorf("%s: service/observability must not import internal HyperBot packages, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "sysservice"), func(file, imp string) {
		if imp == "HyperBot/service/layout" {
			return
		}
		if imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") || strings.HasPrefix(imp, "trpc.group/") {
			t.Errorf("%s: service/sysservice must not import internal HyperBot (except service/layout) or trpc.group packages, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "tui"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/engine",
			"HyperBot/service/adapter",
			"HyperBot/service/httpapi",
			"HyperBot/service/observability",
			"HyperBot/service/sysservice",
			"trpc.group/",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/tui must not import %q", file, imp)
			}
		}
	})

	checkPackageImports(t, filepath.Join("..", "gateway"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/tui",
			"HyperBot/service/adapter",
			"HyperBot/service/httpapi",
			"HyperBot/service/observability",
			"HyperBot/service/sysservice",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/gateway must not import %q", file, imp)
			}
		}
	})

	checkPackageImports(t, filepath.Join("..", "adapter"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/engine",
			"HyperBot/service/httpapi",
			"HyperBot/service/tui",
			"HyperBot/service/observability",
			"HyperBot/service/sysservice",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/adapter must not import %q", file, imp)
			}
		}
	})

	// HTTP/SSE 控制面层独立于网关、执行内核、业务适配器与持久化驱动。
	checkPackageImports(t, filepath.Join("..", "httpapi"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/engine",
			"HyperBot/service/adapter",
			"HyperBot/service/tui",
			"HyperBot/service/observability",
			"HyperBot/service/sysservice",
			"HyperBot/service/sqlitex",
			"gorm.io/",
			"trpc.group/",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/httpapi must not import %q", file, imp)
			}
		}
	})

	checkPackageImports(t, filepath.Join("..", "sqlitex"), func(file, imp string) {
		if imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") || strings.HasPrefix(imp, "trpc.group/") {
			t.Errorf("%s: service/sqlitex must not import internal HyperBot or trpc.group packages, found %q", file, imp)
		}
	})

	// 适配器抽象与公共工具根包不依赖任何具体协议子包，也不承载存储/DAO/日志实现。
	checkDirectPackageImports(t, filepath.Join("..", "adapter"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/adapter/",
			"HyperBot/service/sqlitex",
			"HyperBot/service/fsutil",
			"HyperBot/service/logx",
			"gorm.io/",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/adapter root must not import %q", file, imp)
			}
		}
	})

	// 适配器子包之间保持水平解耦：im（含各渠道驱动）与 scheduler 互不依赖。
	checkPackageImports(t, filepath.Join("..", "adapter", "im"), func(file, imp string) {
		if strings.HasPrefix(imp, "HyperBot/service/adapter/scheduler") {
			t.Errorf("%s: service/adapter/im must not import %q", file, imp)
		}
	})
	checkPackageImports(t, filepath.Join("..", "adapter", "scheduler"), func(file, imp string) {
		if strings.HasPrefix(imp, "HyperBot/service/adapter/im") {
			t.Errorf("%s: service/adapter/scheduler must not import %q", file, imp)
		}
	})

	// IM 核心调度层保持 SDK 无关：adapter/im 自身不依赖具体平台驱动子包（qqbot/telegram 等）。
	checkDirectPackageImports(t, filepath.Join("..", "adapter", "im"), func(file, imp string) {
		if strings.HasPrefix(imp, "HyperBot/service/adapter/im/") {
			t.Errorf("%s: service/adapter/im core must not import concrete driver subpackage %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "engine"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/tui",
			"HyperBot/service/api",
			"HyperBot/service/adapter",
			"HyperBot/service/httpapi",
			"HyperBot/service/observability",
			"HyperBot/service/sysservice",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/engine must not import %q", file, imp)
			}
		}
	})

	// boot 组合根仅引用 service/engine/config DTO，不直接导入执行内核 service/engine 或 CLI 解析框架。
	checkPackageImports(t, filepath.Join("..", "..", "boot"), func(file, imp string) {
		if imp == "HyperBot/service/engine" {
			t.Errorf("%s: boot must not import runtime package %q directly", file, imp)
		}
		if strings.HasPrefix(imp, "github.com/spf13/cobra") || strings.HasPrefix(imp, "github.com/spf13/viper") {
			t.Errorf("%s: boot must not import CLI framework %q (keep in cmd/)", file, imp)
		}
	})

	// service 下各业务包不依赖 CLI 解析框架（cobra/viper 仅归属 cmd/）。
	checkPackageImports(t, filepath.Join(".."), func(file, imp string) {
		if strings.HasPrefix(imp, "github.com/spf13/cobra") || strings.HasPrefix(imp, "github.com/spf13/viper") {
			t.Errorf("%s: service packages must not import CLI framework %q (keep in cmd/)", file, imp)
		}
	})
}

func TestEngineAPINoticeCodeParity(t *testing.T) {
	cases := []struct {
		name   string
		engine string
		api    string
	}{
		{"SessionDBDirFailed", engine.NoticeCodeSessionDBDirFailed, api.NoticeCodeSessionDBDirFailed},
		{"SessionServiceFailed", engine.NoticeCodeSessionServiceFailed, api.NoticeCodeSessionServiceFailed},
	}
	for _, tc := range cases {
		if tc.engine != tc.api {
			t.Errorf("%s mismatch: engine=%q api=%q", tc.name, tc.engine, tc.api)
		}
	}
}

func TestEngineAPIRecordTypeParity(t *testing.T) {
	cases := []struct {
		name   string
		engine string
		api    string
	}{
		{"Delta", engine.RecDelta, api.RecDelta},
		{"Message", engine.RecMessage, api.RecMessage},
		{"User", engine.RecUser, api.RecUser},
		{"System", engine.RecSystem, api.RecSystem},
		{"Warn", engine.RecWarn, api.RecWarn},
		{"Error", engine.RecError, api.RecError},
		{"Summary", engine.RecSummary, api.RecSummary},
	}
	for _, tc := range cases {
		if tc.engine != tc.api {
			t.Errorf("%s mismatch: engine=%q api=%q", tc.name, tc.engine, tc.api)
		}
	}
}
