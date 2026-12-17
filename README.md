# freshrss-litestream-pass

> **v1.0.1** 修复迁移时的目录替换和部分 S3 服务拒绝条件写入的问题。B2 的降级路径通过本地 HTTP 模拟测试，尚未在真实 B2 桶中验证。

此前的 `v0.1.0-alpha.6` 已在 Debian 13、Docker 和单节点 Garage S3 上完成首次 FreshRSS Web 安装、Litestream 复制、配置归档和删除容器后的无卷冷启动恢复。该验证只覆盖单机 Garage 集成，不代表已验证 AWS S3、其他 S3 服务、长期负载、故障切换或生产级高可用。上线前请先用可丢弃数据完成自己的验收，不要将它作为数据的唯一副本。

目标是以无持久卷的 FreshRSS 容器运行 SQLite，由 Litestream 复制到私有 S3 兼容存储，并由 Go 管理程序处理配置/扩展归档和冷启动恢复。详细决策、数据布局、风险和计划见 [`DESIGN.md`](DESIGN.md)。本项目不是 FreshRSS 官方项目。

## 目标约束

- FreshRSS 固定为官方 Debian 多架构镜像 `freshrss/freshrss:1.31.0`（当前锁定 manifest digest `sha256:31b0acfcb8e11600aa6ce697ff8d9d7ea620c85d766e5e764f487b433d20d066`）；Litestream 固定为 v0.5.21。
- 计划支持 `linux/amd64` 和 `linux/arm64`。构建按目标架构下载 Litestream 官方 release，检查 `checksums.txt` 完整结构及唯一匹配项后再验 SHA-256；Go manager 通过 Go build stage 复制，不携带工具链。
- 同一 S3 前缀只允许单写入实例。部署更新前先停旧容器，不得滚动/并行启动。
- 默认 Litestream 同步周期为 3 小时、配置检查周期为 15 分钟；测试时为了缩短验证时间将周期临时调短。这些周期不是 RPO 保证，S3 中断或强制销毁可能扩大数据损失窗口。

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

管理程序写入初始化标记和配置归档时优先使用 `If-None-Match: *`。若 Backblaze B2 等服务返回 `NotImplemented` 或 HTTP 501，程序会调用 `HeadObject`，确认对象不存在后再执行普通 `PutObject`。需要允许查询对象。对象已存在或无权查询时停止写入。两次请求不具备原子性，请确保同一前缀只有一个写入者。此兼容逻辑不改变 Litestream 自身的请求。

## 迁移和恢复提示

迁移前停止旧实例的 Web、Cron 和其他写入者，SQLite 必须用一致性备份（如 SQLite `.backup`）生成快照，不能热拷贝主库文件或删除 WAL。按 [`DESIGN.md` 第 5 节](DESIGN.md#5-启动与初始化) 的结构上传 `bootstrap/data/` 与 `bootstrap/extensions/`。登录、订阅、收藏及冷启动恢复验收后，再手动清理迁移源。

Litestream 副本与配置归档是两类独立对象；不要将普通 SQLite 文件放入 Litestream 前缀，也不要用通用生命周期规则清理 LTX 对象。扩展是可执行 PHP 代码，应仅从可信来源导入。完整人工恢复步骤见 [`DESIGN.md` 第 10 节](DESIGN.md#10-手动恢复到历史时间点)。

## 开发和 CI

```sh
go test ./...
```

GitHub Actions 对 push/PR 执行 Go 测试；`release.yml` 在推送 `v*` tag 后构建并发布 GHCR `linux/amd64`、`linux/arm64` 镜像。Action 使用固定 commit SHA；发布权限仅 `contents: read` 和发布 job 的 `packages: write`，登录仅使用 `GITHUB_TOKEN`。镜像同时带有版本 tag、`sha-<commit>` tag 和不可变 digest。`v1.0.1` 的构建结果以对应 GitHub Actions run 和 GHCR digest 为准。

Dockerfile 语法可用 Docker BuildKit 检查，例如：

```sh
docker build --check .
```

开发环境没有 Docker CLI；多架构镜像通过 GitHub Actions Buildx 构建。服务器集成测试使用专用 Garage bucket 和测试前缀，验证过安装、首次上传、容器删除后恢复、健康检查以及测试数据清理。**尚未使用外部 AWS S3/其他托管 S3 服务验证，也未做长时间压力、S3 断网/断电、任意时点恢复或高可用测试。** 不要把单机 Garage 或单台服务器上的副本视作异机备份。

## 当前限制

- 已在单节点 Garage S3 上验证 Litestream 上传和无卷恢复；尚未验证 AWS S3 或其他托管 S3 服务。
- amd64/arm64 镜像由 Buildx workflow 成功构建并发布；服务器实测运行的是 amd64。尚未在 ARM 服务器做容器启动验收。
- 安装模式要求受信任源 IP 和 `INSTALL_TOKEN`；PaaS 如果不能传递真实客户端 IP，安装会拒绝访问。安装 query token 可能被入口代理记录，安装完成后应立即清理。
- SQLite 与配置归档分开提交，三小时同步只是目标值，不能承诺严格 RPO。强制销毁可能丢失尚未上传的数据。Garage 与 FreshRSS 同机时，服务器或磁盘损坏会同时影响数据库和副本。
- 依赖固定的 FreshRSS 1.31.0 和 Litestream v0.5.21；恢复时拒绝不匹配的 FreshRSS 版本。

部署步骤、FreshRSS 入口风险和验收范围见 [`docs/deployment.md`](docs/deployment.md)。中文设计文档记录的是目标和实现约定，真实部署前必须完成集成测试。
