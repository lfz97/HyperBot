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
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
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

	checkPackageImports(t, filepath.Join("..", "logx"), func(file, imp string) {
		if imp == "HyperBot" || strings.HasPrefix(imp, "HyperBot/") || strings.HasPrefix(imp, "trpc.group/") {
			t.Errorf("%s: service/logx must not import internal HyperBot or trpc.group packages, found %q", file, imp)
		}
	})

	checkPackageImports(t, filepath.Join("..", "tui"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/engine",
			"HyperBot/service/adapter",
			"HyperBot/service/daemon",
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
			"HyperBot/service/channel",
			"HyperBot/service/adapter",
			"HyperBot/service/daemon",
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
			"HyperBot/service/tui",
			"HyperBot/service/channel",
			"HyperBot/service/daemon",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/adapter must not import %q", file, imp)
			}
		}
	})

	checkPackageImports(t, filepath.Join("..", "channel"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/tui",
			"HyperBot/service/engine",
			"HyperBot/service/gateway",
			"HyperBot/service/daemon",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/channel must not import %q", file, imp)
			}
		}
		if imp == "HyperBot/service/gateway/im" {
			t.Errorf("%s: service/channel must import HyperBot/service/adapter/im rather than HyperBot/service/gateway/im", file)
		}
	})

	checkPackageImports(t, filepath.Join("..", "daemon"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/engine",
			"HyperBot/service/tui",
			"HyperBot/service/adapter",
			"HyperBot/service/channel",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/daemon must not import %q", file, imp)
			}
		}
	})

	checkPackageImports(t, filepath.Join("..", "engine"), func(file, imp string) {
		for _, forbidden := range []string{
			"HyperBot/service/gateway",
			"HyperBot/service/tui",
			"HyperBot/service/api",
			"HyperBot/service/adapter",
			"HyperBot/service/daemon",
		} {
			if strings.HasPrefix(imp, forbidden) {
				t.Errorf("%s: service/engine must not import %q", file, imp)
			}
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
		{"TaskRunWaiting", engine.NoticeCodeTaskRunWaiting, api.NoticeCodeTaskRunWaiting},
	}
	for _, tc := range cases {
		if tc.engine != tc.api {
			t.Errorf("%s mismatch: engine=%q api=%q", tc.name, tc.engine, tc.api)
		}
	}
}
