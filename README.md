# freshrss-litestream-pass

> **当前状态：实验性实现 / 不适合生产部署。** `cmd/freshrss-manager` 已接入 FreshRSS、Litestream、S3 配置归档、迁移/恢复、健康检查和进程生命周期，但尚未执行 Docker 构建、真实 S3 E2E、无卷冷启动或 PaaS 验收。不要将它作为真实数据的唯一副本，也不要直接部署到生产。

目标是以无持久卷的 FreshRSS 容器运行 SQLite，由 Litestream 复制到私有 S3 兼容存储，并由 Go 管理程序处理配置/扩展归档和冷启动恢复。详细决策、数据布局、风险和计划见 [`DESIGN.md`](DESIGN.md)。本项目不是 FreshRSS 官方项目。

## 目标约束

- FreshRSS 固定为官方 Debian 多架构镜像 `freshrss/freshrss:1.31.0`（当前锁定 manifest digest `sha256:31b0acfcb8e11600aa6ce697ff8d9d7ea620c85d766e5e764f487b433d20d066`）；Litestream 固定为 v0.5.21。
- 计划支持 `linux/amd64` 和 `linux/arm64`。构建按目标架构下载 Litestream 官方 release，检查 `checksums.txt` 完整结构及唯一匹配项后再验 SHA-256；Go manager 通过 Go build stage 复制，不携带工具链。
- 同一 S3 前缀只允许单写入实例。部署更新前先停旧容器，不得滚动/并行启动。
- 目标同步周期 3 小时、配置检查周期 15 分钟；这不是 RPO 保证，S3 中断可能造成更长的数据损失窗口。

## 配置和本地 compose

复制模板后编辑：

```sh
cp .env.example .env
# 编辑 .env：使用私有 bucket、独立前缀及最小权限凭据
```

`.env.example` 只有占位值。生产凭据应使用平台 Secret，不要提交 `.env`。`compose.yaml` 没有任何数据卷，端口默认仅绑定 `127.0.0.1`；请只在 manager 集成完成后用于试验，并通过受控反向代理暴露服务。容器休眠会暂停抓取、复制和清理。

模式说明：

- `restore`（默认）：只能恢复已初始化的正式实例，不会自动改为安装或从 bootstrap 回退。
- `migrate`：显式导入 `bootstrap/` 中的旧实例数据。
- `install`：仅在 S3 前缀为空且提供不少于 24 位的 `INSTALL_TOKEN` 时开放官方 Web 向导；来源 IP 必须位于私网 CIDR，首次访问使用 `/i/?install_token=<INSTALL_TOKEN>` 换取 HttpOnly 会话 Cookie。平台若隐藏源 IP，安装模式会拒绝访问。

S3 Endpoint 填 HTTPS origin，不含桶名、路径、查询参数或凭据。`S3_PREFIX` 必须为当前实例专用非空前缀。`CRON_MIN=''` 可关闭官方抓取调度。

## 迁移和恢复提示

迁移前停止旧实例的 Web、Cron 和其他写入者，SQLite 必须用一致性备份（如 SQLite `.backup`）生成快照，不能热拷贝主库文件或删除 WAL。按 [`DESIGN.md` 第 5 节](DESIGN.md#5-启动与初始化) 的结构上传 `bootstrap/data/` 与 `bootstrap/extensions/`。登录、订阅、收藏及冷启动恢复验收后，再手动清理迁移源。

Litestream 副本与配置归档是两类独立对象；不要将普通 SQLite 文件放入 Litestream 前缀，也不要用通用生命周期规则清理 LTX 对象。扩展是可执行 PHP 代码，应仅从可信来源导入。完整人工恢复步骤见 [`DESIGN.md` 第 10 节](DESIGN.md#10-手动恢复到历史时间点)。

## 开发和 CI

```sh
go test ./...
```

GitHub Actions 对 push/PR 执行 Go 测试；`release.yml` 仅在推送 `v*` tag 后尝试发布 GHCR `linux/amd64`、`linux/arm64` 镜像。Action 使用固定 commit SHA；发布权限仅 `contents: read` 和发布 job 的 `packages: write`，登录仅使用 `GITHUB_TOKEN`。镜像同时记录版本 tag、`sha-<commit>` tag 和不可变 digest；本说明不代表已验证发布成功。

Dockerfile 语法可用 Docker BuildKit 检查，例如：

```sh
docker build --check .
```

当前环境没有 Docker CLI，因此未运行该命令或实际镜像构建。仓库本地 Go 测试不应配置真实 S3；**未进行真实 S3 E2E、PaaS 部署、多架构容器启动、无卷冷启动或功能完整性验证**。不要以编译/静态检查代替这些验证，也不要把当前项目用于唯一数据副本。

## 当前限制

- 未验证 Litestream v0.5.21 配置在容器中的实际行为，也未对真实 S3 兼容服务进行端到端验证。
- 未执行 Docker 构建、双架构容器启动、无卷冷启动、Web 安装、迁移和 PaaS 部署验收。
- 安装模式要求受信任源 IP 和 `INSTALL_TOKEN`；PaaS 如果不能传递真实客户端 IP，安装会拒绝访问。安装 query token 可能被入口代理记录，安装完成后应立即清理。
- SQLite 与配置归档分开提交，三小时同步只是目标值，不能承诺严格 RPO。强制销毁可能丢失尚未上传的数据。
- 依赖固定的 FreshRSS 1.31.0 和 Litestream v0.5.21；恢复时拒绝不匹配的 FreshRSS 版本。

部署步骤、FreshRSS 入口风险和验收范围见 [`docs/deployment.md`](docs/deployment.md)。中文设计文档记录的是目标和实现约定，真实部署前必须完成集成测试。
