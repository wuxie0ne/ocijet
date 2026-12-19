![ocijet](docs/assets/ocijet.svg)

**在 Linux 上并发拉取容器镜像，直接导入 Docker、Podman，或打包带走。**

[下载二进制](https://github.com/wuxie0ne/ocijet/releases) · [使用指南](docs/usage.md) · [配置与隐私](docs/configuration.md) · [更新记录](CHANGELOG.md) · [参与开发](CONTRIBUTING.md) · [MIT 许可证](LICENSE)

ocijet 是一个独立的 Go 命令行工具，无需修改 Docker 配置。它能从多个镜像源并行下载，复用本机已有的层。大文件传输中断后，重新执行同一条命令即可续传。

## 安装

从 [Releases](https://github.com/wuxie0ne/ocijet/releases) 下载适合 Linux 的 `amd64` 或 `arm64` 压缩包及 `SHA256SUMS.txt`。在只放了这两个文件的目录中运行

```bash
sha256sum --check --ignore-missing SHA256SUMS.txt &&
  tar -xzf ocijet-*-linux-*.tar.gz &&
  install -Dm755 ocijet "$HOME/.local/bin/ocijet"
```

确保 `~/.local/bin` 在 `PATH` 中。运行 `ocijet version` 检查版本，以下示例适用于 v0.2.0。也可以[从当前源码构建](CONTRIBUTING.md)。

## 上手

```bash
# 自动选择 Docker 或 Podman 并导入
ocijet pull nginx:alpine --load

# 在电脑上为另一台 ARM64 机器准备离线包
ocijet pull nginx:alpine redis:7 --platform linux/arm64 -o bundle.tar

# 保留熟悉的管道用法
ocijet pull alpine:3.20 | docker load
```

![终端示例，两个镜像层正在并发下载，第三层命中缓存](docs/assets/pull.svg)

导出文件无需安装容器引擎。用 `ocijet inspect nginx:alpine` 先看平台和下载大小，用 `ocijet probe` 检查镜像源。

> 默认会向公共镜像源查询镜像名。拉取私有镜像请先阅读[私有仓库认证](docs/configuration.md#私有仓库认证)。需要固定内容时，请使用可信来源提供的完整 `@sha256` 摘要。

[更多用法与故障排查](docs/usage.md) · [自定义镜像源](docs/configuration.md#镜像源) · [反馈问题](https://github.com/wuxie0ne/ocijet/issues)
