package guard

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// PathOp 表示文件访问操作类型位掩码。
type PathOp uint8

const (
	OpRead   PathOp = 1 << iota
	OpWrite
	OpDelete

	OpMutate = OpWrite | OpDelete
	OpAll    = OpRead | OpWrite | OpDelete
)

// PathRule 描述一条受保护路径及其禁止的操作类型。
type PathRule struct {
	Path   string
	Deny   PathOp
	Reason string
}

type compiledRule struct {
	displayPath string
	absPath     string
	deny        PathOp
	reason      string
}

// PathGuard 基于声明式工具认领表与路径规则表，在 BeforeTool 阶段拦截受保护路径的违规操作。
// 构造后只读，可并发安全调用；nil 接收者安全放行。
type PathGuard struct {
	rules []compiledRule
}

const bypassWarningSuffix = " Do not attempt to bypass this restriction via shell commands."

// NewPathGuard 编译路径保护规则；忽略空路径或零操作位规则，无有效规则时返回 nil。
func NewPathGuard(rules ...PathRule) *PathGuard {
	compiled := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		raw := strings.TrimSpace(r.Path)
		if raw == "" || r.Deny == 0 {
			continue
		}
		absPath, err := filepath.Abs(raw)
		if err != nil {
			absPath = filepath.Clean(raw)
		} else {
			absPath = filepath.Clean(absPath)
		}
		compiled = append(compiled, compiledRule{
			displayPath: raw,
			absPath:     absPath,
			deny:        r.Deny,
			reason:      strings.TrimSpace(r.Reason),
		})
	}
	if len(compiled) == 0 {
		return nil
	}
	return &PathGuard{rules: compiled}
}

type pathField struct {
	jsonKey    string
	op         PathOp
	defaultVal string
}

// toolPathClaims 声明每个内置文件工具需要检查的入参 JSON 字段及其操作类型。
// 未出现在表中的工具（如 command_run、todo_write、MCP、宿主工具）直接放行。
var toolPathClaims = map[string][]pathField{
	functions.ReadFileToolName:   {{jsonKey: "Path", op: OpRead}},
	functions.GrepToolName:       {{jsonKey: "Path", op: OpRead}},
	functions.FileStatToolName:   {{jsonKey: "Path", op: OpRead}},
	functions.ListDirToolName:    {{jsonKey: "Path", op: OpRead}},
	functions.ViewImageToolName:  {{jsonKey: "Path", op: OpRead}},
	functions.GlobToolName:       {{jsonKey: "Root", op: OpRead, defaultVal: "."}},
	functions.DiffFilesToolName:  {{jsonKey: "PathA", op: OpRead}, {jsonKey: "PathB", op: OpRead}},
	functions.WriteFileToolName:  {{jsonKey: "Path", op: OpWrite}},
	functions.EditFileToolName:   {{jsonKey: "Path", op: OpWrite}},
	functions.MakeDirToolName:    {{jsonKey: "Path", op: OpWrite}},
	functions.DeleteFileToolName: {{jsonKey: "Path", op: OpDelete}},
	functions.CopyPathToolName:   {{jsonKey: "Src", op: OpRead}, {jsonKey: "Dst", op: OpWrite}},
	functions.MovePathToolName:   {{jsonKey: "OldPath", op: OpRead | OpDelete}, {jsonKey: "NewPath", op: OpWrite}},
}

// CheckTool 按 toolPathClaims 分流工具调用，提取待检路径与操作位并交给 Check 判定。
func (g *PathGuard) CheckTool(workDir string, args *tool.BeforeToolArgs) (string, bool) {
	if g == nil || args == nil {
		return "", false
	}
	fields, claimed := toolPathClaims[args.ToolName]
	if !claimed {
		return "", false
	}
	var raw map[string]any
	if err := json.Unmarshal(args.Arguments, &raw); err != nil {
		return "", false
	}
	for _, f := range fields {
		for _, p := range lookupStringFields(raw, f.jsonKey, f.defaultVal) {
			if reason, blocked := g.Check(workDir, p, f.op); blocked {
				return reason, true
			}
		}
	}
	return "", false
}

// Check 判断 workDir 下 rawPath 执行 op 操作是否命中受保护规则。
func (g *PathGuard) Check(workDir, rawPath string, op PathOp) (string, bool) {
	if g == nil || op == 0 {
		return "", false
	}
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", false
	}
	resolved := functions.ResolvePath(workDir, rawPath)
	if strings.TrimSpace(resolved) == "" {
		return "", false
	}
	targetCandidates := pathCandidates(resolved)
	for _, rule := range g.rules {
		if rule.deny&op == 0 {
			continue
		}
		ruleCandidates := pathCandidates(rule.absPath)
		for _, rp := range ruleCandidates {
			for _, tp := range targetCandidates {
				if pathContains(rp, tp) {
					return formatDenial(rule, false), true
				}
				if op&OpDelete != 0 && rule.deny&OpDelete != 0 && pathContains(tp, rp) {
					return formatDenial(rule, true), true
				}
			}
		}
	}
	return "", false
}

func formatDenial(rule compiledRule, ancestor bool) string {
	var msg string
	if rule.reason != "" {
		msg = rule.reason
	} else {
		msg = fmt.Sprintf("path %q is protected", rule.displayPath)
	}
	if ancestor {
		msg = fmt.Sprintf("target directory contains protected path %q: %s", rule.displayPath, msg)
	}
	if !strings.Contains(msg, bypassWarningSuffix) {
		msg += bypassWarningSuffix
	}
	return msg
}

func pathCandidates(p string) []string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(abs)
	}
	cleaned := cleanPath(abs)
	if cleaned != abs {
		return []string{abs, cleaned}
	}
	return []string{abs}
}

func cleanPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	if realDir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Clean(filepath.Join(realDir, filepath.Base(abs)))
	}
	return filepath.Clean(abs)
}

func pathContains(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if runtime.GOOS == "windows" {
		base = strings.ToLower(base)
		target = strings.ToLower(target)
	}
	rel, err := filepath.Rel(base, target)
	return err == nil && filepath.IsLocal(rel)
}

// lookupStringFields 以大小写无关方式匹配 JSON 顶层字符串键，与 Go encoding/json 解码行为对齐。
func lookupStringFields(raw map[string]any, key, defaultVal string) []string {
	var matchedKeys []string
	for k := range raw {
		if strings.EqualFold(k, key) {
			matchedKeys = append(matchedKeys, k)
		}
	}
	slices.Sort(matchedKeys)
	var out []string
	for _, k := range matchedKeys {
		if s, ok := raw[k].(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 && defaultVal != "" {
		return []string{defaultVal}
	}
	return out
}
