# ocijet

面向 Linux 的轻量级 OCI / Docker 镜像多源并发拉取工具，用于下载 Linux 容器镜像。纯 CLI，无常驻进程、无域名，支持 Cloudflare IP 优选、TLS 分片抗干扰与本地 Docker/Podman 镜像层自动复用，标准输出（stdout）直接对接 `docker load` / `podman load` / `ctr images import -`。

## 特性

- **纯 CLI + Unix 管道**：无后台 daemon、无端口监听、无域名、免修改 `daemon.json`
- **多源并发分块下载**：内置公开镜像源，2MB 分块 + 高速源连续块合并（Bulk Range）+ 尾块抢占 + 429 冷却退避 + SHA256 严格校验
- **Cloudflare 优选 IP**：内置 CF 官方 15 个 IPv4 CIDR 段，两阶段优选（TLS 分片 RTT 粗筛 → 真实吞吐复核），`DialContext` 无侵入注入 + 被动降级自愈
- **本地仓库层自动复用**：自动检索本机 Docker / Podman 已有镜像层（按 `rootfs.diff_ids` 匹配），跳过重复网络下载，直接本地提取拼装导入
- **镜像源健康排名缓存**：自动记忆各源可达性与延迟，后续拉取优先使用本地运营商最快的健康源
- **零二次落盘流式导入**：直接流式组装标准 Docker Save Tar 到 `stdout`
- **零第三方依赖**：纯 Go 标准库实现，单静态二进制

## 安装

从 [GitHub Releases](https://github.com/wuxie0ne/ocijet/releases) 下载适合你的 Linux 架构的 `.tar.gz` 压缩包，提供 amd64 和 arm64 两种版本。可用同一 Release 的 `SHA256SUMS.txt` 核对下载文件。

解压后，将 `ocijet` 放到 `PATH` 中的目录，再运行 `ocijet version` 验证安装。

## 使用方法

```bash
# 管道直接导入 Docker / Podman / containerd
ocijet pull nginx:latest | docker load
ocijet pull ghcr.io/owner/app:v1 | podman load
ocijet pull registry.k8s.io/pause:3.9 | ctr images import -

# 指定架构 & 保存离线包（参数写在镜像名前后均可）
ocijet pull nginx -o nginx.tar
ocijet pull --platform linux/amd64 alpine:3.20 -o alpine.tar

# 控制本地层复用（默认 auto，可选 auto|docker|podman|off）
ocijet pull --reuse-local off nginx:latest | docker load

# 测速公开源 & 刷新 Cloudflare 优选 IP
ocijet probe

# 生成默认配置文件（~/.config/ocijet/config.json）
ocijet config init

# 清理本地缓存
ocijet cache clean
```

## 自定义配置

默认内置公开镜像源，可运行 `ocijet config init` 生成 `~/.config/ocijet/config.json`（或通过 `--config` 指定），自由调整并发参数或追加自建 Cloudflare Worker 镜像源（标记 `"cf_backed": true, "tls_frag": true` 即可自动叠加 CF 优选 IP）。

## 本地开发与编译（使用 mise）

本项目通过 [mise.toml](./mise.toml) 管理 Go 工具链版本与构建任务，无需额外安装 `make`：

```bash
# 1. 安装并信任项目 Go 工具链（首次进入目录执行）
mise trust
mise install

# 2. 查看可用任务
mise tasks

# 3. 运行单元测试
mise run test

# 4. 本地开发直接运行
mise exec -- go run ./cmd/ocijet probe

# 5. 编译当前平台二进制（输出 ./ocijet）
mise run build

# 6. 交叉编译常用静态发布版（输出至 ./bin/）
mise run build-amd64   # Linux x86_64 (amd64)
mise run build-arm64   # Linux ARM64
mise run build-all     # Linux amd64 和 arm64

# 7. 清理构建产物
mise run clean
```
