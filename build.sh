#!/bin/bash
# Linux 构建脚本
set -e
OUTPUT_DIR="release"
VERSION="${VERSION:-$(git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)}"
COMMIT="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || true)}"
BUILD_TIME="${BUILD_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -X HyperBot/service/api.Version=${VERSION} -X HyperBot/service/api.Commit=${COMMIT} -X HyperBot/service/api.BuildTime=${BUILD_TIME}"
echo -e "\033[33m构建 linux-x64 (${VERSION})...\033[0m"
mkdir -p "$OUTPUT_DIR"
CGO_ENABLED=1 go build -ldflags "$LDFLAGS" -o "$OUTPUT_DIR/HyperBot" ./cmd
echo -e "\033[32m构建完成: $OUTPUT_DIR/HyperBot\033[0m"
echo ""
echo "构建产物:"
ls -lh "$OUTPUT_DIR/HyperBot"
