# 部署与发布说明（实验性）

> **状态：不可用于生产。** Manager 已接入主要运行流程，Go 单元测试、race 测试和 vet 已通过，但尚未执行 Docker 构建、真实 S3 E2E、无卷冷启动、PaaS 部署或双架构容器验收。不要用该镜像承载真实 FreshRSS 数据，也不要把本文的静态检查结果当成端到端验收。

## 固定版本与源码核对

- FreshRSS：`freshrss/freshrss:1.31.0`，Dockerfile 锁定官方多架构 manifest digest `sha256:31b0acfcb8e11600aa6ce697ff8d9d7ea620c85d766e5e764f487b433d20d066`。
- Litestream：v0.5.21，按 Docker target 下载官方发布 tarball，并先校验官方 `checksums.txt` 的固定 SHA-256，再校验对应的 amd64 (`x86_64`) 或 arm64 (`arm64`) 二进制。
- Go manager：只应从 `manager-build` stage 复制静态二进制；运行镜像不携带 Go toolchain。
- 目标架构：`linux/amd64`、`linux/arm64`。Docker 的 amd64 名称与 Litestream 发布资产的 `x86_64` 名称不同，Dockerfile 已显式映射。

FreshRSS 1.31.0 的官方 Docker 入口脚本在 `./Docker/entrypoint.sh` 中会：设置时区和 PHP 配置、修改 Apache 监听配置、在 `CRON_MIN` 非空时将进程环境写入 `/var/www/FreshRSS/Docker/env.txt`、执行 `access-permissions.sh`/`prepare.php`，并可根据 `FRESHRSS_INSTALL`/`FRESHRSS_USER` 自动安装或建用户，最后 `exec "$@"`。官方 CMD 另外启动 cron 和前台 Apache。

因此本项目**不能**简单保留官方 `ENTRYPOINT`/`CMD`：这样会在恢复之前启动 Web/cron，并可能将 S3 凭据写入 `env.txt`。预期的 manager 集成必须：

1. 先校验远端状态并在隔离目录恢复配置和 SQLite；
2. 明确清除 `FRESHRSS_INSTALL`、`FRESHRSS_USER`，使用环境白名单启动上游准备脚本；
3. 只启动一个 Apache、一个 cron 调度器和一个 Litestream；
4. 将 Apache 绑定到容器内回环地址，由 manager 代理 `$PORT`，并正确处理 `/i/`、`/api/`、静态资源和外部 URL；
5. 在收到 SIGTERM 时先停止流量和调度，再执行 Litestream `sync -wait`、配置归档和子进程回收。

这些流程已写入 manager，但仍需要 Docker 和隔离 S3 环境验证。任何远端状态不明确、恢复失败或初始化提交失败都会进入 fail-closed 维护状态。

## 本地 compose 示例

```sh
cp .env.example .env
# 编辑 .env：使用专门的测试 bucket 和从未使用过的 S3_PREFIX
docker compose config
docker compose build
```

`compose.yaml` 不挂载卷、不自动重启，默认只在 `127.0.0.1` 发布端口。它只是 manager 集成完成后的开发/集成示例，不是持久化服务。一个 S3 前缀同时只能有一个写入者；不要使用 `--scale`，不要滚动重叠部署。生产凭据应由 PaaS Secret 注入，不应提交 `.env`。

### 模式

- `INIT_MODE=restore`：默认。只恢复带有效 `initialized.json`、配置归档和 Litestream 副本的正式实例；恢复失败不能转为安装。
- `INIT_MODE=migrate`：明确选择后，从 `bootstrap/data/` 和 `bootstrap/extensions/` 迁移旧实例。旧实例必须先停止所有写入者，并用 SQLite `.backup` 等一致性快照处理 WAL。
- `INIT_MODE=install`：明确选择后才开放官方 Web 向导。安装入口应限制为部署者可访问；完成安装、验证 SQLite 和首次远端提交前不能开放正常流量。

正式部署前必须验证：无卷冷启动、S3 无权限、网络中断、Litestream 重启、归档损坏回退、扩展导入、SIGTERM 最终同步以及两个目标架构的探针和代理行为。当前均未完成。

## S3 与数据边界

使用私有 bucket、HTTPS 和实例专属 `S3_PREFIX`。`S3_ENDPOINT` 是不含桶名、对象路径、查询参数或凭据的 HTTPS origin。Litestream 使用 `<prefix>/litestream/`，配置归档使用 `<prefix>/backups/`；两者不要使用通用生命周期规则互相清理。保留 `bootstrap/` 与 `imports/` 供人工迁移/导入，验收前不要删除。

Litestream 固定 v0.5.21，配置常规同步 3 小时、快照/保留目标 24 小时，并设置 `max-sync-ltx-files: 0`，令后台 monitor 每轮上传所有待处理 L0 文件。配置归档每 15 分钟检查且保留最近 3 份。后台合并和清理仍会产生额外 S3 请求，需实测空闲、持续写入和断网追平状态。以上不是 RPO 保证；断电、强制销毁或 S3 中断可能造成更长的数据损失。无持久卷意味着未上传的本地写入随容器销毁而丢失。

## Actions 发布约定

- `test.yml`：push/PR 运行 `go test ./...`。
- `release.yml`：只有 `v*` push tag 触发，buildx 构建 `linux/amd64,linux/arm64` 并推送 GHCR。
- 使用 `GITHUB_TOKEN` 登录，发布 job 只有 `packages: write`（另有 `contents: read`）；不读取 `GH_TOKEN`，不使用个人 PAT。
- 镜像名由 `${{ github.repository }}` 转小写，写入版本 tag、`sha-<git commit>` tag，并在 job summary 记录 digest。
- 所有第三方 Actions 均固定到 commit SHA。工作流不会创建或推送 Git tag。

本次任务只做静态检查和有限的发布配置检查，不实际推送 GHCR，不创建/推送 tag，也不运行云端构建。

## 提交前检查

在有 Docker CLI 的环境中执行：

```sh
actionlint .github/workflows/*.yml
docker build --check .
docker compose config
go test ./...
go test -race ./...
go vet ./...
```

当前环境已通过 Go 单元测试、race 测试和 vet，但没有 Docker CLI，因此未执行镜像构建。仍需在隔离 S3 前缀完成迁移、安装、冷启动、归档回退、Litestream 重启、SIGTERM 最终同步和两种架构验收。不要把 Go 测试结果误报为 Docker、PaaS 或真实 S3 验收。
