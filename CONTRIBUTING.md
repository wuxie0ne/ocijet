# 参与开发

感谢你试用 ocijet。欢迎提交复现步骤、测试用例或小范围的修复。

## 本地构建

使用 Linux 和 Go 1.24 或更高版本。项目只依赖 Go 标准库。

```bash
go build -o ocijet ./cmd/ocijet
./ocijet version
./ocijet pull --help
```

如需静态二进制，可运行 `make build`。用 `make build-all` 交叉编译 Linux amd64 和 arm64，产物位于 `bin/`。`make package` 生成两个发布压缩包和校验清单，放在 `bin/release/`。使用 mise 时可运行 `mise install`、`mise run check` 和 `mise run build-all`。

## 提交前检查

```bash
gofmt -w cmd internal
make check
```

`make check` 检查格式，执行 `go vet ./...` 和 `go test -race ./...`。竞态检测需要启用 CGO 并安装 C 编译器。测试使用本地 HTTP 服务、临时目录和模拟加载器，无需访问公网或启动 Docker。

- 改动下载调度时，请覆盖取消、重试及并发场景。改动归档时，请检查层顺序、摘要和重复层。
- 保持二进制归档与诊断日志分流。可用 `ocijet pull IMAGE > image.tar` 检查标准输出。
- 反馈问题时请提供 `ocijet version`、系统架构、已脱敏的命令和错误信息。请勿提交登录文件、内部地址、签名下载链接、真实镜像包或个人配置。

[返回首页](README.md)
