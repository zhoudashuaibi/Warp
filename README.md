# WARP Proxy Pool

给你的服务器出口套一层 Cloudflare WARP，做成一个**代理池**：中转站（new-api / one-api / 任何支持 HTTP 或 SOCKS5 代理的程序）请求 OpenAI 时指向本项目，流量经多个独立 WARP 账号轮询出口。

## 架构

```
中转站 (new-api / one-api / 你的程序)
   │   http://user:pass@服务器IP:2080   （HTTP 与 SOCKS5 同端口）
   ▼
┌─────────────────────────────────┐
│  gateway  统一入口网关            │  认证 · 出口轮询 · 故障转移 · 健康检查 · 状态页
└───────────────┬─────────────────┘
        socks5  │
   ┌────────┬───┴───┬────────┬────────┐
   ▼        ▼       ▼        ▼        ▼
 warp-1   warp-2  warp-3   warp-4   （可随时扩容）
   每个节点 = 独立 WARP 账号 + wireproxy 用户态 WireGuard 隧道
   │                                 （无需 TUN、无需特权、无需 NET_ADMIN）
   ▼
 Cloudflare WARP ──► api.openai.com ...
```

- **gateway**：本项目自带的 Go 网关（零第三方依赖）。单端口同时支持 HTTP 代理（含 CONNECT 隧道）和 SOCKS5，支持 Basic 认证；每条连接在 WARP 节点间轮询，拨号失败自动切下一个节点；每 60 秒探测各节点真实出口 IP / 延迟 / 是否走 WARP，并提供状态页。
- **warp-N**：首次启动用 `wgcf` 匿名注册一个免费 WARP 账号（持久化在 volume，重启不变），`wireproxy` 以用户态 WireGuard 建立隧道并在容器内暴露 SOCKS5。

## 快速开始

要求：Docker 20+（含 compose v2），服务器放行到 Cloudflare 的 UDP 出站（默认 2408 端口）。

```bash
cp .env.example .env
vim .env                 # 改 PROXY_USER / PROXY_PASS
docker compose up -d --build
```

验证（多执行几次，`ip=` 会在出口池之间轮询，且 `warp=on`）：

```bash
# HTTP 代理
curl -x http://change-me:change-me-too@127.0.0.1:2080 https://www.cloudflare.com/cdn-cgi/trace

# SOCKS5（同一端口自动识别协议）
curl -x socks5h://change-me:change-me-too@127.0.0.1:2080 https://www.cloudflare.com/cdn-cgi/trace
```

状态页（默认只绑本机）：

```bash
curl http://127.0.0.1:8081/status     # JSON
# 浏览器打开 http://127.0.0.1:8081/   # HTML 表格：各节点出口 IP / WARP 标记 / 延迟 / 连接数
```

## 中转站接入

| 场景 | 填法 |
|---|---|
| new-api / one-api 渠道代理 | `http://change-me:change-me-too@本机IP:2080` |
| 任意程序的 `HTTP_PROXY`/`HTTPS_PROXY` | `http://change-me:change-me-too@IP:2080` |
| 任意程序的 `ALL_PROXY`（socks5） | `socks5://change-me:change-me-too@IP:2080` |

SSE 流式响应（OpenAI `stream: true`）走 CONNECT 隧道透传，正常支持。

## 配置项

`.env`（对整个 compose 生效）：

| 变量 | 说明 | 默认 |
|---|---|---|
| `PROXY_USER` / `PROXY_PASS` | 对外代理认证，两者都设置才启用 | 空（无认证，强烈建议设置） |
| `PROXY_PORT` | 对外代理端口 | 2080 |
| `STATUS_PORT` | 状态页端口（只绑 127.0.0.1） | 8081 |
| `WARP_LICENSE` | WARP+ / Zero Trust license key | 空（免费版） |
| `WARP_ENDPOINT` | WireGuard endpoint | `engage.cloudflareclient.com:2408` |
| `GH_PROXY` | 构建时 GitHub 加速前缀 | 空 |

gateway 环境变量（一般不用改，见 `docker-compose.yml`）：`HEALTH_URL`、`HEALTH_INTERVAL`（默认 60s）、`DIAL_TIMEOUT`（默认 15s）。

## 扩容 / 缩容

1. `docker-compose.yml` 里复制一个 `warp-4` 块改成 `warp-5`（`REGISTER_DELAY` 递增，volumes 用 `warp-data-5`）；
2. gateway 的 `UPSTREAMS` 追加 `socks5://warp-5:1080`；
3. `docker compose up -d --build`。

## 重置出口身份（换账号 / 换 IP）

```bash
docker compose stop warp-1
docker volume ls | grep warp          # 找到卷名（前缀是项目目录名，如 Warp_warp-data-1）
docker volume rm Warp_warp-data-1
docker compose up -d warp-1
```

全部重来：`docker compose down -v`（会删掉所有 WARP 账号）。

## 常见问题

**构建时下载 GitHub 资产很慢 / 失败？**
`.env` 里取消注释 `GH_PROXY=https://ghproxy.net/`（或任何可用的加速前缀）后重新 `docker compose build`。

**`wgcf register` 一直失败？**
脚本会自动重试 10 次（节点间已错开注册避免限流）。Cloudflare 偶发限流，等几分钟 `docker compose restart` 即可。也可以自己准备一份 wg-quick 格式的 `wgcf-profile.conf` 放进对应卷的 `/data` 目录再重启，脚本检测到已有 profile 就不会注册。

**握手不通 / 起来了但没流量？**
多为 UDP 2408 被限制。`.env` 设 `WARP_ENDPOINT=engage.cloudflareclient.com:500`（或 1701、4500）后 `docker compose up -d`。

**几个节点的出口 IPv4 一样？**
正常现象。WARP 的 IPv4 出口是 Cloudflare 共享地址池，同机房的多个账号可能拿到相同 IPv4（每个账号的 IPv6 是不同的）。这个池子提供的是**多身份轮询、连接分散、故障转移和持续可用性**，不能保证每个出口一个独立公网 IPv4——如果必须要独立 IPv4，那得买住宅/机房代理，WARP 做不到。

**OpenAI 会不会封 WARP IP？**
WARP 出口属于 Cloudflare 的 IP 段，OpenAI 通常接受。但共享 IP 池的风控风险无法打包票，遇到 429/403 先 `docker compose restart` 换出口，或重置对应节点账号。

**安全建议**
- 务必设置 `PROXY_USER` / `PROXY_PASS`，否则代理对公网裸奔；
- 状态页只绑 `127.0.0.1`，需要远程看就通过 SSH 隧道 `ssh -L 8081:127.0.0.1:8081 服务器`；
- 防火墙只放行 `PROXY_PORT`（默认仅 2080）。

## 目录结构

```
.
├── docker-compose.yml     # 编排：1 个 gateway + 4 个 WARP 节点
├── .env.example           # 配置模板（复制为 .env）
├── Dockerfile             # WARP 节点镜像（wgcf + wireproxy）
├── entrypoint.sh          # 节点入口：注册账号 → 生成配置 → 起 wireproxy
├── gateway/
│   ├── main.go            # 网关：HTTP/SOCKS5 入口、轮询、健康检查、状态页
│   ├── go.mod             # 零第三方依赖
│   └── Dockerfile
└── README.md
```

## 工作原理

1. 每个节点首次启动：`wgcf register --accept-tos` 匿名注册 WARP 账号 →（可选绑定 license）→ `wgcf generate` 生成 wg-quick 格式 WireGuard 配置，全部持久化在各自的 volume；
2. `wireproxy` 读该配置，纯用户态实现 WireGuard（不需要内核模块和 `/dev/net/tun`），在容器内 `0.0.0.0:1080` 暴露 SOCKS5；
3. `gateway` 聚合所有节点：入口认证 → 按连接轮询选出口（健康节点优先，失败自动切换）→ 透传流量；后台定期经各节点访问 Cloudflare trace，得到真实出口 IP 与延迟。
