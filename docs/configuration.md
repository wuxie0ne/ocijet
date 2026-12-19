# 配置与隐私

[返回首页](../README.md) · [使用指南](usage.md)

公共镜像可以直接拉取。需要调整默认值时运行

```bash
ocijet config init
ocijet config init --config ~/.config/ocijet/work.json
ocijet pull --config ~/.config/ocijet/work.json nginx -o nginx.tar
```

默认文件是 `~/.config/ocijet/config.json`，创建权限为 `0600`。已有文件不会被覆盖。镜像源地址、内部仓库名称、登录文件和实际测速结果请留在本机。

## 镜像源

内置源覆盖 Docker Hub、GHCR、Quay、GCR、MCR 和 Kubernetes 镜像仓库。默认最多同时请求三个源的清单和配置。镜像源会看到请求的仓库名和标签或摘要。**即使只下载一个公开镜像，也请确认你信任所用的源。** 如果要限制到官方 Docker Hub，可以运行

```bash
ocijet pull nginx --mirror https://registry-1.docker.io --no-cf -o nginx.tar
```

重复使用 `--mirror` 可指定多个源，当次调用只用指定列表。URL 不接受账号、密码、查询参数和片段。拉取自建仓库时需要使用带域名或端口的镜像引用。未配置匹配源时会直连上游，默认使用 HTTPS，回环地址和 localhost 使用 HTTP。

下面的配置只使用上游，并将层并发数设为 2。将它保存为单独的 JSON 文件，按需使用 `--config` 载入。

```json
{
  "replace_mirrors": true,
  "mirrors": [],
  "jobs": 2,
  "max_connections": 6,
  "cf_route": { "enabled": false }
}
```

要接入自建镜像源，可在 `mirrors` 中添加以下对象。示例地址使用保留域名，请替换为自己的服务。

```json
{
  "name": "my-mirror",
  "url": "https://mirror.example.org",
  "registries": ["docker.io"],
  "priority": 100,
  "enabled": true,
  "cf_backed": false,
  "tls_frag": false
}
```

- 手写配置默认将自定义源放在内置源之前，按 URL 去重。用相同 URL 和对应的 `registries`，配合 `"enabled": false` 可禁用单个源。
- `config init` 生成的完整列表设置了 `"replace_mirrors": true`，可直接编辑。删除全部匹配项后会直连上游。若想完全停用对应仓库，请保留其匹配项并全部禁用。
- `priority` 越大越优先。最近 30 分钟的健康记录会影响排序。用 `ocijet probe` 主动刷新。
- 启用 Cloudflare 优选时，Docker Hub 官方源和标为 `cf_backed` 的源可在后台测速。探测会连接采样 IP 和默认测速服务 `speed.cloudflare.com`。如果网络策略不允许，请设置 `"cf_route": {"enabled": false}` 或传入 `--no-cf`。

## 私有仓库认证

```bash
ocijet inspect registry.example.org/team/app:v1 --auth docker
ocijet pull registry.example.org/team/app:v1 --auth docker --load
```

只有显式启用认证才会读取登录文件。默认读取 `$DOCKER_CONFIG/config.json` 或 `~/.docker/config.json`。也可用 `--authfile FILE` 指定文件。支持 Docker 登录文件 `auths` 中的内联 `auth` 字段，暂不执行外部凭据助手。

认证模式只连接原仓库的 HTTPS 接口，跳过公共镜像源和 Cloudflare 优选，不能搭配 `--mirror`。支持 Basic 与 Bearer。凭据只用于原站或 Docker Hub 官方令牌服务，不转发到 CDN。需要独立第三方令牌服务的私有仓库暂不支持。

## 缓存与并发

| 字段 | 默认值 | 用途 |
| --- | --- | --- |
| `cache_dir` | `~/.cache/ocijet` | 存放镜像层、断点和测速结果，请使用专用目录 |
| `cache_max_gb` | 10 | 拉取结束后按最近使用时间清理，单位 GiB |
| `jobs` | 3 | 并发下载的层数 |
| `max_connections` | 8 | 跨层共享的传输并发上限 |
| `workers_per_mirror` | 2 | 每个镜像源的并发上限 |
| `chunk_size_mb` | 2 | 单个下载块的大小，单位 MiB |
| `max_bulk_chunks` | 4 | 高速连接单次最多合并的块数 |

配置上限适用于层下载，不包含清单查询和测速。分块缓冲的内存预算约为 `max_connections × chunk_size_mb` MiB。私有镜像内容也可能留在缓存中，如不希望持久保存，请使用 `--no-cache`。
