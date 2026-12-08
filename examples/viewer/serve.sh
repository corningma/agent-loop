#!/usr/bin/env bash
# ============================================================================
# 启动示例的流程查看器
#
#   ./examples/viewer/serve.sh trip-flow     # 行程规划（skill + 2 个 MCP）
#
# 默认监听 127.0.0.1:8787（仅本机）。
# 远程访问（从另一台机器打开浏览器）：
#   HOST=0.0.0.0 ./examples/viewer/serve.sh trip-flow
# 换端口：
#   PORT=9000 ./examples/viewer/serve.sh trip-flow
# ============================================================================
set -euo pipefail

EXAMPLE="${1:-}"
PORT="${PORT:-8787}"
# HOST defaults to loopback. HOST=0.0.0.0 exposes the viewer (and its API, which
# has no auth by default) on the LAN — hence the explicit opt-in.
HOST="${HOST:-127.0.0.1}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"

die() { printf '\n\033[1;31m✗ %s\033[0m\n' "$*" >&2; exit 1; }

# An empty PORT expands to "" and the flag parser turns that into 0, i.e. port 80,
# which then fails with a confusing "address already in use". Fail loudly here.
if ! [[ "$PORT" =~ ^[0-9]+$ ]] || [[ "$PORT" -lt 1 || "$PORT" -gt 65535 ]]; then
  die "PORT must be a number between 1 and 65535, got '$PORT'"
fi

case "$EXAMPLE" in
  trip-flow|declarative)
    # trip-flow 优先用离线配置：查看器要能在没有 API key 的机器上跑起来。
    # `declarative` 是旧名字，保留为别名，避免旧脚本静默失败。
    CONFIG="$ROOT/examples/trip-flow/config/trip-planner.mock.yaml"
    ;;
  *)
    die "用法: $0 trip-flow
  远程访问: HOST=0.0.0.0 $0 trip-flow"
    ;;
esac

[[ -f "$CONFIG" ]] || die "配置不存在: $CONFIG"

printf '\n\033[1;36m▶ 流程查看器\033[0m\n'
printf '  配置 : %s\n' "$CONFIG"
printf '  监听 : %s:%s\n' "$HOST" "$PORT"

if [[ "$HOST" == "127.0.0.1" || "$HOST" == "localhost" ]]; then
  printf '  界面 : http://127.0.0.1:%s/\n' "$PORT"
  printf '  \033[1;33m注意\033[0m : 仅本机可访问；远程访问请用 HOST=0.0.0.0\n'
else
  printf '  界面 : http://%s:%s/\n' "$HOST" "$PORT"
  LAN_IP="$(ip -4 addr show scope global 2>/dev/null | awk '/inet /{sub(/\/.*/,"",$2); print $2; exit}')"
  if [[ -n "$LAN_IP" ]]; then
    printf '  远程 : http://%s:%s/\n' "$LAN_IP" "$PORT"
  fi
fi
printf '\n'

# trip-flow 的 action 必须在进程内注册，否则 build 会报
# "go action ... is not registered"。它有自己的 module，所以单独跑。
if [[ "$EXAMPLE" == "trip-flow" ]]; then
  cd "$ROOT/examples/trip-flow"
  exec go run . -mock -dry-run -serve -host "$HOST" -port "$PORT"
fi

cd "$ROOT"
exec go run ./cmd/agent-loop serve \
  -config "$CONFIG" \
  -host "$HOST" \
  -port "$PORT" \
  -ui "$ROOT/examples/viewer"
