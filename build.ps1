# Windows 构建脚本 - 在 PowerShell 中运行
$ErrorActionPreference = "Stop"

$OutputDir = "release"
$Version = if ($env:VERSION) { $env:VERSION } else { "dev" }
$Commit = if ($env:COMMIT) { $env:COMMIT } else { "" }
if (Get-Command git -ErrorAction SilentlyContinue) {
    if (-not $env:VERSION) {
        try {
            $gitVer = (git describe --tags --match "v*" --always --dirty 2>$null | Out-String).Trim()
            if ($LASTEXITCODE -eq 0 -and $gitVer) { $Version = $gitVer }
        } catch {}
    }
    if (-not $env:COMMIT) {
        try {
            $gitCommit = (git rev-parse --short HEAD 2>$null | Out-String).Trim()
            if ($LASTEXITCODE -eq 0 -and $gitCommit) { $Commit = $gitCommit }
        } catch {}
    }
}
$BuildTime = if ($env:BUILD_TIME) { $env:BUILD_TIME } else { (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ") }
$LDFLAGS = "-s -w -X HyperBot/service/api.Version=$Version -X HyperBot/service/api.Commit=$Commit -X HyperBot/service/api.BuildTime=$BuildTime"

Write-Host "构建 windows-x64 ($Version)..." -ForegroundColor Yellow

# 确保输出目录存在
if (-not (Test-Path $OutputDir)) {
    New-Item -ItemType Directory -Path $OutputDir | Out-Null
}

$env:CGO_ENABLED = "1"
go build -ldflags $LDFLAGS -o "$OutputDir/HyperBot.exe" ./cmd
if ($LASTEXITCODE -ne 0) { exit 1 }

Write-Host "构建完成: $OutputDir/HyperBot.exe" -ForegroundColor Green

# 显示构建产物
Write-Host "`n构建产物:" -ForegroundColor Cyan
Get-Item "$OutputDir/HyperBot.exe" | Select-Object FullName, Length
