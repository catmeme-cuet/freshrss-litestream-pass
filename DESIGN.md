# freshrss-litestream-pass 技术设计

本文定义单用户 FreshRSS 镜像的运行方式、存储格式、恢复步骤和验收条件。当前交付物仅为设计文档。文中的变量、路径和接口是拟实现的约定，尚未构建镜像或验证真实 S3 环境。GitHub Actions 工作流待提供。

## 已确认的设计决策

`freshrss-litestream-pass` 面向个人使用，优先减少需要维护的服务。FreshRSS 读写容器本地的 SQLite，Litestream 把增量复制到私有 S3，Go 管理程序另存配置和扩展。容器重建时，两部分都恢复成功后才能开始正常服务。

下表按主题汇总 38 项决策。编号对应设计讨论中的原问题，内容采用最后确认的选择。

| 主题 | 已确认的选择 | 取舍与边界 |
|---|---|---|
| 部署（Q1、Q2、Q6） | 通用 Docker PaaS，单用户、单实例、无持久卷。支持自定义 S3 端点、区域、前缀和寻址方式 | 允许发布时短暂停机。先停旧容器再启动新容器，避免两个实例写入同一副本 |
| 数据库（Q3、Q4、Q12、Q17） | Litestream 每 3 小时常规同步，历史保留目标为 24 小时。省去独立的每日 SQLite 备份 | 个人使用可接受丢失约一天的变更。长时间断网时实际损失可能更大。延长同步间隔也不保证请求费同比下降 |
| 配置归档（Q15、Q18、Q19、Q23） | 每 15 分钟本地检查，有变化才上传。保留最近 3 份有效归档，包含配置、扩展代码及数据、图标、Fever 和 WebSub 状态 | 不备份登录令牌，重建后可能需要重新登录。使用私有桶，不做客户端加密。归档含 PHP 代码，须限制写入权限 |
| 旧实例迁移（Q8、Q9、Q20、Q27） | 将 `data/` 和 `extensions/` 按原目录上传到 `bootstrap/`，主库使用一致性快照。自动识别原用户名 | 迁移前无需打包。验收后手动删除迁移源，正式恢复失败时不自动回到旧数据 |
| 安装与设置（Q5、Q10、Q28、Q34） | 默认 `restore`，迁移显式选 `migrate`，新装显式选 `install` 并使用官方 Web 向导创建账号 | 保留原账号、`salt` 和 Web 设置，仅用 `BASE_URL` 等明确指定的部署参数覆盖对应项。恢复失败不触发安装 |
| 扩展（Q7、Q11、Q29） | 以 S3 中的配置归档恢复第三方扩展。新增或升级时上传到 `imports/extensions/`，重启导入 | 更新扩展无需重建镜像。导入成功后将扩展代码与数据一起备份 |
| 抓取（Q16） | Cron 每 15 分钟检查订阅源 | 每个源还要满足自身 TTL。抓取调度与数据库同步各自运行 |
| 启动失败（Q13、Q21、Q22） | 最新配置损坏时依次尝试较早的有效归档。启动失败后退避重试 5 次，仍失败则进入 HTTP 503 维护模式 | 保留现场，人工排查后重启。回退配置时数据库仍取最新可用副本 |
| 运行故障与观察（Q14、Q30） | S3 故障期间继续本地读写并后台重试。提供存活和就绪探针，详细状态写入容器日志 | 无独立管理后台。积压期间应保留当前容器，避免销毁尚未上传的写入 |
| 历史恢复（Q35、Q36） | 不提供指定历史配置版本的参数。SQLite 时间点恢复按第 10 节手动使用 Litestream CLI | 在新前缀验证恢复结果，保留原副本供核对 |
| 镜像（Q24、Q25、Q26、Q31） | 继承官方 FreshRSS Debian 镜像，Go 管理进程和备份。固定 FreshRSS 与 Litestream 版本，支持 `linux/amd64` 和 `linux/arm64` | 通过重新构建镜像升级，首次迁移与升级分开进行 |
| 交付（Q32、Q33、Q37、Q38） | 独立项目 `freshrss-litestream-pass`，计划提供源码、部署示例和中文文档。发布版本 Tag 时由 GitHub Actions 构建并推送至 GHCR | 当前只交付技术设计，工作流待提供，尚未进入开发或发布阶段 |

## 1. 运行边界

在一个常驻 Docker 容器里运行官方 Debian 版 FreshRSS、SQLite、Litestream 和一个 Go 管理程序。容器使用本地临时磁盘，不挂载持久卷、宿主机目录或 S3 文件系统。外部只依赖私有 S3 兼容存储。保留官方 Web 设置、订阅刷新和第三方扩展，不维护 FreshRSS 源码分支。

同一 `S3_BUCKET` 和 `S3_PREFIX` 同时只允许一个写入实例。平台必须关闭自动扩容，部署时先停旧容器，再启动新容器。即使副本数设为 1，也要检查发布过程中会不会临时启动第二个实例。项目不提供分布式锁。休眠会暂停抓取、同步和清理。

| 数据或任务 | 默认策略 | 对使用者的影响 |
|---|---|---|
| SQLite | 每 3 小时常规复制，正常退出前再同步 | 断电或强制销毁会丢失未上传的订阅、收藏和阅读状态 |
| Litestream 快照 | 间隔 24 小时，历史保留目标 24 小时 | 实际可恢复点取决于已上传的数据、快照和清理情况 |
| 配置、扩展和附属文件 | 每 15 分钟本地检查，有变化才上传，保留最近 3 份有效归档 | 3 份对应 3 次不同内容，可能集中在一天内 |
| 自动刷新 | 每 15 分钟运行一次官方任务 | 各源还受自身 TTL、缓存和刷新锁限制 |
| 登录令牌 | 不持久化 | 容器重建后浏览器可能需要重新登录 |

同步间隔是调度目标。S3 不可用时继续本地读写，丢失窗口可能超过一天。配置归档和 SQLite 副本分别提交，不保证同一时刻的一致性。没有每日独立 SQLite 全量包，也没有跨存储服务的第二份副本。重要升级前建议单独保留可还原的数据副本。

## 2. 进程和请求路径

```text
PaaS HTTPS 入口
       |
       v
Go Manager (PID 1, 0.0.0.0:$PORT)
  |-- /health/live, /health/ready, 维护响应
  |-- 转发应用请求 --> Apache (仅容器内可达) --> FreshRSS / PHP
  |-- 管理 Cron --> app/actualize_script.php ---------+
  |                                                 |
  |                      FreshRSS 本地 data/ 和 extensions/
  |                         |                      |
  |                  用户 db.sqlite           配置和扩展文件
  |                         |                      |
  |-- 管理 Litestream ------+                      |
  |         |                                      |
  |         +--> S3 litestream/                    |
  +-- AWS SDK for Go v2 <--------------------------+
            +--> S3 backups/、初始化元数据、导入目录
```

管理程序负责信号转发、子进程退出回收、启动顺序、S3 文件操作和健康检查。复用官方入口脚本的目录准备、权限、Apache 和 Cron 配置逻辑。运行阶段只允许一个调度器启动 Cron。禁止默认启动命令和管理程序各启动一次。

本设计建议 Go 监听平台分配的唯一公开端口，Apache 使用独立回环端口。代理保留正确的外部域名、协议、路径和流式响应，兼容 `/i/`、`/api/`、订阅导入与静态资源。由平台终止 HTTPS，按实际入口配置受信任代理。只向外暴露 FreshRSS 的 `p/` 和健康检查，不公开 `data/`、管理文件或 Litestream 控制接口。

官方入口在启用 Cron 时会把环境写入 `Docker/env.txt`。管理程序必须以明确的环境变量清单启动 Apache、PHP 和 Cron，避免向它们传入 S3 密钥。清除 `FRESHRSS_INSTALL` 和 `FRESHRSS_USER`，防止官方 CLI 自动安装。保留官方容器的应用内升级禁用设置。

## 3. 部署参数

以下是本项目对外提供的变量。管理程序负责校验并转换成 FreshRSS、AWS SDK 和 Litestream 各自的配置。所有时长使用 `15m`、`3h`、`24h` 这类写法。生产凭据由 PaaS Secret 注入，示例只含占位值。

```dotenv
S3_ENDPOINT=https://s3.example.com
S3_BUCKET=my-private-bucket
S3_PREFIX=freshrss
S3_REGION=us-east-1
S3_FORCE_PATH_STYLE=true
AWS_ACCESS_KEY_ID=<access-key>
AWS_SECRET_ACCESS_KEY=<secret-key>
INIT_MODE=migrate
BASE_URL=https://rss.example.com/
```

| 参数 | 默认值 | 用途 |
|---|---|---|
| `S3_BUCKET` | 必填 | 私有存储桶名称 |
| `S3_ENDPOINT` | AWS 默认端点 | 自定义 S3 服务填写 HTTPS 地址，不带桶名和对象路径 |
| `S3_REGION` | `us-east-1` | 按服务商要求设置签名区域 |
| `S3_PREFIX` | `freshrss` | 实例专属前缀，去掉首尾斜杠，禁止空值和父目录段 |
| `S3_FORCE_PATH_STYLE` | `true` | 按服务商要求切换路径式或虚拟主机式寻址 |
| `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY` | 静态凭据模式下必填 | Go 和 Litestream 使用相同的存储身份 |
| `INIT_MODE` | `restore` | `restore` 日常恢复、`migrate` 导入旧实例、`install` 官方 Web 安装 |
| `BASE_URL` | 空 | 非空时覆盖 FreshRSS 的外部 URL，空值保留现有配置 |
| `TZ` | `Asia/Shanghai` | 应用和 Cron 时区，S3 元数据时间统一使用 UTC |
| `CRON_MIN` | `*/15` | 官方 Cron 分钟字段，显式空值关闭调度 |
| `PORT` | `8080` | 管理程序监听的 HTTP 端口 |
| `LITESTREAM_SYNC_INTERVAL` | `3h` | 常规远端复制间隔 |
| `LITESTREAM_SNAPSHOT_INTERVAL` | `24h` | 完整快照目标间隔 |
| `LITESTREAM_RETENTION` | `24h` | Litestream 时间保留目标 |
| `BACKUP_CHECK_INTERVAL` | `15m` | 本地文件内容检查间隔 |
| `BACKUP_RETENTION` | `3` | 保留的有效配置归档数，必须大于零 |
| `RESTORE_RETRIES` | `5` | 首次尝试失败后的额外重试次数 |
| `RESTORE_RETRY_INTERVAL` | `5s` | 首次退避等待时间，后续逐次翻倍 |
| `LOG_LEVEL` | `info` | 管理程序日志级别 |

用户名从 `data/config.php` 的 `default_user` 读取。全新安装由 Web 向导创建账号，无需管理员密码环境变量。日常启动删除 `INIT_MODE` 或设为 `restore`。不提供指定历史配置版本的环境变量。除明确的部署参数外，保留用户在 Web 界面修改的配置，尤其保留原 `salt`、密码哈希和 API 设置。

## 4. 存储布局和备份范围

下图以 `S3_PREFIX=freshrss`、用户名 `zen` 为例。S3 中的目录均表示对象键前缀。用户只需准备 `bootstrap/` 或通过浏览器安装，正式副本由程序建立。

```text
freshrss/
├── initialized.json
├── bootstrap/
│   ├── data/
│   │   ├── config.php
│   │   ├── applied_migrations.txt
│   │   ├── users/zen/config.php
│   │   ├── users/zen/db.sqlite
│   │   └── ...
│   └── extensions/
├── litestream/                         # 仅 Litestream 管理
├── backups/
│   ├── <backup-id>.tar.gz              # 配置和扩展
│   └── <backup-id>.json                # 对应的完成清单
└── imports/
    └── extensions/
        └── xExtension-Example/
```

`initialized.json` 表示首次远端验证已完成，包含格式版本、实例标识、初始化时间、用户名、FreshRSS 初始版本和副本相对路径。只在首次成功后创建，不用它记录最新配置归档。这样日常清理旧备份不会让初始化标记失效。标记与实际前缀、用户或副本不匹配时，停止启动。

以下路径均相对容器中的 `/var/www/FreshRSS/`。配置归档保留原始相对路径，代码和状态文件一起恢复。

| 路径 | 处理方式 |
|---|---|
| `data/users/<user>/db.sqlite` | 唯一业务数据库。迁移时导入，日常只交给 Litestream |
| `data/config.php`、`data/users/<user>/config.php` | 必需。包含系统配置、账号及用户设置 |
| `data/applied_migrations.txt` | 必需的安装标记。允许文件为空 |
| `extensions/`、`data/extensions-data/` | 备份第三方扩展代码和数据。核心扩展随镜像提供 |
| `data/favicons/`、`data/fever/`、`data/PubSubHubbub/` | 备份图标、Fever API 映射和 WebSub 状态，包含必要的隐藏文件 |
| 其他 `data/` 自定义文件 | 默认保留，例如 `force-https.txt` 和自定义设置 |
| `p/i/.htaccess`、`p/api/.htaccess` 等应用代码目录外的 Apache 自定义文件 | 不属于配置归档；迁移时应单独保存并按版本手动部署，本项目不会覆盖镜像内 `.htaccess` |
| `data/cache/`、`data/Retry-After/`、`data/tokens/`、用户及系统日志 | 排除。恢复时由官方准备流程建立所需空目录 |
| 主库的 `-wal`、`-shm`、`-journal`，Litestream 工作目录，FreshRSS 数据库导出和定时归档 | 排除，避免主库副本混入配置包或重复备份 |

排除规则按路径匹配，不能简单忽略所有隐藏文件或所有 `.sqlite` 后缀。若扩展维护自己的活跃数据库，普通文件打包未必能保证它的一致性。这类扩展需单独验证后再使用。

## 5. 启动与初始化

管理程序先启动健康检查，再校验参数和本地可用空间。访问 S3 时分别处理对象确实不存在、鉴权失败、网络超时和服务异常。只在成功列举前缀并确认没有正式数据时允许初始化。没有读权限不能当成空桶。

| 远端状态 | `restore` | `migrate` | `install` |
|---|---|---|---|
| 有有效初始化标记和正式数据 | 正常恢复 | 正常恢复，不重复导入 | 正常恢复，不再开放安装向导 |
| 无正式数据，已有 `bootstrap/` | 停止并报告缺少正式数据 | 校验后迁移 | 阻止误装，提示使用迁移模式 |
| 无正式数据，无迁移源 | 停止并报告 | 停止并报告缺少迁移源 | 启动受限 Web 安装 |
| 无标记但已有正式对象，或标记与数据冲突 | 保护现场 | 保护现场 | 保护现场 |
| 无法确认远端状态 | 退避重试 | 退避重试 | 退避重试 |

如果当前容器在初始化过程中遇到临时网络错误，可在同一初始化任务内重试尚未确认的步骤。若容器已销毁，新实例看到未完成的正式数据，进入维护流程，禁止自动清空或覆盖。人工处理可以选择新前缀重新迁移，保留旧现场。

### 5.1 迁移已有 SQLite 实例

1. 选择与旧实例相同的 FreshRSS 版本，记录版本及实际用户名。停掉旧 Web 服务、Cron 和其他写入进程，直到迁移验收完成。保留原目录作为回退来源。
2. 在旧主机或离线副本上，用 SQLite 的一致性备份生成一份独立数据库。以下示例从 FreshRSS 根目录执行，输出路径应当全新且不在上传目录内。

   ```sh
   sqlite3 data/users/zen/db.sqlite ".backup '/tmp/freshrss-migration.sqlite'"
   sqlite3 -readonly /tmp/freshrss-migration.sqlite 'PRAGMA integrity_check;'
   ```

   预期输出为 `ok`。源库的 WAL 里可能有已提交事务，不能只热拷贝主文件，也不要手动删除旧库的 WAL。
3. 用 S3 客户端将 `data/` 和 `extensions/` 按原结构放入 `bootstrap/`。排除原主库及其工作文件，把上一步的快照上传为 `bootstrap/data/users/zen/db.sqlite`。无需自己写打包脚本。确认所有对象上传完毕后再启动容器。
4. 设置 `INIT_MODE=migrate`，根据域名设置 `BASE_URL`。管理程序下载到隔离的临时目录，校验配置、安装标记、用户和数据库。用户列表忽略内部目录 `_`，只允许一个与 `default_user` 一致的真实用户。检查数据库类型为 SQLite、数据库完整、FreshRSS 表可读。禁止通过创建空库来探测文件是否存在。
5. 执行第 5.3 节的首次提交。登录后核对订阅数、收藏、阅读状态、图标和扩展。切回 `restore` 模式并用一个空临时文件系统重建容器，确认能独立恢复。
6. `bootstrap/` 只由用户在验收后手动删除。后续启动不从它自动回退。若需回到旧实例，先停新容器，避免两套数据继续分叉。

### 5.2 通过官方 Web 向导全新安装

仅在明确设置 `INIT_MODE=install` 且远端检查通过后开放向导。安装期间建议用 PaaS 私有入口或访问限制只允许部署者进入，避免他人先创建管理员。设置不少于 24 位的 `INSTALL_TOKEN`。首次通过受信任私网入口访问 `/i/?install_token=<INSTALL_TOKEN>` 换取 HttpOnly Cookie；不要让代理记录该 query string，安装完成后立即移除 token。来源 IP 必须位于私网 CIDR，PaaS 若用公网代理地址转发且无法保留源 IP，则安装模式拒绝访问，应先设置平台的 IP allowlist/VPN。用户在向导中选择 SQLite、设置账号及密码，关闭公开注册。此阶段只启动安装所需的 Web 服务，不启动抓取或常规备份。

`data/config.php` 在账号创建前就可能存在。管理程序须等待官方安装标记、有效的单用户配置与 SQLite 主库同时出现。确认向导写入完成后暂时停止转发业务请求，等在途请求结束，再执行首次提交。若选择了不支持的数据库或用户结构不符，报告错误，禁止建立正式副本。

安装页面需要正常路由。若平台用就绪检查控制流量，向导可访问时 `/health/ready` 返回 200，响应状态明确为 `installing`。首次提交期间暂时返回 503。只有状态为 `running` 且远端验证通过后，才可以移除安装模式并重建容器。安装过程中销毁容器可能丢失未提交的设置。

### 5.3 首次提交与普通恢复

首次提交时先在本地确认文件权限、应用 `BASE_URL` 覆盖，再让 Litestream 在专属空前缀创建副本。立即请求一次 `sync -wait`，无需等待 3 小时。随后生成第一份配置归档并校验上传结果。在独立临时路径从远端恢复 SQLite，运行完整性检查，核对用户及关键表，试解压配置归档。读回成功后最后写入 `initialized.json`，再开放正常流量和 Cron。

普通冷启动读取初始化标记，按第 7 节选择最新有效配置。用标记和用户配置共同确定数据库路径，恢复到全新临时文件，检查通过后才安装到工作目录。应用地址覆盖，处理扩展导入，启动 Litestream 并确认进程可用，再启动 Web 和 Cron。任何恢复失败都不能跳到安装向导。

如果进程重启后原临时目录仍然存在，特别是上次未正常停机时，不可直接用远端较旧数据覆盖本地库。对可确认已同步的干净工作目录可重新恢复。发现未同步状态或无法判断新旧时保留现场进入维护模式，避免删除最后一份本地变更。

## 6. SQLite 复制和停机

设计依据为 Litestream v0.5 系列的配置和命令接口。下面给出生成配置的示例。实现时使用结构化 YAML 编码，按所选固定版本核验实际字段。AWS 原生端点可省略 `endpoint`。凭据通过受控环境传入，配置文件中只写非密钥参数。

```yaml
snapshot:
  interval: 24h
  retention: 24h
socket:
  enabled: true
  path: /var/run/litestream.sock
dbs:
  - path: /var/www/FreshRSS/data/users/zen/db.sqlite
    replica:
      type: s3
      bucket: my-private-bucket
      path: freshrss/litestream
      endpoint: https://s3.example.com
      region: us-east-1
      force-path-style: true
      sync-interval: 3h
```

Litestream v0.5.21 将 SQLite 切换至 WAL 模式，在本地产生增量文件。每天约有 8 个常规上传周期；配置同时设置 `max-sync-ltx-files: 0`，使后台同步单轮上传全部积压 L0 文件，避免默认 256 个对象的限额跨越多个同步周期。每轮仍可能上传多个对象，后台合并、快照、重试和清理也会产生请求。成本评估必须分别统计空闲、持续写入和断网追平期间的实际 PUT、GET、LIST、DELETE 数量、存储空间和恢复流量。同步周期不是请求次数，也不是严格的最大数据丢失窗口。

正式副本前缀由 Litestream 独占。不得将普通 `db.sqlite` 放入该前缀作为恢复源，也不能按对象个数清理其中的 LTX 文件。建议禁用覆盖该前缀的通用过期规则，防止快照或依赖的增量被提前删除。配置归档的 3 份保留策略与此目录无关。

普通恢复使用独立目标路径，恢复前检查目标不存在。下面假设已生成配置，`$DB` 与配置中登记的数据库路径一致。避免使用远端缺失时仍可能返回成功的 `-if-replica-exists`。恢复后还要确认文件存在、非空、SQLite 检查通过且有预期业务表。

```sh
litestream restore -config /etc/litestream.yml -integrity-check quick \
  -o "$STAGING/db.sqlite" "$DB"
```

收到 `SIGTERM` 后，管理程序按以下顺序处理。

1. 就绪检查转为 503，停止接收新业务请求和新 Cron 调度，等待正在运行的 PHP 和抓取任务退出。允许已启动的本地归档任务结束，禁止重复执行。
2. 确认停写后执行最后一次配置检查和 `litestream sync -socket /var/run/litestream.sock -wait "$DB"`。记录本地事务和远端确认状态。两项任务分别记录结果，单项失败不跳过另一项。
3. 停止 Litestream，回收所有进程并记录退出原因。只有确认两类同步成功后才标记本地工作区为干净。超时记录未确认的变更，不能报告同步成功。

建议初始停机宽限设为 60 至 90 秒，按实测积压量调整。平台强制结束进程时无法保证上传完毕。临时磁盘需要容纳数据库、WAL、本地待上传增量、扩展和缓存，以及首次验证用的额外数据库副本、归档和解压目录。根据迁移后的实际大小设容量并监控剩余空间。

## 7. 配置归档、校验与清理

定时任务在本地扫描第 4 节定义的文件集。按规范化相对路径排序，对路径、必要权限和文件内容计算摘要。新增、删除和改名均视为变更。忽略纯访问时间和修改时间变化，避免 FreshRSS 的 `touch` 操作制造重复备份。持有本地互斥锁，禁止定时检查、扩展更新和停机备份交叉提交。

启动恢复时从已验证清单加载上一次成功摘要。内容未变就结束本轮，不因配置检查访问 S3。打包前后核对文件集合和内容，读取时文件改变则放弃本轮候选并重试。文件写入缺失、PHP 配置无效或安装标记丢失时拒绝生成新版本，不能让坏配置挤掉有效备份。

每个备份使用 UTC 时间戳加唯一后缀。先上传 `<backup-id>.tar.gz`，确认对象大小与 SHA-256 后，最后写入同名 `.json` 完成清单。兼容存储无法校验上传摘要时，读回对象计算哈希。分段上传的 ETag 不能当作 SHA-256。示例清单如下。

```json
{
  "format_version": 1,
  "backup_id": "20260303T120000Z-8b27",
  "created_at": "2026-03-03T12:00:00Z",
  "instance_id": "example-instance",
  "user": "zen",
  "freshrss_version": "<pinned-version>",
  "archive_size": 123456,
  "archive_sha256": "<sha256-of-tar-gz>",
  "content_sha256": "<sha256-of-file-set>",
  "applied_imports": {}
}
```

只在新版本提交成功后更新本地摘要并清理历史。分页列出当前实例的完成清单，按 UTC 完成时间及唯一 ID 从新到旧排列。有效归档超过 3 份时，保留最近 3 份，先移除旧清单，再移除相应数据对象。缺失、损坏或上传中断的候选不能占用有效名额。无法确定还有 3 份可用备份时暂停清理，保留更多历史。清理失败记录日志并在后续重试，不能影响已经提交的备份。只有数据包没有清单的对象不参与恢复，列出后交由维护者核对。开启桶版本控制时，逻辑删除可能仍然占用存储空间。

启动恢复从最新完成清单开始，核对实例、用户名、文件大小、SHA-256、归档路径、必需文件和应用版本兼容性。因为 `applied_migrations.txt` 同时记录安装与数据库迁移历史，**默认只允许当前 FreshRSS 补丁版本内回退配置**；若较新有效归档和候选归档的 migration marker 不同，禁止自动选旧归档，进入维护模式。数据库若已升级，必须把兼容的 SQLite 副本与配置一起恢复，不能只回退配置和扩展。解压到新的隔离目录，拒绝绝对路径、越界的父目录、链接、设备文件及超过可用容量的内容。发现明确损坏时尝试下一份并记录被跳过的版本。网络超时或访问被拒不能当成归档损坏，应按启动重试处理。所有有效候选均不可用时进入维护流程。

每次回退仅涉及配置和扩展，SQLite 仍恢复最新可用副本。旧配置可能恢复旧密码、旧的 API 设置和旧扩展。启用回退的实例应在日志中明确标记，并由使用者核对账号和扩展。没有手动选择配置版本的参数或管理页面。

## 8. 第三方扩展

`extensions/` 的日常恢复来源为最新有效配置归档。首次迁移从 `bootstrap/extensions/` 读取。新增或升级时，先将完整扩展目录上传到 `imports/extensions/<扩展目录名>/`，上传结束后再重启。建议在上传期间避免平台自动重建。只上传文件不会触发运行中的容器热加载。

管理程序在开放业务流量前扫描导入目录，逐个计算内容摘要，与清单的 `applied_imports` 比较。相同版本直接跳过。将发生变化的完整扩展下载到隔离目录，检查路径、清单、扩展标识和兼容性。用整目录替换旧版，避免混用不同版本的文件。保留 `data/extensions-data/`，导入后生成一份新配置归档，并将已处理摘要随归档一起提交。提交失败时保留上一个完整版本，禁止登记为成功。导入代码后沿用 FreshRSS 原生启用流程。

用户确认导入成功后可手动移除暂存对象。删除暂存对象不卸载已安装扩展。若回退到较早归档时发现旧的导入任务，建议本次跳过自动导入并记录提示，避免立刻重新引入导致回退的问题版本。

配置和扩展包含可运行的 PHP 文件。只从受信任来源上传。使用私有桶和 HTTPS，不加客户端加密。SHA-256 用于检测内容损坏，同一身份若能改写归档和清单，校验无法证明来源。控制对 `bootstrap/`、`imports/` 和 `backups/` 的写权限。运行身份只需在专属前缀内列举、读取必要对象，并在正式备份和副本路径写入与清理。迁移源和扩展导入目录只需读取。禁止在日志和维护页面打印密钥、配置内容或带凭据的 URL。

## 9. 故障处理与健康检查

启动首次尝试失败后最多额外重试 5 次，分别等待 5、10、20、40、80 秒。纯等待时间共 155 秒，下载、检查和每次请求耗时另计。每次恢复使用独立临时目录。重试不会重新执行已经完成的初始化写入。重试耗尽后保持管理程序运行，等待人工处理。明确检测到冲突数据时不进行破坏性的重试。

| 状态 | `/health/live` | `/health/ready` | 应用入口 |
|---|---|---|---|
| 启动检查、恢复或首次提交 | 200 | 503 | 简短的启动提示，HTTP 503 |
| 受限 Web 安装已就绪 | 200 | 200 | 官方安装向导，仅部署者可访问 |
| 正常服务 | 200 | 200 | FreshRSS |
| 运行期间 S3 暂时不可用 | 200 | 200 | 继续本地读写，日志报告未同步状态 |
| 维护模式 | 200 | 503 | HTTP 503 维护页面，不显示内部路径和错误详情 |
| 优雅停机 | 200，直到进程退出 | 503 | 停止接受新请求 |

平台的存活探针使用 `/health/live`，就绪探针使用 `/health/ready`。只有一种会触发重启的健康探针时，优先使用存活探针。若平台阻止把流量送往未就绪实例，外部可能看到平台的 503 页面，具体原因从容器日志查看。

运行中断网不切换到启动恢复模式。保留当前 SQLite 和未上传内容，后台重试，恢复连接后继续复制。Litestream 或 Cron 进程异常退出时，管理程序记录原因并尝试重启相应进程，不启动第二个写入者。Apache 不可用时就绪检查返回 503。管理程序日志记录状态转换、恢复用时、已选归档、最近成功同步、未同步时长、剩余磁盘空间和清理失败。磁盘接近耗尽时要尽快干预，避免因无卷容器重建丢失积压写入。

人工排查时先保存日志并判断是否仍有未同步的本地数据。检查桶和前缀、区域、寻址方式、读写权限、正式标记、归档与副本是否齐全。恢复条件满足后在 PaaS 重启容器。不要用 `install` 覆盖损坏的正式实例。维护模式不运行抓取、备份或远端清理任务，不提供管理后台。

## 10. 手动恢复到历史时间点

本项目只自动恢复最新 SQLite。历史恢复直接使用与镜像相同版本的 Litestream CLI。没有额外的镜像子命令。以下过程在独立工作目录内执行，源副本保持不变。

1. 停止业务写入并保留现有数据。确认原实例已经停止，不要再启动指向原前缀的写入进程。使用旧副本的配置和可读凭据。选定希望恢复的 UTC 时间，例如误删发生前的最后一个可用点。
2. 先查看恢复计划，再把选定时间点的数据恢复到空目录。示例中的 `DB` 必须与原配置 `dbs[].path` 完全一致。`TARGET` 需换成实际历史窗口内的时间。

   ```sh
   DB=/var/www/FreshRSS/data/users/zen/db.sqlite
   TARGET='2026-03-03T09:00:00Z'
   WORKDIR=$(mktemp -d)
   litestream restore -config ./litestream.yml -timestamp "$TARGET" \
     -dry-run -o "$WORKDIR/db.sqlite" "$DB"
   litestream restore -config ./litestream.yml -timestamp "$TARGET" \
     -integrity-check full -o "$WORKDIR/db.sqlite" "$DB"
   ```

3. 确认命令成功，检查恢复结果中的关键订阅和收藏。若目标时间没有可用快照或增量，保留现场并根据实际历史重选。3 小时上传周期不保证能恢复到任意指定秒。
4. 下载并校验一份兼容的配置归档，解压成 `data/` 和 `extensions/`，把恢复结果放入 `data/users/<user>/db.sqlite`。使用新的 `S3_PREFIX`，按第 5.1 节上传到新前缀的 `bootstrap/`，执行一次 `migrate`。不要直接修改原副本目录。
5. 验证新实例可登录、文章状态符合预期、扩展兼容且可以再次冷启动。最后切换入口并恢复 `INIT_MODE=restore`。原前缀留待用户确认后处理。

## 11. 工程组织、构建与升级

计划使用独立仓库 `freshrss-litestream-pass`。Go 管理程序采用 AWS SDK for Go v2，归档和本地 HTTP 服务优先使用标准库。镜像多阶段构建，不携带 Go 工具链。计划目录如下，当前阶段仅交付 `DESIGN.md`。

```text
cmd/freshrss-manager/    进程入口
internal/config/         参数校验和上游配置转换
internal/storage/        S3 访问、分页和对象校验
internal/bootstrap/      安装、迁移和首次提交
internal/backup/         文件摘要、归档与清理
internal/restore/        候选回退、恢复校验
internal/litestream/     配置、同步和恢复命令
internal/extensions/     导入与版本记录
internal/supervisor/     进程管理、信号和停机
internal/health/         入口、探针和维护响应
docs/                    中文部署、迁移、恢复和升级说明
.github/workflows/       待提供的 GitHub Actions 工作流
Dockerfile               官方 Debian 镜像和固定版本二进制
compose.yaml             单实例无卷示例
.env.example             公开参数模板，仅占位值
```

构建时固定 FreshRSS、Litestream 和依赖版本，核验目标平台及二进制校验值。目标平台为 `linux/amd64` 和 `linux/arm64`。日常修改执行测试，推送版本 Tag 时由 GitHub Actions 构建并发布至 `ghcr.io/<owner>/freshrss-litestream-pass:<tag>`。工作流细节以随后提供的文件为准，本阶段不创建工作流、不推送仓库或发布镜像。

建议把首次迁移与版本升级分开。升级前停写，检查最后一次远端同步成功，保留旧镜像版本、可恢复的旧库及同一阶段的配置。按 FreshRSS 官方版本要求升级，先停旧实例再启动新实例。确认扩展兼容、Cron 正常、最新副本能恢复。若升级改变了数据库结构，回退时同时恢复兼容的数据库和配置，不能仅切回旧镜像。

## 12. 验收条件

以下为开发后应验证的行为，当前未执行容器、网络或真实 S3 测试。集成验收使用隔离前缀，避免影响正式数据。

| 场景 | 可观察结果 |
|---|---|
| 旧库含未合并 WAL 写入 | 从一致性快照迁移后，最后已提交的收藏仍在，用户和 `salt` 保留 |
| 首次 Web 安装 | 只在明确安装模式开放向导，用户完成 SQLite 安装后可从空容器恢复 |
| 初始化中途退出 | 无完整标记时不会覆盖已有正式对象，不会自动重新安装 |
| 正常冷启动 | 无卷启动后能登录，订阅、已读、收藏、扩展及配置符合最后一次同步结果 |
| 副本不存在或 S3 无权限 | 不创建空库，完成 5 次退避重试后进入维护，存活检查保持 200 |
| 运行中 S3 断开再恢复 | 服务持续可用，恢复后未上传数据可同步，日志可追踪 |
| 配置不变或仅时间戳变化 | 不产生新归档，不因本地检查访问 S3 |
| 第 4 份有效配置上传 | 成功后只保留最近 3 份有效归档，失败时不清理旧归档 |
| 最新归档损坏 | 自动回退并告警，全部损坏时进入维护，不改变数据库历史 |
| 扩展新增、升级和重复启动 | 首次成功导入后有备份，重复启动不覆盖相同版本，更新不残留旧代码 |
| 正常停机和强制销毁 | 正常退出验证最终同步，强制销毁后只能找回已上传的事务 |
| 时间保留及费用 | 跨越至少一个快照和清理周期后测试恢复并统计真实 S3 请求量、积压及临时空间 |
| 多架构与平台 | 两种架构均可启动，执行实际无卷重建，探针、API、外部 URL 与 Cron 正常 |

## 13. 参考资料

- [FreshRSS 官方备份说明](https://github.com/FreshRSS/FreshRSS/blob/098d1053f6314ca14c85d5c12fd2be296e420848/docs/en/admins/05_Backup.md) 和 [Docker 入口脚本](https://github.com/FreshRSS/FreshRSS/blob/098d1053f6314ca14c85d5c12fd2be296e420848/Docker/entrypoint.sh)
- [FreshRSS Web 安装流程](https://github.com/FreshRSS/FreshRSS/blob/098d1053f6314ca14c85d5c12fd2be296e420848/app/install.php) 和 [刷新判断](https://github.com/FreshRSS/FreshRSS/blob/098d1053f6314ca14c85d5c12fd2be296e420848/app/Controllers/feedController.php#L540-L550)
- [SQLite WAL](https://sqlite.org/wal.html) 和 [在线备份接口](https://sqlite.org/backup.html)
- [Litestream 配置](https://litestream.io/reference/config/)、[S3 兼容存储](https://litestream.io/guides/s3-compatible/)、[同步命令](https://litestream.io/reference/sync/) 和 [恢复命令](https://litestream.io/reference/restore/)

核对 FreshRSS 源码时使用提交 `098d105`。最终镜像版本应按旧实例兼容性固定，开发分支的源代码只用于解释行为。实际镜像的入口、安装完成条件、Litestream 配置和命令参数以所选版本的验收结果为准。
