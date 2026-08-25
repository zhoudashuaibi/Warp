# WARP 出口节点镜像：wgcf 注册 WARP 账号 + wireproxy 用户态 WireGuard 隧道
# 不需要 /dev/net/tun、不需要 NET_ADMIN 特权，纯用户态，适合任意 Docker 环境
FROM alpine:3.20

ARG TARGETARCH=amd64
ARG WIREPROXY_VERSION=v1.1.3
ARG WGCF_VERSION=v2.2.32
# 国内构建机拉不动 GitHub 时可传入加速前缀，如 --build-arg GH_PROXY=https://ghproxy.net/
ARG GH_PROXY=""

RUN apk add --no-cache curl ca-certificates
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) arch="amd64" ;; \
      arm64) arch="arm64" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    fetch() { \
      curl -fsSL --connect-timeout 15 --speed-time 30 --speed-limit 10240 \
        --retry 8 --retry-all-errors -o "$1" "$2"; \
    }; \
    fetch /tmp/wireproxy.tar.gz \
      "${GH_PROXY}https://github.com/windtf/wireproxy/releases/download/${WIREPROXY_VERSION}/wireproxy_linux_${arch}.tar.gz"; \
    mkdir -p /tmp/wireproxy; \
    tar -xzf /tmp/wireproxy.tar.gz -C /tmp/wireproxy; \
    find /tmp/wireproxy -type f -name wireproxy -exec mv {} /usr/local/bin/wireproxy \; ; \
    fetch /usr/local/bin/wgcf \
      "${GH_PROXY}https://github.com/ViRb3/wgcf/releases/download/${WGCF_VERSION}/wgcf_${WGCF_VERSION#v}_linux_${arch}"; \
    chmod +x /usr/local/bin/wireproxy /usr/local/bin/wgcf; \
    rm -rf /tmp/wireproxy /tmp/wireproxy.tar.gz; \
    wireproxy -v; wgcf help > /dev/null

COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

EXPOSE 1080
ENTRYPOINT ["/entrypoint.sh"]
