#!/bin/sh
# WARP 出口节点入口：
#   1. 首次启动用 wgcf 匿名注册一个 WARP 账号（持久化在 /data）
#   2. 生成 WireGuard 配置（wg-quick 格式）
#   3. 用 wireproxy 在用户态建立隧道，并在 0.0.0.0:1080 暴露 SOCKS5
set -eu

DATA_DIR="${DATA_DIR:-/data}"
ACCOUNT="$DATA_DIR/wgcf-account.toml"
PROFILE="$DATA_DIR/wgcf-profile.conf"
WIREPROXY_CONF="$DATA_DIR/wireproxy.conf"
PROXY_PORT="${WARP_PROXY_PORT:-1080}"

mkdir -p "$DATA_DIR"
cd "$DATA_DIR"

if [ ! -s "$PROFILE" ]; then
  # 多节点同时首次注册会被 Cloudflare 限流，错开启动（仅在没有账号时生效）
  if [ -n "${REGISTER_DELAY:-}" ]; then
    echo "[warp-node] no profile found, sleeping ${REGISTER_DELAY}s (registration stagger)"
    sleep "$REGISTER_DELAY"
  fi

  if [ ! -s "$ACCOUNT" ]; then
    echo "[warp-node] no WARP account found, registering a new one..."
    attempt=1
    until wgcf register --accept-tos; do
      if [ "$attempt" -ge 10 ]; then
        echo "[warp-node] FATAL: wgcf register failed after $attempt attempts." >&2
        echo "[warp-node] Cloudflare 偶尔限流，几分钟后 docker compose restart 重试；" >&2
        echo "[warp-node] 也可以自行放一份 wg-quick 格式的 WireGuard 配置到 $PROFILE 后重启。" >&2
        exit 1
      fi
      echo "[warp-node] register failed (attempt $attempt/10), retrying in 10s..."
      attempt=$((attempt + 1))
      sleep 10
    done
  fi

  if [ -n "${WARP_LICENSE:-}" ]; then
    echo "[warp-node] applying WARP license key..."
    wgcf update --license-key "$WARP_LICENSE" \
      || echo "[warp-node] WARNING: license update failed, continuing with free account"
  fi

  wgcf generate
  echo "[warp-node] WireGuard profile generated at $PROFILE"
fi

# 某些网络环境对 2408/UDP 有限制时，可换 500/1701/4500 端口
if [ -n "${WARP_ENDPOINT:-}" ]; then
  echo "[warp-node] overriding endpoint to ${WARP_ENDPOINT}"
  sed -i "s|^Endpoint *=.*|Endpoint = ${WARP_ENDPOINT}|" "$PROFILE"
fi

cat > "$WIREPROXY_CONF" <<EOF
WGConfig = $PROFILE

[Socks5]
BindAddress = 0.0.0.0:$PROXY_PORT
EOF

echo "[warp-node] starting wireproxy, socks5 on 0.0.0.0:$PROXY_PORT"
exec wireproxy -c "$WIREPROXY_CONF"
