# 使用指南

[返回首页](../README.md) · [配置与隐私](configuration.md)

## 先看镜像信息

```bash
ocijet inspect nginx:alpine
ocijet inspect --platform linux/arm64 nginx:alpine --json
```

`inspect` 仅获取清单和配置。它显示所选平台的清单摘要、各层大小及其总和。总和按清单中的传输大小计算，实际下载量取决于缓存、本机复用和重试。多架构镜像的索引与单个平台的清单各有自己的摘要。

## 选择输出方式

| 目标 | 命令 |
| --- | --- |
| 自动导入 | `ocijet pull nginx --load` |
| 选择 Podman | `ocijet pull nginx --load --runtime podman` |
| 手动导入 Docker | `ocijet pull nginx \| docker load` |
| 导出 Docker 归档 | `ocijet pull nginx redis:7 -o bundle.tar` |
| 导出 OCI 归档 | `ocijet pull nginx --format oci -o nginx.oci.tar` |
| 导入 containerd | `ocijet pull nginx --format oci \| ctr images import -` |

`--load` 会按 Docker、Podman 的顺序检查可用性，可显式指定 `--runtime`。它使用 Docker 归档，不能与 `-o` 或 `--format oci` 一起使用。

批量拉取按输入顺序处理镜像，同一镜像的层并发下载，共享层在归档中只写一次。将 `bundle.tar` 复制到目标主机后运行 `docker load -i bundle.tar`。写文件时会先在同一目录创建临时文件，成功后替换目标。请为缓存和归档都留出空间。

省略 `-o` 和 `--load` 时，归档写入标准输出，进度写入标准错误。脚本中建议启用 `set -o pipefail`，避免遗漏管道上游错误。不要把 `2>&1` 合入归档流。

## 控制下载

```bash
ocijet pull --jobs 2 --limit-rate 20M --timeout 10m nginx -o nginx.tar
ocijet pull --platform linux/arm/v7 alpine -o arm.tar
ocijet pull --progress plain --reuse-local off nginx -o nginx.tar
```

| 选项 | 含义 |
| --- | --- |
| `--platform` | 默认使用当前 Linux 架构。指定变体时会检查匹配情况 |
| `--jobs` | 同时下载的层数，默认 3，可选 1–32 |
| `--chunk-mb` | 每块 MiB 数，默认 2，可选 1–32 |
| `--limit-rate` | 所有镜像层共用的每秒字节预算。K、M、G 按 1024 进位 |
| `--timeout` | 整条命令的时限，默认不设总时限 |
| `--reuse-local` | `auto`、`docker`、`podman` 或 `off`。默认自动检测 |
| `--no-cache` | 使用临时目录，退出后清除，仍允许本机引擎复用 |
| `--progress` | `auto` 自动适应终端，`plain` 逐行输出，`tty` 动态刷新 |
| `-q` / `--quiet` | 隐藏进度和汇总 |
| `-v` / `--verbose` | 显示镜像源选择与回退原因 |

Docker 归档可以按 `rootfs.diff_ids` 复用本机镜像层。OCI 归档需要保留清单指定的字节，因此只复用经过摘要验证的原始缓存。Docker 格式转换为 OCI 清单时媒体类型会变化，清单摘要也会随之改变。

## 中断与缓存

按 Ctrl+C 后重新运行原命令。支持 Range 的源可续传已完成的块，保持相同的缓存目录、层摘要和分块大小即可。小层、整层回退和 `--no-cache` 不保留断点。镜像层最终通过 SHA256 校验后才进入缓存。

```bash
ocijet cache ls       # 查看完整层、未完成文件及占用
ocijet cache verify   # 校验完整层，移除损坏文件，下次拉取时重新下载
ocijet cache clean    # 删除层缓存和断点，保留配置和测速结果
```

维护命令支持 `--config FILE`。拉取期间独占维护会提示缓存忙，请在导出结束后重试。

## 常见问题

- **镜像源慢或不可达**　运行 `ocijet probe --registry docker.io`。它检查 Registry 接口的可达性与延迟。用 `--json` 获取结构化输出，或用 `--no-cf` 跳过 Cloudflare 测速。
- **进度长时间不动**　读取镜像层时连续 20 秒没有数据会终止这次传输并尝试回退。用 `-v` 查看原因。遇到 429 会优先尝试其他源。
- **摘要不符**　检查固定摘要是否正确，改用可信上游复核。普通标签由最先通过校验的源解析，可能随时间改变。
- **没有可用的容器引擎**　检查 `docker info` 或 `podman info`，也可以用 `-o` 先保存文件。
- **离线包只有镜像 ID**　只给出摘要的引用没有标签。需要标签时可以使用 `仓库:标签@sha256:完整摘要`。
