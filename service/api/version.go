package api

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Version、Commit、BuildTime 由构建脚本/CI 通过 -ldflags -X 注入，未注入时回落至 VCS BuildInfo 与 "dev"。
var (
	Version   = "dev"
	Commit    = ""
	BuildTime = ""
)

// BuildInfo 描述二进制的版本与构建元数据。
type BuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	BuildTime string `json:"buildTime,omitempty"`
	GoVersion string `json:"goVersion,omitempty"`
	Platform  string `json:"platform,omitempty"`
}

// CurrentBuildInfo 返回当前进程的有效版本与构建元数据。
func CurrentBuildInfo() BuildInfo {
	bi, _ := debug.ReadBuildInfo()
	return resolveBuildInfo(Version, Commit, BuildTime, runtime.Version(), runtime.GOOS+"/"+runtime.GOARCH, bi)
}

func resolveBuildInfo(version, commit, buildTime, goVersion, platform string, bi *debug.BuildInfo) BuildInfo {
	version = strings.TrimSpace(version)
	commit = strings.TrimSpace(commit)
	buildTime = strings.TrimSpace(buildTime)
	goVersion = strings.TrimSpace(goVersion)
	platform = strings.TrimSpace(platform)

	if version == "" || version == "dev" {
		if bi != nil && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			version = strings.TrimSpace(bi.Main.Version)
		} else {
			version = "dev"
		}
	}

	if bi != nil {
		var vcsRev, vcsModified, vcsTime string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				vcsRev = strings.TrimSpace(s.Value)
			case "vcs.modified":
				vcsModified = strings.TrimSpace(s.Value)
			case "vcs.time":
				vcsTime = strings.TrimSpace(s.Value)
			}
		}
		if commit == "" && vcsRev != "" {
			if len(vcsRev) > 7 {
				vcsRev = vcsRev[:7]
			}
			if vcsModified == "true" {
				vcsRev += "-dirty"
			}
			commit = vcsRev
		}
		if buildTime == "" && vcsTime != "" {
			buildTime = vcsTime
		}
		if goVersion == "" && bi.GoVersion != "" {
			goVersion = strings.TrimSpace(bi.GoVersion)
		}
	}

	return BuildInfo{
		Version:   version,
		Commit:    commit,
		BuildTime: buildTime,
		GoVersion: goVersion,
		Platform:  platform,
	}
}

// String 返回适用于 CLI --version 与日志输出的单行版本描述。
func (b BuildInfo) String() string {
	base := strings.TrimSpace(b.Version)
	if base == "" {
		base = "dev"
	}
	var meta []string
	if commit := strings.TrimSpace(b.Commit); commit != "" {
		short := strings.TrimSuffix(commit, "-dirty")
		if !strings.Contains(base, short) {
			meta = append(meta, commit)
		}
	}
	if bt := strings.TrimSpace(b.BuildTime); bt != "" {
		meta = append(meta, bt)
	}
	if gv := strings.TrimSpace(b.GoVersion); gv != "" {
		meta = append(meta, gv)
	}
	if pf := strings.TrimSpace(b.Platform); pf != "" {
		meta = append(meta, pf)
	}
	if len(meta) == 0 {
		return base
	}
	return fmt.Sprintf("%s (%s)", base, strings.Join(meta, ", "))
}
