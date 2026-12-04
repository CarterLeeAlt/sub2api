# Fork 维护记录（自 GitHub Fork 创建点起）

本文档记录本仓库相对上游的长期定制、上游同步节点和已知冲突处理方式。它用于回答“这个 fork 为什么与上游不同”，不代替 Git 提交历史或上游的发布日志。

## 仓库关系

| 项目 | 地址或节点 |
| --- | --- |
| 本仓库（`origin`） | <https://github.com/CarterLeeAlt/sub2api> |
| 上游仓库（`upstream`） | <https://github.com/Wei-Shaw/sub2api> |
| 维护分支 | `main` |
| GitHub Fork 创建时间 | 2026-08-09 17:14:19 UTC（北京时间 2026-08-10 01:14:19） |
| Fork 创建时的上游节点 | [`48eb3766`](https://github.com/Wei-Shaw/sub2api/commit/48eb3766d2da817b171b45bb3036d42575e42b8f)（`v0.1.173`） |
| 当前已同步上游节点 | [`4f41f253f`](https://github.com/Wei-Shaw/sub2api/commit/4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5)（稳定标签 `v0.2.27`） |
| 前一次稳定版同步合并 | [`63bd08981`](https://github.com/CarterLeeAlt/sub2api/commit/63bd089815a493d04f86182b48fd6bdd56e178c6)（`v0.2.25`） |

上游更新使用普通 merge 合入 `main`，保留 merge commit，不采用 squash 或 rebase。这样可以明确区分上游历史与 fork 自有提交，也便于在下一次同步时定位共同祖先。自 2026-10-03 起按项目指令（`AGENTS.md` 分支策略）不再创建 `backup/*` 备份分支，回滚点以合并前提交哈希记录。

## 状态定义

| 状态 | 含义 |
| --- | --- |
| `active` | fork 当前仍依赖的本地能力；同步上游时必须检查并保留，除非上游已有等价实现。 |
| `upstreamed` | 功能已由上游提供；本地可能仅保留覆盖更完整的测试。 |
| `retired` | 一次性迁移或临时机制已经完成并删除，不应在后续合并中恢复。 |

## 当前定制

### 安装与运行使用统一数据库连接串（`active`）

连接检测、建库、迁移、管理员创建及服务运行统一使用 `config.DatabaseConfig.DSN()` 构造 lib/pq 连接串。未设置密码时省略 `password` 参数，保留驱动的环境变量和密码文件支持；字段值使用单引号并转义单引号与反斜杠，空格或类似连接参数的密码内容保持为原值。时区附加到同一连接串，安装阶段和运行阶段连接同一个指定数据库。

主要文件：`backend/internal/config/config.go`、`backend/internal/setup/setup.go`；解析回归覆盖空密码、普通密码、空白字符、引号、反斜杠、参数式内容、维护库和目标库。

### Codex 权威配额窗口显示（`active`）

生产环境从同一次 `/wham/usage` 采样读取窗口是否存在、已用比例和重置时间，按该窗口统计费用并推算周总额。页面显示该次采样的时间。席位额度变化后，下一次成功采样会更新窗口和估算值。缺少完整采样的窗口随用量查询自动补取，查询失败时保留已确认的完整窗口。`rate_limit` 显式 `null` 表示无窗口，字段完全缺失表示响应不完整。普通响应头不能覆盖页面所用的额度快照或恢复调度所用的 WHAM 代际。

主账号使用 global 窗口，Spark 影子账号使用 `codex_bengalfox` 窗口；认证状态归属凭据主账号。仅未接入额度服务的轻量部署可使用原有响应头快照。页面后台读取使用已有快照，强制查询通过明确的刷新动作触发；刷新失败显示旧数据及诊断。

主要文件：`backend/internal/service/account_usage_service.go`、`openai_quota_snapshot_refresh.go`、`frontend/src/components/account/AccountUsageCell.vue`。

### OpenAI 账号认证与操作诊断（`active`）

额度查询、重置、重置次数详情、模型同步、Responses／Compact／图像测试及后台令牌刷新区分认证作废、待刷新认证、接口权限不足、额度耗尽、限流和网络失败。明确的 `token_invalidated`／`token_revoked` 或 invalidated OAuth token 提示停止凭据主账号调度；普通可刷新 401 触发令牌刷新，基础额度查询成功而次数详情单独返回普通 401 时仅提示接口权限问题。Agent Identity 保留任务级恢复。

诊断保存在 `extra.openai_upstream_health`，写入用请求凭据、代理及观测时间做原子比较，避免迟到请求覆盖重新授权；失败状态与 scheduler outbox 同事务写入。成功刷新凭据清除对应诊断和本次认证暂停，手动调度开关保持原值；其他接口成功不清除明确认证失效。旧表单保留数据库诊断，影子账号显示凭据主账号诊断而保持自己的状态。

管理接口将上游认证错误作为明确业务码返回，避免混同管理员登录 401。页面优先展示认证失效和可展开原因，保留额度时标为上次成功数据，重新加载页面仍显示诊断。账号错误优先于残留限流／过载提示。

主要文件：`backend/internal/service/openai_upstream_health.go`、`backend/internal/repository/openai_upstream_health.go`、`frontend/src/components/account/openaiHealth.ts`、`OpenAIQuotaResetCell.vue`、`AccountUsageCell.vue` 和 `AccountStatusIndicator.vue`。

### CUSTOM-001：OpenAI OAuth 模型清单同步（`active`）

OpenAI OAuth 账户从 Codex models manifest 获取实时模型清单，而不是依赖 API Key 账户使用的 `/v1/models`。同步时：

- 排除 `supported_in_api=false` 的模型；
- 对模型 ID 去重并排序；
- 将上游清单作为权威来源，替换旧白名单，而不是只追加新模型；
- 保留账号清单声明的模型；对具备生图条件的订阅账号，直接合并 OpenAI 官方目录中的生成型号，跳过该账号上游明确排除的型号；
- 前端账户模型白名单选择器允许展示和保存同步结果。

OpenAI OAuth 主账号支持手动授权、RT、Mobile RT、Codex auth.json／AT 导入、Agent Identity 和 PAT 的自动模型目录；这些授权方式统一归入 `oauth` 账号类型，并复用各自的 Codex 目录认证路径。新建后默认使用上游来源，由服务端立即安排首次同步，首次成功前独立阻止调度；用户关闭的调度开关保持关闭。排除透传、Spark 影子、Setup Token、API Key 和其他平台。已有账号保持配置，可在编辑页或批量编辑中选用上游后保存加入自动维护。

后台逐账号串行刷新，用跨实例锁避免重复拉取；成功账号每轮结束后随机等待 30～45 分钟，临时失败或空清单保留旧结果并安排 2 分钟后补查，认证、权限及配置错误使用正常周期，轮末更新只延后成功账号。来源和配置 revision、凭据、代理及上一观测时间共同保护写入，令牌刷新及旧表单保留数据库最新白名单。来源通过请求顶层 `model_catalog: {source, revision}` 显式保存，观测状态由服务端维护在 `extra.model_catalog`；受限管理接口沿用 `accounts.models.write` 授权。

批量编辑支持以所选账号或筛选结果为目标，打开弹窗前由 `/admin/accounts/bulk-update/preview` 汇总全部目标的平台和类型。通过 `model_catalog: {source: "upstream"}` 让各账号分别使用自己的上游目录，保留各自当前白名单和别名映射，提交后启动自动同步。保存前校验全部目标均为支持自动目录的 OpenAI OAuth 主账号，允许不同授权方式混选；写入时锁行并再次校验各账号独立的配置 revision。

批量手动模型配置使用 `model_restriction`：`{mode: "whitelist", models: [...]}` 只替换白名单并保留别名；`{mode: "mapping", mappings: {...}}` 替换别名并保留白名单。空列表或空映射只清除对应部分。手动修改转为自定义；上游来源、分项模型配置与完整 `credentials.model_mapping` 只能选一种。白名单只接受完整模型名称，映射源允许一个末尾通配符，空值、重复源和目标通配符在提交前拒绝。

批量写入以单个账号为事务边界，字段、分组及影子账号代理传播共同提交；成功数量以实际更新行为准。部分失败保留账号 ID 和原因，重试只针对失败账号；关闭弹窗后，旧请求返回不会覆盖新批次。负载系数和 RPM 缓冲的清除使用显式零值；App-server 子设置可单独提交，由后端校验各账号的有效 Codex CLI 父设置。OpenAI API Key 批量能力包含聊天、嵌入和 Seedance。

全站约每小时按 ETag 检查 OpenAI 发布的 `openapi.json`，并从官方弃用公告（`deprecations.md`）解析生图模型下线日期、从各别名模型页解析默认快照映射，下载或解析失败保留上次目录；仅在下线日期的 UTC 次日起过滤对应生图型号，未到期型号照常保留并按默认快照去重（保留别名、隐藏重复快照）。“同步上游模型”返回过滤后的实时列表，后台刷新直接更新账号白名单与原生图像记录，均不发送生图请求。内置模型替换白名单，手动增删或清空转为自定义。界面显示来源、维护方式、最近成功时间及同步失败／等待状态。

主要文件：

- `backend/internal/service/upstream_models.go`
- `backend/internal/service/upstream_models_openai_oauth.go`
- `backend/internal/service/upstream_models_openai_oauth_test.go`
- `backend/internal/service/account_model_catalog.go`
- `backend/internal/service/openai_model_catalog_refresh.go`
- `backend/internal/repository/account_model_catalog.go`
- `frontend/src/components/account/ModelWhitelistSelector.vue`

相关提交：[`e7773796`](https://github.com/CarterLeeAlt/sub2api/commit/e77737963b3f66a961dcb9ebd2dc428023fe5143)、[`ec4e3bc9`](https://github.com/CarterLeeAlt/sub2api/commit/ec4e3bc9cb4075b40b4c21a5b5b48538cc03a22f)、[`12d73937`](https://github.com/CarterLeeAlt/sub2api/commit/12d7393714d5750f13114e5b150173400abdf7bf)、[`bf11d250`](https://github.com/CarterLeeAlt/sub2api/commit/bf11d250908d1308bea8a10c8f323927c7b02da1)。

### CUSTOM-002：OpenAI OAuth 生图模型直调（`active`）

OpenAI OAuth 的 Images 请求按用户指定的图像型号发送。普通响应和流式图片事件保留上游回报的型号，即使名称不同也正常返回图片。上游未回报时，客户端收到 `unknown`。用量记录分别保存请求型号和上游回报型号，后者缺失时留空。

主要文件：

- `backend/internal/service/upstream_models_openai_oauth.go`
- `backend/internal/service/openai_images_oauth_model_selection.go`
- `backend/internal/service/openai_images_responses.go`
- `backend/internal/service/upstream_models_openai_oauth_test.go`

相关提交：[`29f5d98e`](https://github.com/CarterLeeAlt/sub2api/commit/29f5d98e9f8060995a7ec3febf073e35ba6e0589)、[`527b3aa5`](https://github.com/CarterLeeAlt/sub2api/commit/527b3aa55b1dfbb4575bd25c8d39ad8e0b090ab4)、[`a2829c13`](https://github.com/CarterLeeAlt/sub2api/commit/a2829c138abcbbb60b9e858d207b7a43fbfdc2aa)、[`abd725ec`](https://github.com/CarterLeeAlt/sub2api/commit/abd725ece1170f3acf831be8a8d7af3c0bc55949)。

### CUSTOM-003：自有 GHCR 镜像与回归门禁（`active`）

用户授权后手动触发工作流，构建并推送 `ghcr.io/carterleealt/sub2api`：

- 发布 `latest` 和固定 7 位的 `sha-xxxxxxx` 标签；
- 构建前运行本 fork 的 OpenAI 定向回归测试；
- 仅在回归测试通过后构建 `linux/amd64` 镜像；
- 将完整 Git commit 写入镜像标签、OCI revision 和前后端构建信息。
- Docker 后端构建镜像的 Go 版本必须与 `backend/go.mod` 声明严格一致；当前两者均为 `1.27.4`。

主要文件：

- `.github/workflows/custom-docker.yml`
- `Dockerfile`

相关提交：[`40a7694b`](https://github.com/CarterLeeAlt/sub2api/commit/40a7694b2ce8cb9aadf18b340d1a875f253de6f8)、[`99717aa1`](https://github.com/CarterLeeAlt/sub2api/commit/99717aa1d100cb94da8945589dc86e2be50a2a47)、[`5914e9fef`](https://github.com/CarterLeeAlt/sub2api/commit/5914e9fef6e70c493c4318553102a254e72e76c1)。

### CUSTOM-004：界面显示镜像构建标识（`active`）

镜像继续使用与 Git 提交一致的 `sha-xxxxxxx` 构建标识，但左上角收起状态只显示大版本号，例如 `v0.1.175`，避免 SHA 干扰日常界面阅读。点击版本徽章展开下拉详情后仍显示 `sha-xxxxxxx`，用于确认正在运行的容器是否来自预期构建；该徽章不负责自动检查或拉取镜像更新。

版本提醒查询上游 `Wei-Shaw/sub2api` 的最新正式 Release，以“上游最新: vX.Y.Z”显示，有新版时突出提醒；查询失败显示简短原因，原始错误保留在悬浮提示中。服务端版本缓存按上游仓库隔离，有效期为 20 分钟，手动刷新重新查询。项目链接、部署资产及更新/回退服务使用 `CarterLeeAlt/sub2api`，与上游版本提醒分开；在线更新和回退入口关闭，维护者将上游变更合入 Fork 后手动构建并更新镜像。

主要文件：

- `Dockerfile`
- `frontend/src/components/common/VersionBadge.vue`
- `frontend/src/utils/buildIdentity.ts`
- `frontend/src/utils/__tests__/buildIdentity.spec.ts`
- `frontend/src/vite-env.d.ts`

相关提交：[`3e72a088`](https://github.com/CarterLeeAlt/sub2api/commit/3e72a088264568f3d744a60e45be246a82a4e9dc)、[`5306cbe37`](https://github.com/CarterLeeAlt/sub2api/commit/5306cbe374b0ffffe19d66690baf21851d0d8959)。

### CUSTOM-005：内容审核缓存测试稳定化（`active`，仅测试）

`TestContentModerationRuntimeSnapshotRefreshFailureKeepsStaleConfig` 不再使用 `1ns` TTL 假设两次相邻的 Windows 时钟读取必然不同。测试改为显式把运行时快照设为过期，保持“异步刷新失败时继续使用旧配置”的原始验证目标，同时消除与 Windows 时钟粒度相关的不稳定失败。

主要文件：

- `backend/internal/service/content_moderation_runtime_cache_test.go`

相关提交：[`9f5bde85`](https://github.com/CarterLeeAlt/sub2api/commit/9f5bde85c49185826ffb4c512e9612a412c81fcf)。

### CUSTOM-006：Codex 账号级停调阈值统一与状态协调（`active`）

Codex/OpenAI 账户的通用平台阈值 `credentials.account_scheduling_threshold` 现在是账号级最高优先级策略：

- 账号设置 `1-99` 时，该值统一接管 5h 与 7d 两个配额窗口；任一窗口达到已用百分比阈值即停止调度；
- 账号设置 `100` 时，禁用该账号的全部配额自动停调；
- 旧版 `extra.auto_pause_5h_*`、`extra.auto_pause_7d_*` 与运维页 Codex 默认值只在账号未设置通用覆盖时生效；
- 编辑阈值后立即重新评估已有的 `account_scheduling_threshold` 停调原因，并以 compare-and-swap 方式协调数据库、Redis、调度快照和运行时快速阻断；其他停调原因及模型级限流不受影响；
- 进程启动时在数据库中筛选仍带结构化阈值停调原因的活动账号并按 ID 分页协调；单个 worker 最多执行三次独立超时的指数退避重试，避免启动瞬时故障被 `sync.Once` 永久固化；
- WHAM 用量刷新按响应完成时间生成高精度 `codex_wham_usage_updated_at`，先同步、单调写入数据库和 scheduler outbox，再以“旧停调原因 + 精确 WHAM 代际”双重 CAS 恢复；持久化失败、旧响应晚到、代际变化或协调器缺失时保持原停调状态；
- 升级后的固定纳秒 UTC WHAM 代际使用精确字符串顺序；升级前由本地时区写入的 RFC3339 历史代际按实际时间点比较，避免 `+08:00` 等历史值把后续正常刷新永久拒绝；
- `/wham/usage` 的 HTTP 200 将 `rate_limit` 显式 `null` 视为权威无窗口，将字段完全缺失视为不完整响应；不完整响应保留上一份可靠快照且不参与本次恢复；
- OpenAI OAuth 的上游配额 429 会把响应头可定位的来源窗口（或明确 `usage_limit_reached` 响应体）、观测代际和当时有效阈值与账号级限流时间原子记录；普通并发/秒级 429 会移除该来源标记，避免后续额度刷新误清其他限流；
- 官方 Web 在 Sub2API 外部重置额度后，只有晚于该 429 的权威 WHAM 快照确认来源窗口低于账号当前有效阈值、且其他窗口也不再触发当前阈值时，才通过“精确 429 代际 + 精确 WHAM 代际 + 来源标记”的 CAS 提前解除账号级 429；恢复不要求上游 `reset_at` 后移，因此兼容同一周期内的官方手动重置；
- 升级前没有来源标记的历史 429 保持 fail-closed，不根据旧快照百分比猜测来源；这类存量状态需显式清除一次速率限制或由成功账号测试恢复，避免误清并发型及其他非配额 429；
- 调度列表使用的 `sched:meta:<id>` 精简快照保留账号阈值覆盖值、账号版本以及各平台阈值判断所需的窗口字段，避免账号覆盖为 `100` 时仍被精简快照按全局阈值反复停调；
- Codex/Anthropic 调度判断依赖的额度字段与数据库更新原子写入耐久 outbox；事件沿用 `account_changed` 并携带 `metadata_only=true`，新 worker 只刷新账号元数据、不重建分组 bucket，旧 worker 则安全执行完整刷新，支持滚动升级；
- 新增阈值停调写入会重新读取当前账号、重新评估并以 `updated_at` compare-and-swap 原子写入数据库和 scheduler outbox；CAS 成功后才发布 Redis/运行时阻断，账号保存与调度写入竞态不再复活旧阈值状态；
- 账户编辑界面启用通用覆盖时禁用旧版 Codex 配额自动暂停控件，明确显示优先级；覆盖启用控件与同页其他布尔项统一使用开关样式。
- 同一账号的后台用量/状态刷新不再重置已打开的编辑表单；账号保存会使保存前发出的批量用量请求失效，迟到的 `account_updates` 不再回滚刚保存的阈值开关或账号对象。
- Codex/OpenAI 账户列表的剩余额度统一显示为 `x% left`，不再使用旧缩写；剩余 `10%` 及以下显示红色，`11%-20%` 显示橙色，百分比和重置时间语义不变。

主要文件：

- `backend/internal/repository/account_repo.go`
- `backend/internal/repository/scheduler_cache.go`
- `backend/internal/service/account_scheduling_threshold_eval.go`
- `backend/internal/service/account_usage_service.go`
- `backend/internal/service/openai_quota_service.go`
- `backend/internal/service/openai_codex_rate_limit_state.go`
- `backend/internal/service/openai_gateway_scheduling.go`
- `backend/internal/service/ratelimit_service.go`
- `backend/internal/service/scheduler_events.go`
- `backend/internal/service/scheduler_snapshot_service.go`
- `backend/internal/service/wire.go`
- `backend/cmd/server/wire_gen.go`
- `frontend/src/components/account/EditAccountModal.vue`
- `frontend/src/components/account/__tests__/EditAccountModal.spec.ts`
- `frontend/src/components/account/UsageProgressBar.vue`
- `frontend/src/components/account/__tests__/UsageProgressBar.spec.ts`
- `frontend/src/views/admin/AccountsView.vue`
- `frontend/src/views/admin/__tests__/AccountsView.usageWindowsHint.spec.ts`

相关提交：[`23eab2e32`](https://github.com/CarterLeeAlt/sub2api/commit/23eab2e32c5a8db90feb385a0f9ce30abc426557)、[`be0367c37`](https://github.com/CarterLeeAlt/sub2api/commit/be0367c37c9ab566eb5ee5517d1508b5dc9e71b6)、[`c9c28fc8a`](https://github.com/CarterLeeAlt/sub2api/commit/c9c28fc8a1aef9705a162d39181ec17c2e8aa91b)、[`36ad5b5ee`](https://github.com/CarterLeeAlt/sub2api/commit/36ad5b5eec735c90dee5bfa52ac8870b835091ff)、[`7b233dec2`](https://github.com/CarterLeeAlt/sub2api/commit/7b233dec29d4b8902ea6de4ebb75be0864bab94e)、[`e7d474548`](https://github.com/CarterLeeAlt/sub2api/commit/e7d47454859c0ff3b618a2497f8e6246df6c1cf3)、[`27e6582ca`](https://github.com/CarterLeeAlt/sub2api/commit/27e6582ca07c99fe6686267f5b56c32663f64ad3)、[`e8dbe8f0e`](https://github.com/CarterLeeAlt/sub2api/commit/e8dbe8f0e542ed5d894a20c950eafb9a94d9eff5)、[`debfd6231`](https://github.com/CarterLeeAlt/sub2api/commit/debfd62315df793f0b39db0ccb5634b8ca28f07d)。

验证：既有后端行为曾通过完整单元测试 `go test -tags unit ./... -count=1`、静态检查 `go vet ./...` 和服务端离线构建；`x% left` 文案调整曾按任务要求不运行本地测试，仅完成旧字样全仓检索和 `git diff --check`；本次剩余 `10%` 红色阈值调整同样按任务要求不运行本地测试，仅检查源码差异和空白错误。

### CUSTOM-007：Codex 指纹请求起始时间一致性（`active`）

Codex 指纹的 `turn_started_at_unix_ms` 在解析一次请求的指纹 ID 时生成一次，随后由 HTTP 头、普通 JSON 请求体和 raw 透传请求体共享。不得在各载体改写函数中分别读取当前时间，否则同一请求可能出现 1 毫秒差异。

主要文件：

- `backend/internal/service/openai_codex_fingerprint.go`
- `backend/internal/service/openai_codex_fingerprint_test.go`

相关提交：[`992b51eb7`](https://github.com/CarterLeeAlt/sub2api/commit/992b51eb7d601bcb2fb490f185b45722d08dfcaa)。

### CUSTOM-008：分组用量汇总时区测试稳定化（`active`，仅测试）

分组用量汇总触发器集成测试显式设置数据库会话时区，避免运行环境默认时区不同导致日期边界断言漂移。

主要文件：

- `backend/internal/repository/group_usage_rollup_trigger_integration_test.go`

相关提交：[`adaf4ed3d`](https://github.com/CarterLeeAlt/sub2api/commit/adaf4ed3d86b287bb3cda96a879a342bfa7a2c2b)。

### CUSTOM-009：表格仅允许显式复选框选择（`active`）

账号管理和代理管理不启用鼠标拖拽框选，避免用户拖动页面或复制内容时误选记录。单项选择统一通过每行左侧复选框完成，批量选择保留表头全选框和页面已有的明确批量选择控件。

主要文件：

- `frontend/src/views/admin/AccountsView.vue`
- `frontend/src/views/admin/ProxiesView.vue`
- `frontend/src/composables/useSwipeSelect.ts`（已删除，后续同步不得恢复）

相关提交：[`96bf166d5`](https://github.com/CarterLeeAlt/sub2api/commit/96bf166d5f416b3e7aa586a71c0a0fcecf73ca1e)。

### CUSTOM-010：代理管理中文命名统一（`active`）

中文导航、页面标题及面向用户的功能提示统一使用“代理管理”，不再使用容易误解为单纯 IP 地址维护的旧称；英文引用同步使用“Proxy Management”。路由、接口和代码中的 `proxy` / `proxies` 技术标识保持不变。

主要文件：

- `frontend/src/i18n/locales/zh/common.ts`
- `frontend/src/i18n/locales/zh/admin/resources.ts`
- `frontend/src/i18n/locales/zh/admin/channels.ts`
- `frontend/src/i18n/locales/en/admin/channels.ts`

相关提交：[`96bf166d5`](https://github.com/CarterLeeAlt/sub2api/commit/96bf166d5f416b3e7aa586a71c0a0fcecf73ca1e)。

### CUSTOM-011：Codex 官方客户端默认策略与账号设置行间距（`active`，默认已改关闭）

新建 OpenAI OAuth/Setup Token 账号时，“仅允许 Codex 官方客户端”**默认关闭**（2026-10-04 按用户决定从默认开启改回；此前 2026-09-25 曾下沉到后端创建逻辑的 `ensureCodexCLIOnlyDefaultForCreate` 注入已随本次整体移除，`AccountService.Create`、admin 创建/复制与 CRS 批量导入路径均不再落 `extra.codex_cli_only` 键）。已有账号编辑仍按已保存的 `extra.codex_cli_only` 值回填，不会静默覆盖历史配置；历史账号已存的 `true` 继续生效。前端表单切换到 OpenAI OAuth 类别时开关保持 `false`，管理员可手动开启。创建、编辑和批量编辑弹窗的设置行统一使用 `account-setting-row`，让左侧说明文本可收缩换行、右侧开关/选择器保持固定宽度并留出间距，避免长说明贴近控件。新建账号表单切换到 OpenAI 平台时并发数预填 `5`（其他平台保持表单默认 `10`，与 grok 平台强制 `1` 的特判并列；后端与数据库默认值不涉及），上游同步时需保留该 openai 分支。**后续上游同步不得恢复默认注入**（上游本就无此注入，保持一致即可）。

主要文件：

- `frontend/src/components/account/CreateAccountModal.vue`
- `frontend/src/components/account/EditAccountModal.vue`
- `frontend/src/components/account/BulkEditAccountModal.vue`
- `frontend/src/components/account/__tests__/CreateAccountModal.spec.ts`
- `frontend/src/style.css`

### CUSTOM-012：新建 OpenAI OAuth 账号隐私设置收敛（`active`）

新建 OpenAI OAuth 账号只执行一次关闭训练数据共享：换码阶段已经确认 `training_off` 时创建阶段直接复用结果；否则单个创建接口同步尝试并在响应中返回结果，批量创建显式调度后台任务，其他内部创建入口由服务层后台兜底。调用方接管时会关闭服务层自动任务，避免并发重复请求。未知、失败或历史状态会重试；数据库写入失败时不把内存账号伪装成已设置。

主要文件：

- `backend/internal/service/admin_account.go`
- `backend/internal/service/openai_privacy_service.go`
- `backend/internal/service/openai_privacy_retry_test.go`
- `backend/internal/handler/admin/account_handler.go`

验证：隐私重试、单次触发、持久化失败和创建响应回归测试通过竞态检测；`internal/service` 全量单元测试及带 `unit` 标签的全后端包编译通过。

### CUSTOM-013：Grok Retry-After 整秒边界测试稳定性（`active`）

Grok 429 测试按请求执行前后的时间窗口验证 `Retry-After`，并显式容纳额度快照 RFC3339 整秒序列化造成的最多一秒截断。断言仍要求恢复时间对应 45 秒退避，但不再因测试恰好跨越整秒边界而误报失败；生产限流行为不变。

主要文件：

- `backend/internal/service/account_test_service_grok_test.go`

验证：该 Grok 429 回归用例连续重复运行通过，`internal/service` 全量单元测试通过。

### CUSTOM-014：OpenAI OAuth 周期额度快照缓存（`active`）

内部 `OpenAIQuotaSnapshotRefreshService` 周期刷新所有未删除的 OpenAI OAuth 主账号，不以 `status`、`schedulable`、临时停调或限流状态过滤，关闭调度的账号仍会更新展示缓存：

- 启动后错峰首刷，随后每分钟扫描到期账号；成功账号独立安排 10～15 分钟后的刷新，暂时失败按 1、2、4、5 分钟补查，认证、权限、额度和限流错误使用正常周期。数据库中的成功时标约束跨实例和重启后的查询频率；
- 多实例使用既有 leader lock，锁按账号续期；锁被占用或锁服务异常时跳过本轮，下次扫描重新竞争；
- 分页串行调用 `QueryUsage` 刷新 WHAM 额度和重置卡信息，单账号总预算为 100 秒。只读 HTTP 查询统一复用 `internal/pkg/httpclient/read_retry.go`：最多两次尝试，独立超时，200～400 毫秒随机等待，支持网络及响应体读取失败和 HTTP 408/500/502/503/504；短 `Retry-After` 按上游要求等待，长冷却不做即时重试，429 无有效提示时直接返回。该策略显式接入额度、余额、模型目录、套餐信息、定价和 Release 查询，不用于消费和流式请求。重置次数详情无效时记录失败和警告；Kimi 余额缺失、解析失败或读取中断不保存零余额；
- 页面用量每批 6 个串行提交，浏览器到服务器的瞬时失败最多重发一次，离开页面取消请求和等待。单账号用量预算 90 秒、批量用量 60 秒、额度与重置次数组合查询 100 秒。账号管理页每 10 秒增量刷新列表，页面隐藏和打开弹窗时暂停。次数卡随时钟过期，查询中显示真实加载状态，过期时提示点击次数刷新；
- global WHAM 窗口写入主账号，`codex_bengalfox` 窗口写入关联 Spark 影子账号；重置卡只读快照分发到父子行并与额度快照使用同一观测时间，影子账号仍禁止消费；
- `extra.codex_reset_credit_snapshot` 增加可选 RFC3339Nano `fetched_at`，仓储使用独立的严格更新代际 CAS，拒绝相同或更旧响应覆盖；旧快照无该字段时继续兼容并在下次成功刷新时升级；
- 上游只返回重置卡数量时照常缓存数量和采集时间，不伪造到期时间；前端从 `extra` 水合，同账号快照变化也重新水合。只有 30 分钟内的新鲜快照或成功实时查询明确返回 `available_count` 时才显示次数（包括具有业务含义的 `0`）；字段缺失、陈旧、查询失败或回读失败时隐藏旧次数和到期明细，并明确显示最近检查时间与过期状态；
- 不新增外部端点，不暴露自动用卡设置。只有人工确认的 `POST .../reset-quota` 可以调用 `ResetCredit`；人工兑换在同凭据可用卡明细完整且每张卡 ID 与到期时间有效时优先指定最早到期的重置卡，明细不足时回退由上游选择，并持久化首次选择供未确认重试复用；周期服务、调度、429 和用量回写路径均无消费能力。
- OpenAI POST 转发在首输出前遇到连接重置/EOF 时仅保留连接重置分类与既有换号诊断，不自动在同一账号上重放可能已被上游执行的请求（规避重复计费）。OpenAI Chat Completions 出站管线不启用仅针对 Google AI Studio 主机的 `thought_signature` 特判。

主要文件：

- `backend/internal/service/openai_quota_snapshot_refresh.go`
- `backend/internal/service/openai_quota_service.go`
- `backend/internal/repository/account_repo.go`
- `backend/internal/service/openai_quota_snapshot_refresh_test.go`
- `frontend/src/components/account/OpenAIQuotaResetCell.vue`
- `frontend/src/components/account/__tests__/OpenAIQuotaResetCell.spark_shadow.spec.ts`

相关提交：[`3b609d74b`](https://github.com/CarterLeeAlt/sub2api/commit/3b609d74bd3ba7200d47f0e91fe12f2dd7bec844)、[`a1caee16c`](https://github.com/CarterLeeAlt/sub2api/commit/a1caee16cca9330bc6b25c52c562c8f431291d87)、[`bfe5f0689`](https://github.com/CarterLeeAlt/sub2api/commit/bfe5f06893173b7c65713afdf56bfa1c39d8e298)。

### CUSTOM-015：Ollama 429 CAS 测试时钟粒度稳定化（`active`，仅测试）

上游 `TestOllamaProbeCallback_StaleLongDoesNotOverrideNewShort` 中，测试 re-arm 的新短冷却与 `handle429` 内部写入的触发冷却（同为 `now+5s`）在 Windows 时钟粒度（≈0.5ms）下可能完全相等，导致仓储 CAS 的时间指纹无法区分新旧冷却、过期 probe 回调误通过。re-arm 值显式 `+1ms` 保证严格晚于触发冷却，生产限流行为不变。

主要文件：

- `backend/internal/service/ratelimit_service_ollama_429_test.go`

相关提交：[`987abb352`](https://github.com/CarterLeeAlt/sub2api/commit/987abb352)。

### CUSTOM-016：Antigravity keepalive 测试窗口稳定化（`active`，仅测试）

antigravity 三个流式 handler 的 keepalive 采用固定 Ticker + 守卫（`time.Since(lastDataAt) < keepaliveInterval` 时裸 `continue`，过早节拍不重排），首个**保证**发出的心跳落在第 2 个节拍（≈2×interval）；首个节拍能否过守卫取决于 `lastDataAt` 偏移与节拍交付延迟的微秒级竞态。`TestAntigravityGeminiStreamKeepsCommentKeepaliveForOrdinaryClients` 等三个测试的 1.2s 窗口因此与守卫语义结构性不匹配（CI 偶发失败一次）。窗口统一放宽为 `3*time.Second`（2×interval + 1s 交付余量），负向断言（go-genai 不收注释）同步受益。对照：Anthropic 主网关（`gateway_upstream_response.go`）为自重置 Timer 模式、无此问题；曾考虑把 antigravity 移植为该模式，因属上游活跃文件的生产行为变更而否决（fork 分叉面最小化）。窗口依据已写在测试注释中，后续修改勿改回短窗口。

主要文件：

- `backend/internal/service/gemini_sse_comment_compat_test.go`
- `backend/internal/service/antigravity_gateway_compat_test.go`

### CUSTOM-017：缓冲响应可靠性与 WebSocket 逐轮状态（`active`）

- GPT 非流式入口按实际 SSE 帧识别响应，完整、不完整及取消终态统一返回 JSON；保留自定义工具恢复和渐进用量，JSON 文本中的 SSE 字样不触发误判。
- Claude 的 Chat Completions／Responses 缓冲路径共用带空闲超时的读取器；失败或截断流不返回成功结果，可重试流内错误继续交给账号切换，客户端断开后只收集用量。
- WebSocket 下行写出标志按请求轮次隔离，切换轮次使用独立原子状态；终端结果与客户端断开后的用量收尾共用结果构造，保留响应归属校验与错误脱敏。

主要文件：`backend/internal/service/openai_gateway_response_handling.go`、`openai_gateway_passthrough.go`、`gateway_forward_as_chat_completions.go`、`gateway_forward_as_responses.go`、`openai_ws_forwarder_ingress.go`、`openai_ws_v2/passthrough_relay.go`；对应回归为 `openai_nonstreaming_response_reliability_test.go`、`gateway_anthropic_buffered_failure_test.go` 及 WebSocket 现有测试。

### CUSTOM-018：受限管理员用量读取与本地配额协调（`active`）

额度查询保留上游按操作与账号范围验权，同时使用本地同步、单调的 WHAM 快照持久化。受限管理员的读取权限仅刷新展示快照，不触发阈值停调或配额 429 恢复；普通管理员读取与周期刷新保留现有恢复能力。批量用量接口保留本地恢复账号 ID 返回值，新调用方按四返回值契约接入。快照查询没有自动用卡能力。

主要文件：`backend/internal/service/account_usage_service.go`、`openai_quota_service.go`、`custom_admin_key_statistics_test.go`、`backend/internal/handler/admin/custom_admin_key_statistics.go`。

### CUSTOM-019：阿里云验证码本地测试代理隔离（`active`，仅测试）

真实 SDK 的本地假端点测试把服务器完整 `host:port` 加入测试级 `NO_PROXY`。SDK 按完整主机字符串比较代理排除项，仅配置 `127.0.0.1` 无法排除随机端口。测试结束由 `t.Setenv` 自动恢复环境，外部网络代理配置保持有效。

主要文件：`backend/internal/repository/aliyun_captcha_verifier_test.go`。

## 2026-09-25 全面审查修复轮（Codex 上游泄露面专项）

第三轮分区审查（入站头透传 / 客户端限制执行 / 响应回传泄露 / 会话与状态隔离）后的修复记录。上游同步时必须复核以下决策：

### codex_cli_only 执行面扩展到全部消耗 OAuth 额度的入口（原 H1/H2）

- 此前 `detectCodexClientRestriction` 只有两个调用方（`/v1/responses` Forward 与 chat completions），WS ingress、`/v1/messages`（Anthropic 协议桥接）、`/v1/alpha/search`、`/v1/live`（realtime）、`/v1/images`、`/v1/embeddings` 六类入口全部绕过"仅允许官方客户端"开关。经确认五类端点**全部纳入**门禁。
- service 层新增导出门禁：`DetectCodexClientRestriction`（检测+审计日志）与 `EnforceCodexClientRestriction`（检测+日志+ops 标记+OpenAI 形状 403，供 OpenAI 协议端点）；Forward 与 CC 原内联门重构为调用后者（CC 硬编码文案统一为 `CodexClientRestrictionMessage`，基础文案不变）。
- 各入口拒绝动作：WS 首连账号门禁未命中 → `StatusPolicyViolation` 关帧 + ops 标记；`/v1/messages` → Anthropic 形状 403；live → service 层 `LiveCodexClientRestrictedError`（`CreateLiveCall` 新增 `*gin.Context` 参数），handler 映射 403；alpha/images/embeddings → 共用 403。**全部终止、不换号**（与 HTTP 门一致）。WS 门禁位于调度循环内，对 failover 重选的每个账号重新执行（与 HTTP 逐尝试检测一致）；仅转发层内部的连接复用/换连不经此门。
- 各 handler 门禁点位于 `account := selection.Account` 之后、占槽之前；`selection.Acquired` 时先释放槽位。
- 主要文件：`openai_gateway_service.go`、`openai_gateway_forward.go`、`openai_gateway_chat_completions.go`、`openai_gateway_handler.go`、`openai_alpha_search.go`、`openai_images.go`、`openai_embeddings.go`、`openai_live.go`（handler+service）、`openai_live_types.go`。

### 后端创建默认注入 codex_cli_only（CUSTOM-011 下沉，原 M5；**注入已于 2026-10-04 退役**）

> 2026-10-04：按用户决定"仅允许 Codex 官方客户端"默认改为关闭，本节的 `ensureCodexCLIOnlyDefaultForCreate` 注入函数及其 3 处调用已整体移除（详见 CUSTOM-011 现行描述）；`IsCodexCLIOnlyEnabled` 的 `IsOpenAIOAuthLike()` 读取口径修正继续有效。以下为历史记录。

- 经确认把"新建 OpenAI OAuth/Setup Token 账号默认开启"从前端表单下沉到后端：`ensureCodexCLIOnlyDefaultForCreate` 在创建（admin 创建/复制、`AccountService.Create`、CRS 批量导入）时对 OpenAI OAuth/Setup Token 类型、extra 未显式提供该键则注入 `true`；显式提供（含 false）尊重；更新路径不适用。
- **行为修正**：`IsCodexCLIOnlyEnabled` 读取口径由 `IsOpenAIOAuth()`（仅 OAuth）放宽为 `IsOpenAIOAuthLike()`（OAuth + Setup Token）。此前 UI 可为 Setup Token 保存该开关但后端静默忽略；放宽后这类账号开始真正生效，属 CUSTOM-011 意图内的修复。API Key 账号仍不受此门管控。
- 主要文件：`account.go`（新增 `codexCLIOnlyExtraKey` 常量）、`admin_account.go`、`account_service.go`、`crs_sync_service.go`。

### WS previous_response_id 归属校验（原 H3）

- HTTP `/v1/responses` 早有按 user 归属的 fail-closed 校验（`ValidateOpenAIHTTPResponseOwner`），但 WS 路径完全没有：同分组跨租户可凭他人 `resp_*` id 续链对话。修复分三段：
  1. **铸造补绑**：WS 原生（ingress 2063 区）、桥接（ingress 792 区）、v2 HTTP-WS（forwarder_v2 890 区）铸造 response 时经 `bindOpenAIWSResponseOwner` 补记属主；**passthrough 模式**（不经过状态存储）在 `BeforeWriteClient` 的 `response.created/completed` 处补绑——先写绑定后写客户端，不存在"客户端引用未绑定 id"的竞态。
  2. **消费校验**：handler 首包（与 HTTP 同存储同规则：同 user 跨 key 互通，查无记录/查找失败按不归属处理）、ingress `parseClientPayload`（仅 turn>1）、v2 passthrough 适配器每帧 `response.create` 三处校验；不归属则 `RemovePreviousResponseIDFromBody` 剥离并以本轮 input 重建上下文（与跨组剥离同款），记 warn 日志。
  3. **已知代价（有意）**：fail-closed 意味着跨升级边界的存量 WS 会话首次续链会被剥离一次上游上下文；`responseToConn` 亲和映射**未**加租户 scope（决策：归属校验已把住全部消费点，scope 化属冗余防御，不做）。
- 主要文件：`openai_gateway_response_handling.go`（新增 bind/strip helper）、`openai_ws_forwarder_support.go`（`getOpenAIOwnerUserIDFromContext`）、`openai_ws_forwarder_ingress.go`、`openai_ws_forwarder_v2.go`、`openai_ws_v2_passthrough_adapter.go`、`openai_gateway_handler.go`。

### 错误回传出口消毒与 sanitizer 加厚（原 M1）

- failover 耗尽后透传规则命中、`error_passthrough_runtime`、Claude 路径透传规则三处 `ExtractUpstreamErrorMessage` 结果统一包 `SanitizeUpstreamErrorMessage`（此前同函数 400 分支有消毒、透传分支没有，口径不一）。
- `sanitizeUpstreamErrorMessage` 在 URL query 密钥打码基础上新增：email、`org_`/`acct_`/`usr_`/`proj_`/`sess_` 标识符、`sk-` key 片段打码。该函数为全部错误回传出口共用，加厚只多打码。ops 记录仍保留原始文本（有独立 redact）。

### 用户侧 usage DTO 去除 account_id（原 M2）

- 普通用户 usage 接口不再返回内部 `account_id`（`usageLogFromServiceUser` 此前在"严禁包含管理员字段"注释下保留了该字段），租户无法再从用量明细追踪账号池轮换节奏。admin DTO 经 `Account` 汇总对象看账号、按 account_id 筛选用查询参数，均不受影响。前后端类型同步删除（前端用户页无消费）。

### 探查误报修正：compat 桥接出站身份（原 M3，确认不修）

- 审查探查曾报告"/v1/messages 桥接请求客户端真实 UA 直达 OAuth 上游"（依据 `enforceCodexIdentityHeadersWithUA` 以 originator 存在为前提）。**实测证伪**：`openai_gateway_messages.go:372` 的 `ensureCodexIdentityHeaders` 在桥接构造后恢复完整规范身份，既有测试 `TestOpenAISetupTokenMessagesUsesCodexBridgeAndTurnState` 钉住出站 UA=`codexCLIUserAgent`、originator=`codex-tui`、version=规范值。曾短暂加入的桥接分支 UA Set 已回滚（冗余且注释失实）。

### compact 请求 body 标识与头侧一致（原 M4）

- `/responses/compact` 此前跳过 body 侧全部标识改写（头侧反而有隔离）：现对 compact 删除 `client_metadata`（与真实 Codex compact 形态对齐），`prompt_cache_key` 仍按账号+租户 scope 化（新拆 `scopeCodexAccountIdentityPromptCacheKeyInMap`，普通路径 `applyCodexAccountIdentityClientMetadataMap` 行为不变）。指纹收敛在 compact 上维持跳过。

### app-server 放行口语义文档化（原 M6）

- `codex_cli_only_allow_app_server_clients`（全局）或账号级 `codex_cli_only_allow_app_server` 开启后，任意客户端无需 UA/originator 特征即成放行候选，唯一剩余约束是携带任意 `x-codex-*` 头（默认指纹门）——**近似于取消官方客户端校验**。本轮不收紧代码，管理员开启前须知悉。

### 明确不修（本轮复核后维持现状）

- API-key 账号路径的 `safety_identifier` 条件删除：该字段是 api.openai.com 的合法 API 参数，OAuth 路径始终删除，API-key 自有账号透传无害。
- API-key 账号（api.openai.com/国内上游）的客户端 UA/标识透传：自有账号常规代理行为。
- `x-ratelimit-*`/`x-codex-*` 用量响应头放行：官方 CLI 协议需要，属已知取舍。
- OAuth 账号 namespace 为空的退化路径：头侧 session_id 仍有 apiKeyID 哈希隔离兜底，仅账号级派生标识退化，条件苛刻。

### 新增回归测试

- `account_codex_cli_only_default_test.go`（默认注入 + 读取口径类型覆盖）
- `openai_gateway_restriction_gate_test.go`（共用门禁：真实 detector 全链路）
- `openai_ws_response_owner_test.go`（归属校验语义 + 剥离判定）
- `sanitize_upstream_error_message_test.go`（打码矩阵）
- `openai_codex_account_identity_compact_test.go`（compact scope）

## 2026-10-18 客户端泄露面修复轮（Codex/Claude 错误回传专项）

v0.2.17 合并（`86f2f69ff`）后的第四轮分区审查（Codex WS / Claude HTTP / 透传直通 / Codex 工具端点），聚焦「上游错误文案与账号级模型映射未消毒直达租户」。凭据面复核干净（token/x-api-key/cookie/chatgpt-account-id 无回写路径，响应头白名单无全量转发），本轮修复以下五处均为**上游代码固有**（非 fork 引入）的行为缺口。上游同步时必须复核以下决策（不向上游提 PR，按用户 2026-10-18 指示长期维持 fork 内修复）：

### H1：Codex WS 错误帧文案打码（三条 WS 路径全覆盖）

- 此前 `sanitizeOpenAICapacityShedErrorCodeForClient` 只改写容量降载错误码，注释明写「错误消息原样保留」；HTTP 路径 108 处消毒调用，WS 三文件 0 处——而 WS 是 Codex CLI 主传输。
- 新增 `sanitizeOpenAIClientVisibleErrorPayload`（`openai_gateway_passthrough.go`，紧邻容量改写函数）：对 `error` / `response.failed` 事件的 `message`、`error.message`、`response.error.message` 三条路径做 `sanitizeUpstreamErrorMessage` 打码，事件结构与其余字段不动；沿用既有纪律——**只改客户端写出副本**，账号状态判定 / 监控 / 日志继续用原始 payload。
- 接线五处写出点：ctx_pool ingress（`openai_ws_forwarder_ingress.go`，容量改写后链式调用）、v2 error 事件流式与非流式 `c.JSON`（`openai_ws_forwarder_v2.go` 两处流式 + 非流式 message 单独打码，ops 与返回错误保留原文）、http_bridge 主中继与 `finalizeBareError` 收尾（`openai_ws_http_bridge.go`）。

### H2：Claude 400 响应体消毒后回写（原「原样透传」撤销）

- `gateway_upstream_response.go` `handleErrorResponse` 的 `case 400` 此前 `c.Data(..., body)` 原样回写上游 400 体（上方注释还写着「不透传上游详细信息」），可达 Claude OAuth 主链路、Anthropic API-key 透传、Bedrock 及部分 OpenAI 兼容路径。
- 新增 `sanitizeUpstreamErrorBodyForClient`：合法 JSON 体只对 `error.message`（及 `error` 为字符串的退化形态）打码，`error.type`/`param`/`code` 与不含 error 文案的结构化字段（如 OpenAI 风格 `detail`）保持原样；**非 JSON 体**（代理 HTML 错误页等）不再透传原文，回退为以消毒摘要重建的最小 OpenAI 形状错误体。摘要复用函数内已算好的 `upstreamMsg`。
- 明确不收回的既有行为：400 仍透传状态码与结构（客户端需要 invalid_request 细节）；401/403/429/5xx 的通用化错误本来就不透传原文。

### H3：Anthropic 透传与国产原生直通的流式错误帧打码 + 响应 model 回填

- 新增 `sanitizeAnthropicPassthroughSSELineForClient`（`gateway_anthropic_passthrough.go`）：对单行 SSE 的 `data:` 载荷做两件事——`type=="error"` 时打码 `error.message`；账号级模型映射（上游名 ≠ 客户端请求名）时把 `message_start` 的 `message.model` 回填为客户端请求名（仅当其等于上游名，防误改）。非 data 行、非 error 事件、`[DONE]` 原样返回；usage 解析与观测仍用原始行。
- 接线：Anthropic API-key 透传流式（`handleStreamingResponseAnthropicAPIKeyPassthrough` 签名增加 `originalModel`）与国产原生 Anthropic 直通流式（`openai_gateway_messages_anthropic_native.go`，`upstreamModel`/`originalModel` 已在作用域）。
- 非流式 model 回填：透传 `handleNonStreamingResponseAnthropicAPIKeyPassthrough`（签名增加 `requestModel`/`originalModel`）与国产原生 `handleNativeAnthropicBufferedResponse`，均按 OAuth 主链路的 `replaceModelInResponseBody` 口径，仅在有映射时回填。此前后续路径的响应 `model` 暴露账号内部真实模型名。

### H4：Codex 工具端点错误消毒（alpha-search / cyber_policy / models-manifest）

- `/alpha/search` standalone 与 Responses-WebSearch 兜底两处非 2xx 透传（`openai_alpha_search.go`）：`c.Data` 前过 `sanitizeUpstreamErrorBodyForClient`。
- `cyber_policy` 恒透传保持（需求 1 不变），但 Responses 原生分支的 body 过消毒函数；compat 分支（Chat Completions / Anthropic 格式）的 `clientMsg` 改为 `sanitizeUpstreamErrorMessage(cyberMsg)`。ops 标记（`MarkOpsCyberPolicy`/`setOpsUpstreamError`）保留原始文本。
- Codex models manifest 上游错误（`openai_codex_models_service.go`）：拼进 `OPENAI_CODEX_MODELS_UPSTREAM_FAILED` 的上游 body 片段先打码——该消息经 handler `infraerrors.Message` 原样返回给该分组任意 API Key 持有者；`body` 字段本体保留原文供重试与 ops（不回传）。

### 明确不修（本轮复核后维持现状）

- `x-codex-primary/secondary-used-percent` 等配额头强制回传：官方 CLI 协议需要，FORK_NOTES 既有取舍。
- `x-request-id` / `x-ratelimit-*` / `retry-after` 回传：同上。
- 消毒器不覆盖裸 UUID 与 `chatgpt_account_id`：本轮五个修复点均以 message 文本为主，扩正则有误伤面（request-id、模型名），留待有实际泄露样本再收紧。
- API-key 账号路径的客户端 UA / 身份头透传、`x-claude-code-session-id` 跨租户可碰撞：自有账号常规代理行为 + 已知取舍，与 2026-09-25 轮结论一致。

### 测试稳定化（顺带，同 COMMIT）

- `model_protocol_catalog_test.go` 的 `TestCommandCodeGatewayPassesThroughCatalogProtocols`：两次 forward 的 base 地址原用 `time.Now().UnixNano()` 生成，Windows 时钟粒度下取值相同会让两次的目录缓存 key 碰撞，而「目录不可用」store 只设退避、不清除已缓存目录（`modelProtocolCatalog.store` 语义），回落断言读到第一次的目录而误报（实测 HEAD 上单独 `-count=5` 即 4/5 失败）。改为测试内单调计数器生成 base，`-count=10` 全绿。与 CUSTOM-005/013/015/016 同类的上游测试 Windows 计时加固，上游同步时保留。

### 新增回归测试

- `sanitize_client_visible_error_test.go`：`sanitizeUpstreamErrorBodyForClient`（Anthropic/OpenAI 形态打码、error 字符串退化、干净不动、非 JSON 回退、空摘要兜底）、`sanitizeAnthropicPassthroughSSELineForClient`（error 打码、model 回填、同名不改、非 data 行原样）、`sanitizeOpenAIClientVisibleErrorPayload`（顶层/嵌套 message、非错误事件、非法 JSON）。
- 既有测试适配：`gateway_anthropic_apikey_passthrough_test.go`（10 处流式调用补第二模型参数）、`gateway_non_streaming_response_test.go`（3 处非流式调用补空模型参数，行为不变）。

## 已被上游吸收

### 管理端用量推理强度展示（`upstreamed`，2026-09-05）

提交 [`18f5f3a41`](https://github.com/CarterLeeAlt/sub2api/commit/18f5f3a41) 曾为管理端用量页自行添加推理强度列（默认可见）。上游 v0.1.184 起提供覆盖更完整的实现（请求值与 `↳` 映射值并列、默认隐藏、用户端隐藏映射值、新增 `upstream_reasoning_effort` 字段与迁移），本分支自 v0.1.185 同步起采纳上游实现并退役 fork 旧版，本地不再保留重复生产代码。

### OpenAI 调度阈值百分比语义（`upstreamed`）

fork 最初修正了 Codex 调度用量的单位，确保阈值比较使用百分比而不是小数比例。同步到上游节点 `10a4c6e3` 时，上游已通过 PR `#5468` 提供等价生产实现，因此不再把生产代码视为 fork 独有功能。

本地保留了覆盖 OpenAI 和 Anthropic 百分比语义的表驱动测试，作为后续上游合并的回归保护。

相关提交：[`d39b99a3`](https://github.com/CarterLeeAlt/sub2api/commit/d39b99a3bd9339882a0c0c6b9eccea7e45aa52dd)、[`2e61f7d4`](https://github.com/CarterLeeAlt/sub2api/commit/2e61f7d4a767e8ad833103c26e853da43b2107c4)。

## 已退役机制

### 基于缺失计数的 Codex 窗口显隐（`retired`）

旧的 `codex_5h_window_present`、`codex_7d_window_present` 及连续缺失计数不参与当前窗口判断。不得以普通响应头缺失或多次探测未返回窗口来推断窗口不存在，因为这些信号不能证明配额窗口状态。

当前窗口显示使用“Codex 权威配额窗口显示”所列的 WHAM 专用字段和 schema 标记；后续合并须保留这一来源边界。

相关提交：[`2e6b9378`](https://github.com/CarterLeeAlt/sub2api/commit/2e6b937801e84358b63808c74eae41f05d493b6a)、[`d972d6ea`](https://github.com/CarterLeeAlt/sub2api/commit/d972d6ea8129ecddb0dd251a83a567dba5e2d71c)、[`a5a8e72a`](https://github.com/CarterLeeAlt/sub2api/commit/a5a8e72a0cd21954a95fa51f814fc2cde6861301)、[`c8d37d22`](https://github.com/CarterLeeAlt/sub2api/commit/c8d37d2227920072ff2cecde9fd61dca0fcd81ea)。

### 一次性生图主模型迁移工作流（`retired`）

提交 `c3031d0e` 曾加入一次性 GitHub Actions 工作流，用于把动态生图主模型改动应用到源码；随后由 `abd725ec` 落地实际源码变更，并在 `5791cb14` 删除该工作流。

后续合并不得恢复已删除的一次性工作流。动态生图实现本身仍属于 `CUSTOM-002`，继续保留。

相关提交：[`c3031d0e`](https://github.com/CarterLeeAlt/sub2api/commit/c3031d0ef726af217307639afd270df71097ab4d)、[`abd725ec`](https://github.com/CarterLeeAlt/sub2api/commit/abd725ece1170f3acf831be8a8d7af3c0bc55949)、[`5791cb14`](https://github.com/CarterLeeAlt/sub2api/commit/5791cb1449ace7ce136e1fd3192fb9d8294b5585)。

## 已知上游合并处理

### 2026-11-26：同步稳定版 `v0.2.25`

- 合并前恢复基点为 `3e6beabb7d124224fb7f657ad8d63c790f6b0d17`，共同祖先为 `10ba8f9b4dc2e6023d4a9879ab77b21841babd10`，目标固定为 `348997267d756eab5729bb6b78a275a15d18796a`。普通 `--no-ff --no-commit` merge 涉及上游 344 个提交、594 个文件，138 个文件与 fork 差异重叠；31 个文本冲突均已处理。`VERSION` 对齐为 `0.2.25`。
- 请求重复字段检查与本地 WebSocket 每轮模型权限检查共存；流式和缓冲输出保留错误脱敏、终态校验、计费观测及客户端模型名还原。Claude 轮换令牌重试的三个入口重新绑定实际发送凭据，重试失败可写入对应认证状态，之后再次轮换的凭据不受迟到错误影响。
- OpenAI OAuth 新保存入口委托共用凭据身份 CAS，保留并发模型配置、认证诊断清除和匹配暂停恢复。重试持久化比较完整身份，组织或授权身份变化后不重放旧刷新结果。受限管理员读取、WHAM 单调写入、阈值与配额 429 恢复保持本地边界。
- 账号页面接入上游刷新标识与分组同步，保留每批六个串行用量查询、取消与迟到结果保护、自动模型目录及分项模型配置。批量白名单校验未添加的非法草稿，避免拒绝通配符后误提交空白名单；显式清空会同时清除草稿。
- 三个新增 SQL 保留上游原文：`251_group_force_openai_ultrafast.sql`、`251_group_usage_rollup_nonblocking_build.sql`、`252_channel_pricing_ultrafast_multiplier.sql`。两个 `251` 以完整文件名分别登记。Wire 按合并后的 provider 图重新生成。
- 前端验证：冻结锁文件安装、类型检查、生产构建与 lint 通过；390 个测试文件共 3255 项测试通过，生产依赖审计无告警。Chrome 158 隔离 API 验证覆盖账号列表与额度、创建、编辑失败重试、分组同步、批量白名单纠正保存，以及移动端布局、取消与刷新。
- 数据库升级在工作区 PostgreSQL 15.14 实例中执行：合并前的 303 个迁移升级到 306 个，重复启动仍为 306 个，迁移记录、校验和及执行时间未变，四个新增字段均存在。原生仓储集成测试通过；测试数据使用独立数据库，Redis 使用隔离实例。
- 后端完整 `unit` 与 `integration` 标签套件通过；集成测试通过临时 Go overlay 将三个测试文件的容器启动替换为原生 PostgreSQL 15.14／Redis 8.10.3，测试正文保持不变，每轮使用新数据库。Windows 服务实测首次安装、登录、管理端访问校验、创建／编辑账号及重启后读取持久数据通过。启动检查使用隔离数据库和仓库自带定价文件。
- Go 1.27.4 的 `go vet`、模块校验、golangci-lint 2.14.0（0 issues）、Windows/amd64 和 Linux/amd64 嵌入前端构建通过。两个目标的符号级漏洞扫描均无可达漏洞，8 条依赖层告警未命中可达调用。Node 24.22.2、pnpm 12.18.0，工作区工具链、前端锁文件和手动触发工作流配置保持原样。
- 上游未触及的 335 个 fork 差异路径中，332 个保持原样；其余为本文档、OAuth 新保存入口的数据库回归，以及适配上游签名的 Codex 身份测试。自动用卡、缺失计数窗口推断和滑动选择机制保持退役。
- 验证边界：本机无 Docker，镜像构建与容器启动未验证；Linux 目标仅交叉构建和扫描。真实上游账号与生产服务未参与测试；初次启动远程定价下载曾超时，本地启动检查采用仓库定价文件。
- 安装连接串修复：连接检测、迁移和管理员创建共用运行配置的 DSN 构造器，统一转义所有字符串字段；解析回归复现并修复空密码吞掉 `dbname`、反斜杠丢失及密码内容被当作额外连接参数的问题。16 组真实安装组合通过：自动／网页安装覆盖空密码、普通密码、特殊字符密码及目标库存在／缺失；命令行安装覆盖空密码、普通密码及目标库存在／缺失。普通和特殊字符密码使用 SCRAM 认证；网页入口另验证错误密码拒绝和禁止重复安装。全部组合完成登录、账号保存与重启检查，管理员只写入指定库，`postgres` 库保持无业务表。修复后全后端 `unit`、仓储 `integration`、`go vet`、golangci-lint 及 Windows／Linux 嵌入前端构建再次通过。

### 2026-11-13：同步稳定版 `v0.2.21`

- 合并前恢复基点为 `5d2bc058e6cbec272bfaaa4f2bf5d5ad88805798`，共同祖先为 `dece26153621959ccd7635814f4b2d08304e681a`，目标固定为 `10ba8f9b4dc2e6023d4a9879ab77b21841babd10`。普通 `--no-ff --no-commit` merge 涉及上游 194 个提交、607 个路径，100 个路径与 fork 差异重叠；试合并与实际合并均为 24 个冲突文件。
- WebSocket 组合逐轮下行状态、逐轮首 token 口径、后续轮限流关闭及联网搜索换连；完整重放输出在共用结果构造器中收集。GPT SSE 聚合保留本地终态和工具恢复逻辑并接入 instructions 回显；Claude 缓冲读取共用已有带超时行泵，接入上游 SSE 限额，清理自动合并产生的重复状态处理。错误透传规则重构后的共用出口继续脱敏。
- 配额读取组合上游受限管理员验权与本地快照代际、阈值恢复语义，受限只读请求不恢复调度；自动用卡服务与通知机制维持退役。保留本地 Antigravity 单 URL 重试结构，接入上游按图像模型处理 INTERNAL 500 的规则。Wire 按合并后的 provider 图重新生成。
- 账号列表刷新采用上游保留现有行的行为，并保留 fork 的复选框选择和表单状态保护；新增生图尺寸档位与本地动态主模型选择并存。222 个上游未触及的 fork 差异路径中，217 个保持原样，其余 5 个为本轮批准的 Go 版本配置及维护文档。
- Go 使用 `1.27.4`，三个 Dockerfile、CI 版本断言及开发文档一致；修复已核实的 `GO-2026-6859` 标准库漏洞。Node `24.22.2`、pnpm `9.15.9`；Vue I18n 与消息编译器 `11.4.16`，保留 fork 的依赖安全升级与覆盖规则。标签源码 `VERSION` 为 `0.2.20`，工作树对齐为 `0.2.21`。
- 三个新增 SQL 迁移保留上游原文：`249_add_usage_logs_api_key_cost_index_notx.sql`、`249_mcp_oauth.sql`、`250_openai_cache_write_ttl.sql`。迁移器以完整文件名登记，因此两个 `249` 文件均执行；`250` 的上游 EOF 空行保留以保证迁移校验和一致。内存预算配置键为 `gateway.request_body_memory_budget_bytes`，管理 MCP 由 `mcp.public_url` 显式启用。
- 验证：Go 1.27.4 全后端 `go test -tags=unit ./... -count=1 -timeout=15m -p=4` 通过，另验证受限用量读取保持停调、普通管理员读取继续恢复的回归；`go vet`、模块校验、Windows 服务端构建和 Linux/amd64 嵌入前端构建通过。前端冻结锁文件安装、类型检查、385 个文件共 3106 项 Vitest、生产构建通过；Chrome 157 的隔离 API 页面检查覆盖账号刷新保留行、配额颜色、创建／编辑弹窗、生图档位、设置页浮动保存按钮及窄视口，页面无未捕获异常。Windows 与 Linux 目标符号级扫描无可达漏洞；`x/image` 与 `x/crypto` 合计 6 条仅模块级告警，未命中可达调用。前端生产依赖审计通过既有例外校验。
- 数据库：使用工作区 PostgreSQL `15.14` 独立测试实例，受限管理员仓储／服务／处理器数据库测试通过；真实执行 300 个旧迁移建立基线，再执行 3 个新增迁移及重复启动校验，确认 OAuth 表、缓存 TTL 字段和并发建立的有效索引。此结果覆盖隔离数据库迁移，不代表生产数据规模下的索引耗时或生产升级。
- 本地测试通过命令级 PATH 使用工作区 Go、Node、pnpm 和 Git 自带 `sh`，阿里云 SDK 假端点的代理排除项包含随机端口。完整 `integration` 标签套件依赖 Docker，本机无 Docker；本轮使用上述原生隔离 PostgreSQL 验证，未运行 Docker 镜像构建和生产服务联调。

### 2026-11-01：同步稳定版 `v0.2.19`

- 起点为安全修复提交 `30daab4ed5eb2ffc090185adc391586376213a90`，共同祖先为 `b0a02a3304a0a78cdd003ddda1dd23ba02c03084`，上游固定到标签提交 `dece26153621959ccd7635814f4b2d08304e681a`。采用普通 `--no-ff --no-commit` merge；上游侧 115 个提交、353 个变更文件，其中 61 个文件与 fork 改动重叠。上游 `main` 在该标签之后的管理 MCP/OAuth 等 16 个提交不在本轮范围内。
- 虚拟试合并与实际合并均出现 7 个冲突文件：`backend/go.sum`、`backend/internal/repository/account_repo.go`、`backend/internal/service/admin_account.go`、`backend/internal/service/openai_gateway_chat_completions.go`、`backend/internal/service/openai_gateway_messages.go`、`frontend/package.json`、`frontend/pnpm-lock.yaml`。
- 账号仓储将上游的受限管理员事务作用域与 fork 的 Codex 429 状态清除、原子 outbox 及单调额度更新组合；额外字段更新在共用的 `updateExtraGuarded` 层切换事务作用域，覆盖普通更新和带代际守卫的更新。创建账号后的隐私设置在事务提交后启动，同时保留调用方接管标记、独立账号副本和后台上下文。阈值协调在普通管理员路径仍同步完成，在受限管理员事务路径延迟到提交成功后执行，避免独立连接等待外层行锁及提前发布运行态；回滚和提交失败不执行协调。
- 缓冲 Responses 读取器同时保留上游 Grok 原始模型审计返回值与 fork 原始 payload 图片计数器，调用方按合并后的签名适配。自动合并后的 OAuth 模型清单分支补齐新增的请求返回槽位；新增受限管理员用量投影从服务层记录读取账号 ID，普通用户用量 DTO 继续不含该字段。新增测试夹具补齐 fork 现有的 `RateLimitService` 构造参数，Wire 使用 `v0.7.0` 重新生成。
- 保留 Go `1.27.3`、Node `24.22.2`、pnpm `9.15.9` 和本轮前已验证的安全依赖：`lib/pq 1.12.3`、`x/net 0.62.0`、DOMPurify `3.4.17`、`follow-redirects 1.16.2`、Vue I18n/消息编译器 `11.4.14`、`decode-uri-component 0.5.1`。上游稳定版的前端依赖变更已由 fork 安全升级覆盖，前端清单与锁文件保持本轮起点内容。标签源码的 `VERSION` 为 `0.2.18`，本地工作树对齐为 `0.2.19`。
- 接入稳定版的流式计费收尾、Vertex 账号额度、生图权限门、按实际出图张数计费、按操作与资源范围授权的管理员 API Key、Grok 模型目录诊断等改动。按用户确认采用 Grok Fast 官方默认价卡修正；新的 `image_count_billing` 开关默认关闭。
- 迁移 `246`～`248` 保持上游原文。`246` 将已有 Gemini/Antigravity 分组的生图开关设为开启，Composite 分组不在该更新范围内，关闭的 Composite 分组会被新权限门拒绝 Gemini 生图。此处记录升级行为，本轮不处理生产数据。
- 专项检查确认 247 个上游本轮未触及的 fork 差异路径保持原样，凭据/用量脱敏、安全版本及退役功能删除状态保留；新增回归覆盖在 bucket 版本不变时，账号阈值与 WHAM 元数据更新对进程内快照的失效与刷新，以及阈值协调在事务提交、回滚、提交失败时的执行边界。
- 验证：后端构建、全后端 `go test -tags=unit ./... -count=1 -timeout=15m -p=4`、关键定向回归、Linux/amd64 嵌入前端构建通过；前端冻结锁文件安装、类型检查、376 个测试文件共 3007 项 Vitest 测试、生产构建通过，并实际渲染检查本地静态预览登录页。后端符号级漏洞扫描无未批准的可达漏洞，前端生产依赖审计例外校验通过（保留现有两条 `xlsx` 例外）。gofmt 和 `git diff --check` 通过。
- 未验证项：本机没有 Docker 命令，未运行隔离数据库集成测试；需要 `SCOPED_ADMIN_TEST_DSN` 的真实 PostgreSQL 测试按缺少隔离测试库跳过。迁移源文件与上游一致，静态迁移契约测试通过，这不代表已执行真实数据库迁移。

### 2026-10-17：同步至上游 `b0a02a330`（v0.2.14～v0.2.17）

- 本轮起始环境异常：工作区 `D:\ZCodeProject\Sub2API` 此前被清空（原因不明，回收站无可恢复内容），从 GitHub 重新克隆后继续（本地无未推送提交，fork main 与 origin 一致在 `5d9869a97`）。工作区级非 git 资产（`.toolchains/`、AGENTS.md、pnpm 守护 shim、`ssh-server (secret).txt` 等）本轮全部重建。从本地节点 `5d9869a97` 以普通 `--no-ff` merge 合入上游 main 顶端 `b0a02a330`（共同祖先即上一同步点 `b8dece900`/`v0.2.13`，上游侧 281 个提交、552 文件 +40763/−2728）；覆盖 `v0.2.14`～`v0.2.17` 四个标签。回滚点为合并前提交 `5d9869a97`（未建分支）。合并提交 [`86f2f69ff`](https://github.com/CarterLeeAlt/sub2api/commit/86f2f69ff)，**提交后未推送**。
- `git merge-tree` 试合并预测 7 个冲突文件、8 个冲突块，与实际完全一致。上一轮预告的 `OpenAIReferralCell.vue` / `useSwipeSelect.ts` modify/delete 冲突**未发生**——上游这 281 个提交从未触碰这两个已删文件，fork 删除干净保留。上游侧仅删除 2 个合作方 logo 图片。
- **max_tokens 钳制语义决策（用户拍板，2026-10-17）**：apicompat 三条转换路径（Anthropic→Responses、ChatCompletions→Responses、ChatCompletions→Anthropic bridge）**采用上游 v0.2.17 的可配置下限钳制**（`gateway.min_output_tokens`，默认 128、配置最低 16，服务层经 `configuredMinOutputTokens` 传入 `*WithMinOutputTokens` 变体），**取代** fork `613606f8c` 的“显式小 max_tokens 直通不钳制”决定（该决定当年未登记 CUSTOM，见该提交信息 apicompat 段）。依据：上游已把原硬编码 128 钳制升级为可配置项，符合 FORK_NOTES“上游已有等价实现即跟进”约定；如需贴近原直通语义，部署配置设 `gateway.min_output_tokens: 16`。受影响测试已对齐：apicompat 三处 fork 直通断言改为钳制断言（`chatcompletions_anthropic_bridge_test.go`/`anthropic_responses_test.go` 整文件取上游版本——差异仅此；`chatcompletions_responses_test.go` 仅改 max_tokens 子测试断言、保留 fork 独有 `TestResponsesToChatCompletions_CustomToolCall`）；`openai_responses_ingress_compat_test.go` 的 64→128 断言随新语义修正。
- 其余冲突解决：`apicompat/types.go` 取上游侧（新增 `DefaultMinMaxOutputTokens`/`minMaxOutputTokens` 常量）；`settings.authSourceDefaults.spec.ts` 三处取上游平台清单重构（13 平台数组 + `listPlatformIds()` 完全覆盖 fork 上轮手写的 6 平台）；`EditAccountModal.vue` 取上游侧（fork 的 DeepSeek 无 Coding Plan 归一化被上游 `resolveProviderAccountMode` 完整覆盖——内置目录中 deepseek 仅 `payg` 模式、`default_mode: 'payg'`，旧 coding 数据自动回落）；`wire_gen.go` 手工并集后用 wire v0.7.0 重新生成定稿（手工并集误保留了上游 `openAIQuotaAutoResetService` 实参，wire 按合并后的 provider 图生成时自动纠正）。
- **自动用卡维持删除（延续 fork 政策，非合并事故）**：本轮专门核查了 `OpenAIQuotaAutoResetService` 接线在上游 `wire.go`/`handler/wire.go`/`service/wire.go` 的“缺失”，确认这是 fork CUSTOM-014 的既定替代（快照服务只读、无消费能力），且上游对该实现文件自基点起零改动，合并按 fork 删除保留；与上游 wire 三文件的差异全部是 fork 有意分歧，无需修复。
- 上游主要新能力随合并接入：Cline（ClinePass 订阅/积分计费）与 Command Code（按模型自动分流）两平台，平台清单驱动表单/转发/探测；Gemini 显式上下文缓存（AI Studio/Vertex/自建网关，迁移 `243`～`245`）与 Vertex Agent Platform API Key 认证；Gemini 4 Argon（Antigravity/Gemini API/CLI）；Claude Haiku 5.5 全链路适配；`gateway.min_output_tokens` 可配置最小输出；临时不可调度规则作用域（整账号 vs 单模型冷却）；用量页单请求输出 TPS；OpenAI API Key 账号 Web Search 模拟；v0.2.14 安全修复（全新安装随机管理员邮箱——仅影响全新安装、EasyPay 回调伪造封堵）；支付退款/易支付查单/Stripe client_secret 等资金链路修复。
- `backend/go.mod` Go 版本 1.27.0→1.27.2，`Dockerfile` 自动合并为 `golang:1.27.2-alpine`（CUSTOM-003 严格一致约束自动满足）；新增迁移 4 个（`242_drop_platform_check_constraints.sql`、`242_group_i18n.sql`——上游自身两个 242 撞号、`243_gemini_cached_contents.sql`、`244_gemini_cached_contents_channel_usage.sql`、`245_gemini_cached_contents_mutation_lease.sql`），`backend/cmd/server/VERSION` 随上游为 `0.2.17`。
- 验证：`go build ./...` 通过；全后端 `go test -tags=unit ./...` 首轮仅 1 项失败（上述 ingress 兼容测试的 64/128 断言），修正后 `internal/service` 整包复跑通过（其余 57 包首轮全绿）；golangci-lint **v2.14.0**（本轮起与 CI 同版本，上游从 2.13.0 升级）`0 issues`；gofmt 干净；前端 `vue-tsc --noEmit` 通过、Vitest 全量 **2864 项**全部通过（含本次冲突涉及的 platform spec 与账号弹窗 spec）。工具链为工作区 `.toolchains/` 便携版（Go 1.27.2、Node 20.19.5、pnpm 9.15.9、golangci-lint v2.14.0，均与当前 CI 对齐）；pnpm store/缓存全部锚定工作区内。

### 2026-10-03：同步至上游 `b8dece900`（v0.2.10～v0.2.13）

- 从本地节点 `8f5b9c424` 以普通 `--no-ff` merge 合入上游 main 顶端 `b8dece900`（共同祖先即上一同步点 `9a62841fd`/`v0.2.9`，上游侧 95 个提交、310 文件 +14905/−915，`go.mod`/`go.sum` 零变化，前端仅 axios 1.20.0 安全升级）；覆盖 `v0.2.10`～`v0.2.13` 四个标签，main 顶端距 `v0.2.13` 标签仅 1 个 VERSION 同步提交。自本轮起按项目指令分支策略不再创建备份分支，回滚点为合并前提交 `8f5b9c424`；`git merge-tree` 试合并预测 3 个冲突文件，与实际一致。合并提交 [`c9bce6cb6`](https://github.com/CarterLeeAlt/sub2api/commit/c9bce6cb6)。
- 上游主要新能力随合并接入：Claude 原生限额重置次数查询/兑换（新文件族 `claude_reset_credits.go`/`claude_reset_redeem.go`/`ClaudeResetCreditsCell.vue`，独立于 fork 的 Codex 重置卡）、TypeSafe 平台一等支持与 Jev System One（迁移 `241_add_typesafe_platform.sql` + 校验/审计加固 + API-key 账号上游计费探查）、计费并发 in-flight 余额预留与未定价别名计费回退、API Key 删除后结算兜底（迁移 `241_add_payment_order_bonus_amount.sql` 为充值赠送阶梯）、GPT-6.1 Sol/Astra Ultrafast/Claude Sonnet 5.5/Codex 订阅套餐识别、composite 路由模型所有权强制（`account_model_not_owned`）与 WS 别名 composite 路由解析、Claude-Code-only 分组的 OpenAI 兼容入口改走降级分组、邮箱验证码原子尝试 + 单次哈希重置 token、antigravity 上游错误体脱敏、antigravity 首内容前 keepalive（固定 15s + 2min 上限）、风控用户白名单、API Key 创建数量/频率限制、账号优先级行内快调、充值赠送阶梯 + 折扣模式、Grok CLI 身份头修正、白名单模型映射冲突预防。
- 3 处文本冲突均为双方并行新增，取并集解决：
  - `openai_ws_forwarder_ingress.go`：同一位置双方各加一个变量声明——保留 fork `currentAccountIdentitySourceRaw`（failover 重放基准）与上游 `currentClientPayload`（admission hooks 客户端模型候选），并采纳上游 `hooks.BeforeRequest` 调用点改传 `rawForHash` 的两处改动；fork 的生图并发槽、归属校验、turn-state 回带守卫与指纹收敛生产点均在同一文件其他区域自动合并完好。
  - `frontend/src/i18n/locales/en|zh/admin/accounts.ts`：保留 fork `autoPauseManagedByAccountThresholdHint`（CUSTOM-006）与上游 `claudeResetCredits` 整块文案；**丢弃上游同块携带的 `autoResetCredit` 文案**（fork 政策维持自动用卡删除）。
- **自动用卡维持删除**：上游本轮在 i18n 冲突块内携带的 `autoResetCredit` 键按 fork 政策剔除；合并后全仓 `auto.?reset.?credit` 大小写不敏感检索零残留（仅 FORK_NOTES 文档提及）。
- 上游新测试适配 fork 契约（2 处）：`claude_reset_redeem_test.go` 的 `redeemLeaseStub` 补 `RenewLeaderLock` 方法（fork `LeaderLockCache` 接口含续期语义，上游接口没有；桩实现为 held key 续期成功、`fail` 时同样报错，该功能仅调用 `TryAcquireLeaderLock`，续期不被上游测试逻辑触达）；`settings.authSourceDefaults.spec.ts` 平台清单 5→6（上游 `settings.ts` 的 `PLATFORMS` 加入 `typesafe`，fixture 补 `typesafe` 全 null 项、两处 `toHaveLength(5)` 改 6）。
- fork 重点定制完好性（合并树逐项核验）：`ratelimit_service.go`、`account_repo.go`、`scheduler_cache.go`、`openai_quota_service*.go`、`openai_quota_snapshot_refresh.go`、`OpenAIQuotaResetCell.vue`、`upstream_models_openai_oauth.go`、`openai_images_responses.go`、`openai_gateway_response_handling.go` 本轮上游均未触碰；CUSTOM-006 阈值块在 `openai_gateway_scheduling.go` 的调用点完好（仅因上游 +10 行 composite 所有权检查整体下移）；CUSTOM-016 的 3s 测试窗口在两个 antigravity 测试文件完好——上游首内容前 keepalive（`antigravityCompatPreContentKeepaliveInterval` 15s）与既有 `StreamKeepaliveInterval` 配置驱动 ticker 确认共存，fork 测试先写有效数据再等 ticker，不受影响；设置键 `openai_codex_pat_reset_credits_enabled` 与上游新键（充值阶梯/风控白名单/typesafe 配额）在 `setting_parse.go`/`api_contract_test.go` 并存；`wire_gen.go` 的 fork 接线（thresholdReconciler/OpenAIQuotaSnapshotRefresh/referral）完好。
- 新增迁移 2 个（`241_add_payment_order_bonus_amount.sql`、`241_add_typesafe_platform.sql`），fork 自有最高 239、上游既有最高 240，无撞号；`backend/cmd/server/VERSION` 自动合并为 `0.2.13`。
- 验证：`go build ./...`、`go vet ./...`（修正 redeemLeaseStub 接口适配后通过）、golangci-lint 2.13.0 `0 issues`、全后端 `go test -tags=unit ./... -count=1` 通过、antigravity/Claude reset 定向复跑通过；前端 `lint:check`（1 个既有警告）、`vue-tsc --noEmit`、Vitest 全量 **339 文件 2609 项**通过（首轮 3 项失败为 fork spec 钉死 5 平台与上游 typesafe 新平台的适配问题，修正后复跑全绿）、i18n 完整性检查 + Vite 生产构建通过（既有大 chunk 警告）。工具链为工作区 `.toolchains/` 便携版（Go 1.27.0、Node 22.20.0、pnpm 10.34.5、golangci-lint 2.13.0）。
- 后续提交 [`bb56fbdc0`](https://github.com/CarterLeeAlt/sub2api/commit/bb56fbdc0)：按用户要求隐藏账号列表的 Codex points 与 referral 邀请展示（v0.2.8 合并引入）。`OpenAIQuotaResetCell.vue` 移除点数按钮、`OpenAIReferralCell` 引用及 credits 展示死代码（`readCachedCredits`/`creditsDisplay`/`creditsButtonTitle`/`updateCredits`/`creditsCacheWarning`）；`OpenAIReferralCell.vue` 及其 2 个 spec 文件删除（回收站）；fork `spark_shadow.spec.ts` 删除「Codex 点数」describe 与重置成功用例中的点数断言。后端 `codex_credits_snapshot` 快照缓存与 API 契约保持不动，仅前端不渲染。**后续上游同步不得恢复该展示**；上游对 `OpenAIReferralCell.vue` 的改动将因文件删除产生 modify/delete 冲突，按本条保持删除。

### 2026-09-28：同步至上游 `9a62841fd`（v0.2.8/v0.2.9）

- 从本地节点 `cbf38153b` 以普通 `--no-ff` merge 合入上游 main 顶端 `9a62841fd`（共同祖先即上一同步点 `aea725f2`/`v0.2.7`，上游侧 308 个提交、540 文件 +150 新文件，`go.mod`/`go.sum` 零变化）；覆盖 `v0.2.8`/`v0.2.9` 两个标签，main 顶端距 `v0.2.9` 标签仅 1 个 VERSION 同步提交。合并前创建备份分支 `backup/pre-upstream-merge-20260928-cbf38153`，`git merge-tree` 试合并预测 33 个冲突文件，实际一致。合并提交 [`c5dcfdadd`](https://github.com/CarterLeeAlt/sub2api/commit/c5dcfdadd)。
- 上游主要新能力随合并接入：OpenCode Go 官方用量窗口查询与自动刷新（服务/repo/handler/settings/前端全链路，默认全局关闭）、Codex points（`/wham/usage` 的 `credits`，独立于重置卡）展示 + referral 邀请管理（新 `OpenAIReferralClient`，`NewOpenAIQuotaService` 增第 5 参）、Claude Code CLI 版本号自动同步服务（fork 于后续提交放缓至 48h）、TypeSafe content-audit 独立引擎（迁移 `238b`）、channel 推理强度计费乘数（迁移 `239`）、affiliate 线下提现幂等（迁移 `240`）、备份月度归档、滚动日志保留、simple mode API-key 消费窗口、group 白名单通配符、GPT-6 Sol/Luna + Claude Opus 5.5（1M ctx）+ Grok 4.7 模型注册、Cloudflare 1010 不再计入账号 403 罢免、上游调度粘性命中二元组重构（`selectAccountForModelWithExclusionsStickyHit`/`markStickySessionHit`）与 `openAIQuotaWindowResetPending` 未来重置放行。
- **自动用卡维持删除**：上游继续演进 fork 已删除的 `openai_quota_auto_reset.go`（查询失败退避 + 调度通知冷却 +64 行、测试 +141 行），按 fork 政策保持删除；上游自动合并带入的调度投影键（`scheduler_cache.go` 的 4 个 `OpenAIAutoResetCredit*ExtraKey`）、投影测试 `TestSchedulerMetadataPayload_KeepsOpenAIAutoResetCreditFields`、`openai_gateway_scheduling.go` 的 `notifyOpenAIAutoResetFromScheduler` 调用（落在 fork 删除区域）、`ResetCreditTargeted` 及其新测试全部清理。合并后全仓 auto-reset 符号零残留（grep 复核）。
- `openai_gateway_scheduling.go`（唯一实质重构冲突）：采纳上游粘性命中重构与放行修复，保留 fork 的账号阈值最高优先级块（`EvaluateAccountSchedulingThreshold`），不恢复 auto-reset 调用。教训：`git checkout --ours/--theirs` 会整文件回退、抹掉已自动合并的改动，冲突文件一律用 `git checkout -m` 恢复冲突态后按块解决（本轮 scheduling 文件与 i18n channels.ts 各踩了一次并重做）。
- `OpenAIQuotaResetCell.vue`（前端语义合并重点）：以 fork CUSTOM-014 严格语义为基底（extra 水合、30 分钟新鲜度、fail-closed 未知态、PAT 门禁、影子禁重置），叠加上游 points 按钮 + `OpenAIReferralCell` + 账号切换守卫（`accountID` 捕获比对）；丢弃上游 auto-reset 状态徽章。上游把重置卡计数按钮 en 文案 `Credits` 改名 `Resets`（新增 Points 按钮后避免歧义），fork 钉住 spec 同步更新。
- `openai_quota_service.go`：共存 fork `OpenAIResetCreditSnapshot` 严格 CAS（`cacheResetCreditsSnapshotAt`）与上游 `OpenAICredits`/`openAICreditsSnapshot`/`CacheCreditsSnapshot`（handler 手动刷新路径调用）；`CachePostResetSnapshot` 保持 fork 语义（仅 CAS 写重置卡，不盲写窗口），上游版本引用的 `buildOpenAIAutoResetUsageUpdates` 在已删除文件中。`account_repo.go`：上游新增 `codex_credits_snapshot`/`codex_referral_snapshot` 并入 fork 改写后的 `schedulerNeutralExtraKeys`。
- **迁移撞号（无害，已查明）**：fork 自有 `239_backfill_codex_fingerprint_seed_setup_token.sql` 与上游新 `239_channel_reasoning_effort_multipliers.sql` 同号；`migrations_runner.go` 以 filename 为主键记录与校验，按名不按号，两者均会执行且 schema 操作独立。fork 文件保持原名不动（改名会被视为新迁移重跑）。上游自身已有双 238 先例。
- 上游新测试适配 fork 契约：`openai_quota_credits_test.go` 6 个 fixture 补 `"rate_limit":null`（fork `queryUsage` 强制字段在场，显式 null 才是权威无窗口——CUSTOM-006 语义）；`account_usage_service_batch_test.go` 适配 fork `GetUsageBatch` 四值签名（recoveredAccountIDs）；5 处 `NewOpenAIQuotaService` 调用补第 5 参 `nil`；`UsageProgressBar.spec.ts` 采纳上游 idle 倒计时断言反转（有未来 `resetsAt` 显示倒计时而非"现在"）。
- settings 全家桶（`setting_handler*.go`/`setting_parse.go`/`settings_view.go`/`dto/settings.go`/前端 settings 三件套 + `SettingsView.vue`）：fork `OpenAICodexPATResetCreditsEnabled` 开关与上游 TypeSafe 引擎/日志保留/OpenCode Go 刷新/Claude sync 新设置同区共存；`api_contract_test.go` 双方新增键共存。
- `backend/cmd/server/VERSION`：merge commit 中置 `0.2.9`。
- 验证：`go build ./...`、`go vet ./...`、golangci-lint 2.13.0 `0 issues`、全后端 `go test -tags=unit ./...`（`internal/service` 定向复跑两次全绿，首次失败为上游 credits 测试与 fork 字段在场契约的适配问题）、前端 `lint:check`（1 个既有警告）、`vue-tsc --noEmit`、Vitest 全量 **336 文件 2522 项**通过、i18n 完整性检查、Vite 生产构建通过（既有大 chunk 警告）。全量 Vitest 曾出现一次 `AccountsView.selectAllResults.spec` 的 unhandled rejection（涉及文件均与 fork HEAD 一致、上游未触碰，单独重跑通过，判定为全量运行下的既有异步时序噪声）。工具链为工作区 `.toolchains/` 便携版（Go 1.27.0、Node 22.20.0、pnpm 10.34.5、golangci-lint 2.13.0）。
- 后续提交：[`c44748524`](https://github.com/CarterLeeAlt/sub2api/commit/c44748524) 将上游 Claude Code 版本同步间隔从 1h 放缓至 48h（与 `openAICodexVersionSyncInterval` 的 `ee8e18e80` 口径一致，en/zh 提示文案同步）。

### 2026-09-23：同步至上游 `aea725f2`（v0.2.7）

- 从本地节点 `f94eedad5` 以普通 `--no-ff` merge 合入上游 `v0.2.7` 标签提交 `aea725f2`（共同祖先即上一同步点 `881f32026`/`v0.2.5`，上游侧 70 个提交、127 文件 +7229/−390，**无新增迁移**）；合并前创建备份分支 `backup/pre-upstream-merge-20260923-f94eedad`，`git merge-tree` 试合并确认仅 3 个冲突文件，均在预测内。合并提交 [`03977ef07`](https://github.com/CarterLeeAlt/sub2api/commit/03977ef07)。
- **本次刻意合并到标签而非 main 顶端（经用户确认）**：上游 `v0.2.7` 之后 main 又积累 157 个未发版提交（`VERSION` 停在 0.2.7，`v0.2.6` 被跳过）。这 157 个提交留待下次同步，内容包括：Cloudflare 1010 不再禁用 OpenCode/CC 账号、Codex credits 展示与 referral 邀请（触碰 `openai_quota_service.go`/`account_repo.go`/`OpenAIQuotaResetCell.vue`）、TypeSafe content-audit 引擎与 billing reasoning effort multipliers（各含新迁移）、plugin HostService 结构化账号元数据（`29eead9`）、流终态结束/心跳外移/模型别名恢复、非高级调度选号决策（#7427）、apicompat `function_call_arguments.done` 补参数（#7272）等。
- 上游主要变更随合并接入：Seedance/Ark 原生视频任务 API（v0.2.7 本体 `aba3452`，账号弹窗 endpoint capability 增 `seedance`）、CN coding-plan 配额耗尽 403 按 429 口径停调（`db8692d`，`handle403` 新分支 + `ratelimit_cn_providers.go` 判定/处理函数）、paused 账号继续刷新 OAuth token（`8e34ca5`，`ListOAuthRefreshCandidatePage` 移除 `schedulable = TRUE` 过滤）、plugin 通用宿主服务与只读状态桥（`c63bd14`，`NewPluginManager` 增 `pluginKVStore` 参数 + `SetAccountDirectory`）、manifest 解析去重与 key 校验保留（`2f16e09`/`31f3003`，落 `openai_codex_models_service.go`）、客户端取消后持久化响应亲和（`d7ee1ab`）、分组用量汇总去全表扫（`18d483c`）、developer 角色对严格 Chat 上游归一化（`18bfa4b`，新文件 `openai_chat_roles.go`）、grpc v1.83.2（`611c30f`，与 fork `f94eedad5` 同值自动合并）及一批前端 UX 修复。
- 3 处文本冲突逐文件处理：
  - `openai_gateway_response_handling.go`：fork（2026-09-14 审查轮）与上游 `d7ee1ab` 对**同一生产问题**（非流式客户端断开后 bind ctx 已取消、Redis 绑定写失败）各自实现了 `WithoutCancel` + `openAIWSStateStoreRedisTimeout` 预算；采纳上游 `bindBaseCtx`/`bindCtx` 结构（`context.Background()` 兜底为等价超集，后续调用已按上游 `bindCtx` 引用），fork 回归 `TestBindHTTPResponseAccount_SurvivesCanceledRequestContext` 在上游实现下通过。
  - `EditAccountModal.spec.ts`：双方在文件同一位置各自新增用例，fork CUSTOM-006 两个测试（阈值覆盖开关、运行时刷新不覆盖编辑）与上游 Seedance capability 测试并存。
  - `ChannelMonitorView.grok.spec.ts`：上游把 provider 数断言 8 改硬编码 10，fork `f1ebcf43b` 已改为 `PROVIDERS.length` 自适应；取 fork 写法。
- 语义复核确认的并存点：`handle403` 的 CN 配额耗尽分支独立于 fork OpenAI OAuth 429 结构化/CAS 逻辑（handle429 未被上游触碰）；`ListOAuthRefreshCandidatePage` 移除 `schedulable` 过滤只扩大 token 刷新候选集，调度查询与停调/阈值状态不受影响；Seedance 平台接入保留 CUSTOM-011 的 `account-setting-row` 行距与 openai 并发数预填分支；`wire_gen.go` 自动合并后 fork 的 `thresholdReconciler`/`OpenAIQuotaSnapshotRefresh` 接线完整；developer 角色归一化带 `AccountTypeAPIKey` 门控，与 `codex-auto-*` 透传无交集；`18d483c` 分组汇总 SQL 变更未触碰 CUSTOM-008 测试文件，repository 包测试全绿。
- `backend/cmd/server/VERSION`：`v0.2.7` 标签处滞后为 `0.2.5`（同 v0.2.1 先例），merge commit 中手动置 `0.2.7`。
- 验证：`go build ./...`、`go vet ./...`、golangci-lint 2.13.0 `0 issues`、全后端 `go test -tags=unit ./...` 26 包全绿（`internal/service` 314s；首次运行出现 1 次 flaky FAIL，复跑与全量复跑均全绿，按既有 Windows flake 记录处理）；前端 `lint:check`（1 个既有警告）、`vue-tsc --noEmit`、Vitest 全量 **300 文件 2252 项**通过、i18n 完整性检查、Vite 生产构建通过（既有动态导入提示）。工具链为工作区 `.toolchains/` 便携版（Go 1.27.0、Node 22.20.0、pnpm 10.34.5、golangci-lint 2.13.0）。
- 经验记录：本仓 `package.json` 的 `test` script 是裸 `vitest`，非 TTY 且无 `CI` 环境变量时会进入 watch 模式挂住；全量验证需用 `CI=true pnpm test`。

### 2026-09-16：同步至上游 `881f32026`（v0.2.5）

- 从本地节点 `a84260a38` 以普通 `--no-ff` merge 合入上游 main 顶端 `881f32026`（共同祖先即上一同步点 `bdb42e22f`/`v0.2.4`，上游侧 56 个提交、26 项变更，覆盖 `v0.2.5`）；合并前创建备份分支 `backup/pre-upstream-merge-20260916-a84260a38`，`git merge-tree` 试合并确认仅 1 个冲突文件。`backend/cmd/server/VERSION` 自动合并为 `0.2.5`；本轮上游**无新增迁移**、`go.mod`/`go.sum` 零变化。
- 上游主要变更随合并接入：Codex 调度配额窗口 canonical 化（#7074：`openAICanonicalQuotaWindows` 按 window-minutes 归类、相对 `reset_after_seconds` 无有效 `codex_usage_updated_at` 锚点时不再默认 now 而返回 false）、Ollama Cloud 429 异步用量探测与恢复（#6769：`handle429` 在 CN 分支前显式分流、`SetRateLimitedIfLater` 永不缩短冷却、`SetRateLimitedIfUnchanged` 仓储级 CAS、`OllamaCloudUsageService` 注入链在 `wire_gen.go` 前移）、apicompat Responses→Anthropic 文本恢复（#6925：done/terminal 兜底补发缺失文本）与开头 system 合并 + 中段 system/developer 降级 user（#7094/`5255838`）、DeepSeek 官方模型白名单与 `[1m]` 后缀剥离（#6977）、订阅管理批量操作与 `ExtendSubscription` 行锁事务（#7091/`e3cce57`，`routes/admin.go` +1 行）、Antigravity OAuth 令牌缓存键改 `ag:account:<id>` 且失效器兼容清理旧 project 键（#7082）、Responses Lite namespace 声明兼容 `input.additional_tools` 载体（#7126）、调度器 sticky 命中率去重计数与 `LatencyMs` 返回值修复（#7072）、代理凭据显式清空（`*string` 语义，#7111）、Antigravity 刷新部分成功告警（#7076）、注册确认密码（#6654）、API Key 批量编辑（#6691）、API Key 建组按提供者过滤（#7153）、monitor 刷新间隔修正（#7112）、DeepSeek/antigravity/批次图等修复；#7110+#7148 为上游自合并自回退（净零）。
- `ratelimit_service.go`（唯一文本冲突，结构体字段区）：fork 保留 `thresholdReconcileOnce`/`thresholdRetryBase`（CUSTOM-006 启动协调重试），接入上游 `ollamaCloudUsageProbe` 可选探测调度器；`handle429` 的 Ollama 分流位于 fork 的 OpenAI OAuth 重试窗口与 Spark 影子守卫之后、CN 分支之前，fork 结构化 429/WHAM CAS/"只延长"守卫不受影响。
- 语义复核确认的并存点：#7074 窗口解析落在 `openai_gateway_scheduling.go` 独立函数，fork 账号阈值最高优先级与粘性路由无碰撞；#6977 DeepSeek 分支位于 `normalizeOpenAIModelForUpstream` 的 Codex 协议早返回之后，fork `codex-auto-*` 透传语义不变；#7094 归一化与 #6925 恢复逻辑同 fork 审计修复（迟到工具参数丢弃、终态 item ID 复用等）同文件不同函数；i18n `channels.ts` 追加上游订阅批量 key，CUSTOM-010「代理管理」命名保留；`useSwipeSelect.ts`、自动用卡、动态窗口显隐、一次性工作流、分组统计端点均未恢复（上游 #6691 的 KeysView 选择走 DataTable `selectable` 复选框，不依赖已删除的 swipe 组件，与 CUSTOM-009 一致）。
- **批量生图选号优先级方向反转（#7073）经用户确认采纳上游**：`batch_image_public.go` 选号由 Priority 数值大优先改为数值小优先，与常规账号调度语义一致；生产账号若按"大值优先"配置需调换 Priority 值。
- 测试修复：上游新测试 `TestOllamaProbeCallback_StaleLongDoesNotOverrideNewShort` 在 Windows 时钟粒度（≈0.5ms）下 re-arm 值可与触发冷却完全相等导致 CAS 指纹无法区分新旧（[987abb352](https://github.com/CarterLeeAlt/sub2api/commit/987abb352) re-arm 值 +1ms，归入 CUSTOM-015 同族）；另修复三个**合并前即存在**的本地测试问题（经 backup 分支复跑判定非合并引入）：monitor 提供者数断言由硬编码 8 改 `PROVIDERS.length`、`GroupsView.codexManifest.spec` 补 `useAuthStore` mock（Pinia 未激活报错）、`KeyUsageView` 环形动画 rAF/定时器链在测试环境拆除后泄漏（组件加动画代数守卫 + spec afterEach 排空 1.15s）。
- 验证：`go build ./...`、`go vet ./...`、golangci-lint 2.13.0 `0 issues`、`go test -tags=unit ./internal/service -count=1` 与全后端 `go test -tags=unit ./...` 通过；前端 `lint:check`（1 个既有警告）、`vue-tsc --noEmit`、Vitest 全量 287 文件 2185 项通过（连续两次 exit=0）、i18n 完整性检查、`vue-tsc -b`、Vite 生产构建通过（既有大 chunk 警告）。工具链为工作区 `.toolchains/` 便携版（Go 1.27.0、Node 22.20.0、golangci-lint 2.13.0）。

### 2026-09-13：同步至上游 `bdb42e22f`（v0.2.4 及其后）

- 从本地节点 `362892752` 以普通 `--no-ff` merge 合入上游 main 顶端 `bdb42e22f`（共同祖先即上一同步点 `578785ee7`/`v0.2.1`，上游侧 323 个提交、688 个文件；覆盖 `v0.2.2`/`v0.2.3`/`v0.2.4` 三个标签及其后 142 个提交）；合并前创建备份分支 `backup/pre-upstream-merge-20260913-36289275`，合并前以 `git merge-tree` 试合并确认 11 个冲突文件。`backend/cmd/server/VERSION` 取上游 `0.2.4`。
- 上游主要新能力随合并接入：OpenCode 平台（Zen/GO 账户类型）、MiniMax 平台、OpenAI 原生 Codex Images 直调端点与 404 回退（`openai_images_direct.go`，`usesCodexDirectImages` 显式白名单）、Codex WS 连接池常驻读循环与线程标识执行作用域、group 模型白名单网关级强制（breaking）、可见模型清单网关取模、站点类型三态开关、管理端用户删除、订阅-用量关联、OpenAI 周成本估算、月/年过期预设等。
- `ratelimit_service.go`（语义抉择）：上游 `5fea83dca` 对"未耗尽 429"改为主张 reset-after 头不能证明耗尽、回落可配置短冷却（避免瞬时 429 长期排除账号），与 fork [`f58caad00`](https://github.com/CarterLeeAlt/sub2api/commit/f58caad00d5d9e7251eeb6ad2d61ce3b9d7609f6) 的"取最长窗口重置点 + 快照提前恢复"兜底互斥；经确认采纳上游语义并移除 fork 兜底块。fork 的 WHAM 快照配额 429 恢复机制（`ReconcileOpenAICodexQuotaRateLimitIfSnapshotUnchanged` 等，作用于 100% 耗尽路径）完整保留；`recoveryThreshold` 参数保留在 `calculateOpenAI429ResetDecision` 签名中（当前仅由结构化 provenance 消费），清除上游遗留的死归一化赋值（golangci-lint ineffassign）。单测同步改写：`TestHandle429_OpenAIQuotaProvenanceUsesEffectiveThreshold` 改为钉 7d=100% 耗尽时 provenance 仍记录账户有效阈值（95），新增 `TestHandle429_OpenAISubThresholdQuota429FallsBackToGenericCooldown` 钉未耗尽回落行为。
- `openai_images_responses.go`（语义合并）：保留上游 `direct` 直调分支结构（`targetURL`/404 回退/头部差异均依赖），在非 direct 分支保留 fork 的 manifest 动态主模型解析（`resolveOpenAIImagesResponsesMainModel` + `buildOpenAIImagesResponsesRequestForMainModel`）；`resolveErr` 命名避免内层 err 遮蔽（lint ineffassign）。
- `upstream_models.go` / `upstream_models_openai_oauth.go`（语义合并）：上游将 `buildOpenAIUpstreamModelsRequest` 重构为 OAuth→`buildOpenAIOAuthUpstreamModelsRequest`/API-key→共享构造器的分发并在管理端同步按钮落地 OAuth 支持；补回合并丢失的上游新函数后，fork 的 `fetchOpenAIOAuthUpstreamModels` 适配为双传输：`s.httpUpstream` 存在时复用上游统一构造器与 `doUpstreamModelsRequest` 并返回原始 body（使上游新增 `TestCodexContextWindowSyncRoundTrip` 等注入式测试可行），否则保留网关 `FetchCodexModelsManifest` 回退（空版本参数与上游 `CodexCanonicalClientVersion()` 解析链一致）；`supported_in_api` 过滤与 `gpt-image-2` 追加规则不变（CUSTOM-001/002 保持 `active`）。
- 11 处文本冲突逐文件处理：`wire_gen.go`/`api_contract_test.go` 的 `NewAdminService` 调用按合并后 24 参签名（上游新增 `cfg` 首参 + fork 保留 `thresholdReconciler`）；`scheduler_cache.go` 取上游注释；`cn_provider_balance_check_service_test.go` 取上游语义（MiniMax coding 进额度探测 `{1,2,4,5}`）+ fork 线程安全 `probedIDs()` 访问器；`plugin_package.go` 取上游 `closeArchive` 闭包（与 fork `08305d028` Windows 句柄修复同语义、含防双重关闭，fork 版可视为 upstreamed）；`EditAccountModal.vue` 取上游 `isCNProviderPlatform`/`opencode_go` 结构并在初始化与保存两处保留 DeepSeek coding→payg 归一化（保存处经 `currentOpenCodeOrCNMode()`）；`onboarding.css` 同时保留 fork 字重 600（自托管字体）与上游 `text-shadow: none`。
- 未恢复自动用卡、一次性生图迁移工作流、Codex 动态窗口显隐与 `useSwipeSelect.ts`；上游新增迁移随合并接入。
- 验证：`go build ./...`、`go vet ./...`、全后端 `go test ./...`（仅 3 个既有 AliyunCaptcha Windows httptest flake，复跑 `internal/repository` 全绿）、CI 门禁同款 `go test -tags=unit ./internal/service -count=1` 全绿；golangci-lint 2.13.0 `0 issues`（修正 2 处 ineffassign）；前端 `pnpm build`（i18n 完整性检查 + vue-tsc + Vite 生产构建）通过。工具链为工作区 `.toolchains/` 便携版（Go 1.27.0、Node 22.20.0、pnpm 10.34.5、golangci-lint 2.13.0）。

### 2026-09-06：同步至上游 `578785ee7`（v0.2.1）

- 从本地节点 `bfc446702` 以普通 `--no-ff` merge 合入上游 `v0.2.1` 标签提交（共同祖先即上一同步点 `2ac784c51a`/`v0.1.185`，上游侧 82 个提交）；合并前创建备份分支 `backup/pre-upstream-merge-20260906-bfc446702`。上游 `v0.2.1` 标签处 VERSION 文件滞后为 `0.2.0`，merge commit 中手动将 `backend/cmd/server/VERSION` 置为 `0.2.1`。
- GPT-6 Astra：合入上游 `3c8be001`（注册 `gpt-6-astra` 与裸别名 `gpt-6` 归一化、1,050,000 上下文、low/medium/high/xhigh/max 推理档、输入 $10/输出 $50 每百万与长上下文阶梯定价、图像输入）、`126ac24c`（ultrafast service tier）与 PR #6628/#6572（同步后 Astra 能力与续聊状态持久化）。`openai_codex_models_service.go`、`pricing_service.go`、`openai_model_alias.go` 均自动合并成功；CUSTOM-001 的 OAuth manifest 权威替换钩子仍由 `upstream_models.go` 调用（`fetchOpenAIOAuthUpstreamModels`），`upstream_models_openai_oauth.go` 本次未被上游触碰。
- 3 处文本冲突，逐文件处理：
  - `backend/cmd/server/VERSION`：手动置 `0.2.1`。
  - `backend/internal/service/admin_account.go`：上游 `708b85a6a` 在账号创建/更新 extra 归一化处新增 `ValidateUpstreamRequestIDHeaderExtra` 校验，同位置叠加在 fork 已删除的自动用卡 `normalizeOpenAIAutoResetCreditExtra` 之上；处理为维持删除自动用卡调用、接入上游新校验（该校验定义于上游新文件 `upstream_request_id.go`，与自动用卡无关）。
  - `frontend/src/views/admin/AccountsView.vue`：上游 `db15e0090` compact 账号列表（`groupsByID`/`accountGroupsForRow`/`accountTableRef`/`dataTableRef` 新声明与 `useTableSelection<AccountListItem>` + `batchUpdate`）整体采纳；fork 的显式复选框选择（CUSTOM-009）等改动位于文件其他区域，未受影响。
- 上游新增迁移 `232_add_usage_log_upstream_request_id.sql`、`233_add_usage_log_upstream_request_id_index_notx.sql`、`234_channel_max_reasoning_effort_multiplier.sql`、`234_group_codex_models_manifest_config.sql`（加上 v0.2.0 的 `232_channel_cache_write_1h_pricing.sql`、`232_group_force_openai_fast.sql`、`232_group_reasoning_effort_over_limit.sql`、`233_group_free_openai_fast.sql`）随合并接入；group 级 Codex manifest 钉定配置（`codex_models_manifest_config`）是 domain/handler/repository 层独立新功能，与 CUSTOM-001 的账号级 manifest 同步并存、互不替代。
- 未恢复自动用卡（`normalizeOpenAIAutoResetCreditExtra` 合并后零引用）、一次性生图迁移工作流、Codex 动态窗口显隐与 `useSwipeSelect.ts`。
- 验证：`CGO_ENABLED=0 go build ./...`、`go vet ./...`、`go test -tags=unit ./internal/service -count=1`（fork 定向回归门禁）与全后端 `go test -tags=unit ./...` 通过；golangci-lint 2.13.0 `0 issues`；前端 `lint:check`、`typecheck`、Vitest 全量、Vite 生产构建通过（详见对应验证记录）。

### 2026-09-05：同步至上游 `2ac784c51a`（v0.1.185）

- 从本地节点 `6019e1d8f` 以普通 `--no-ff` merge 合入上游 `v0.1.185` 标签提交（共同祖先即上一同步点 `7634e3c23b`，上游侧 195 个提交、370 个文件）；合并前创建备份分支 `backup/pre-upstream-merge-20260905-6019e1d8f`。上游 `v0.1.185` 标签打在其 VERSION 同步提交之前，merge commit 中手动将 `backend/cmd/server/VERSION` 置为 `0.1.185`。
- 自动用卡：上游 `5f09442f` 修改了已删除的 `openai_quota_auto_reset*.go`，合并保持删除；其新增的 `CachePostResetSnapshot`（人工重置后缓存完整用量快照）按 fork 语义实现——重置卡仍走严格 `fetched_at` CAS 快照写入，5h/7d 用量窗口不在此盲写 `UpdateExtra`（由恢复路径的 WHAM 单调写入负责）；上游对应测试 `TestCachePostResetSnapshot` 改写为断言 CAS 语义。人工 `ResetCredit` 入口不受影响。
- `ratelimit_service.go`：采纳 Spark 配额 429 模型级 scope（`HandleOpenAICodexSparkRateLimit`）、图像能力丢失模型级冷却（`HandleOpenAIImageCapabilityLoss`）与 Fable 调度阈值模型级 scope；Fable 兜底调用插入 fork 的 `validAccountSchedulingThresholdPause` 提前返回分支，账号级阈值最高优先级与 WHAM 代际 CAS 不变。上游新增的 2 个图像冷却直连测试按 v0.1.179 先例补 `stubOpenAIImagesModelsManifest` 进程内 manifest，隔离动态生图主模型预取网络耗时。
- `openai_gateway_passthrough.go`：接入 `handleOpenAIStreamTerminalAccountSideEffects` 的 `canonicalModel` 变参穿透（服务 Spark 模型级限流）、pre-output SSE keepalive、非流式 200 终止失败判定、TTFT 设置化与上游 endpoint 观测；未恢复任何自动用卡调用。
- `upstream_models.go`：采纳上游 routed catalog 大重构（Models.dev 能力补全、`SyncUpstreamModelCatalog`、`UpstreamModelCatalog` 快照）；fork 的 OpenAI OAuth manifest 钩子适配新的 `([]string, []byte, error)` 签名（manifest 路径不产生 body）。两模型清单机制面向不同账户类型，并存。
- 前端：`ModelWhitelistSelector.vue` 保留 OAuth manifest 权威替换路径，同时接入上游预览模式 `upstream-synced` 事件；`CreateAccountModal.vue`/`SyncUpstreamPreviewParams` 同时保留 CN `account_mode`/`api_protocol` 与上游 `model_mapping`；`UsageProgressBar.vue` 同时保留 fork 的 `displayRemaining` x% left 语义与上游 `labelWidth` 徽章模式。
- 推理强度列：fork 曾在 [`18f5f3a41`](https://github.com/CarterLeeAlt/sub2api/commit/18f5f3a41) 自行实现管理端用量推理强度展示（默认可见）；上游 v0.1.184 起提供超集实现（请求值 + `↳` 映射值、默认隐藏、用户端隐藏映射值、`231_add_usage_log_requested_reasoning_effort.sql`）。本分支采纳上游实现并退役 fork 旧版，`UsageView.vue`、`UsageTable.vue` 及对应测试与上游完全对齐。
- 仓储与重置：采纳 `ResetQuotaUsed` → `ResetQuotaUsedAndClearRateLimitCooldown` 重命名与 SQL 原子清除限流冷却；接入 `231_add_usage_log_native_compaction_v2.sql`、`231_add_usage_log_requested_reasoning_effort.sql`、`231_user_restrict_public_groups.sql` 与 ent user schema 重生成。`update_service.go` 并入版本比较去 hyphen 后缀修复；Docker 手动更新 403 策略保留。
- 工具链：本次验证使用工作区 `.tools/` 便携版 Go 1.27.0、Node 24.18.0、pnpm 9.15.9、golangci-lint 2.13.0。
- 验证：`CGO_ENABLED=0 go build ./...` 通过；`go test -tags=unit ./internal/service -count=1` 全绿；全后端 unit 通过（仅 3 个既有 AliyunCaptcha Windows httptest flake，复跑 `internal/repository` 全绿）；golangci-lint 2.13.0 `0 issues`（修正上游新增测试中弃用别名 `pq.ErrorCode` → `pqerror.Code`）；前端 `lint:check` 通过（保留 1 个既有警告）、`typecheck` 通过、Vitest 251 文件 1821 项通过、Vite 生产构建通过（既有大 chunk 警告）。
- 上游同步预览新增 models.dev 补全请求后，fork 的 `syncPreviewRecordingUpstream` 测试桩改为按 URL 区分响应并仅记录首个模型列表请求。

### 2026-08-26：同步至上游 `7634e3c23b`

- 从本地节点 `4fbcf3188` 以普通 `--no-ff` merge 合入上游 `main` 的 17 个提交，合并提交为 [`24635d431`](https://github.com/CarterLeeAlt/sub2api/commit/24635d431b478b2556b209b74f310d62b0b09f43)；合并前创建备份分支 `backup/pre-upstream-merge-20260826-4fbcf3188`。
- `backend/internal/service/openai_gateway_passthrough.go`：接入上游流式 429 语义分类头处理；保留 fork 删除 `notifyOpenAIAutoReset` 的手动额度策略。
- `backend/internal/service/openai_gateway_scheduling.go`：接入 `session-id` 连字符头、粘性容量溢出的一次性备用路由及不改写持久绑定；保留账号通用 Codex 阈值优先级和现有快照/CAS 调度语义。
- `backend/internal/service/ratelimit_service.go`：接入 Kimi 并发型 403 可恢复处理；保留结构化 OpenAI OAuth 配额 429、当前阈值、WHAM 代际 CAS 和手动重置策略，未恢复任何自动用卡通知或消费路径。
- 接受 Responses 工具调用项 ID 重映射、OAuth 429 配额/瞬时错误分类、邮箱 alias 事务并发守卫、Antigravity `max_tokens` 64000 上限、channel monitor composite 聚合 SQL 修正及对应回归测试。
- 版本文件更新为 `0.1.183`；`backend/go.mod` 与 `Dockerfile` 继续严格使用 Go `1.27.0`。未恢复一次性生图迁移工作流或 `openai_quota_auto_reset*.go` 自动用卡机制；人工确认的 `ResetCredit` 入口保持不变。
- 验证：`internal/pkg/apicompat` 和 `internal/service` unit 定向测试通过；channel monitor 及本次新增 service 回归定向测试通过；golangci-lint 2.13.0 报告 `0 issues`；`CGO_ENABLED=0` 后端构建通过；前端 lint 0 错误（保留 1 个既有未使用测试辅助函数警告）、typecheck 通过、Vitest 246 个文件共 1763 项通过、Vite 生产构建通过。完整 repository unit 包仍有 3 个既有 AliyunCaptcha httptest 用例因 Windows/SDK 本地 HTTP 连接 `unexpected EOF` 失败，非本次合并代码诊断。

### 2026-08-25：同步至上游 `aa2c4e8d1`

- 从本地节点 `85dbae9bd` 精确合入上游 `aa2c4e8d1`，即正式 `v0.1.182` 标签提交 `5a7d46962` 加版本文件同步提交；合并前创建 `backup/pre-upstream-merge-20260825-85dbae9bd`，不追随后续浮动主线。
- `backend/cmd/server/wire_gen.go`：同时保留上游插件仓储/管理器、本地 WHAM/阈值协调器，并接入只读周期额度刷新服务；不创建自动用卡服务。
- `backend/internal/service/account_usage_service.go`：保留同步单调 WHAM 写入、结构化窗口状态和阈值恢复 CAS，同时接入上游 Spark/OpenCode Go 用量兼容；不触发自动用卡。
- `backend/internal/service/openai_gateway_scheduling.go`：保留账号通用阈值的最高优先级和现有调度语义，同时吸收上游平台兼容分支。
- `backend/internal/service/ratelimit_service.go`：保留结构化 429、当前阈值和精确代际 CAS，同时接入上游新增的错误兼容逻辑；移除自动用卡通知。
- `frontend/src/i18n/locales/en/admin/accounts.ts` 与 `frontend/src/i18n/locales/zh/admin/accounts.ts`：保留通用阈值提示，同时接入插件导航文案，不加入自动用卡开关、阈值或状态标签。
- `frontend/src/i18n/locales/zh/common.ts`：同时保留插件导航和“代理管理”中文命名。
- 语义复核继续保留专用 OpenAI OAuth manifest 路径、`supported_in_api` 过滤、权威替换、动态生图主模型与 `gpt-image-2` 规则；删除自动合并后形成的不可达通用 OAuth 请求实现及重复测试。生图请求同时保留动态主模型和上游原样提示词修复。
- 接入插件迁移 `229_plugins.sql`、`230_plugin_artifacts.sql`，Docker 与 `backend/go.mod` 升级到 Go 1.27.0，并保留 commit/SHA 构建标识。插件安装器补充 Windows ZIP 文件句柄关闭，避免提取后重命名失败。
- 合并提交：[`83b0ba43a`](https://github.com/CarterLeeAlt/sub2api/commit/83b0ba43a96f236caeb9ab7b637a85f6284846f7)。周期缓存实现：[`3b609d74b`](https://github.com/CarterLeeAlt/sub2api/commit/3b609d74bd3ba7200d47f0e91fe12f2dd7bec844)。上游可移植性补充：[`08305d028`](https://github.com/CarterLeeAlt/sub2api/commit/08305d0288722b5aa2e54bb9308e5dc30a83c705)。人工重置后处理保留：[`a1caee16c`](https://github.com/CarterLeeAlt/sub2api/commit/a1caee16cca9330bc6b25c52c562c8f431291d87)。
- 本地验证使用 Go 1.27.0：完整 `make test-unit`、`make test-integration`、`go test -tags=unit ./internal/service -count=1` 均通过；golangci-lint 2.13.0 报告 `0 issues`；`make test-frontend` 的 lint 无错误、typecheck 通过、关键套件 166 项通过；完整 Vitest 245 个文件共 1758 项通过；Vite 生产构建和 `CGO_ENABLED=0` 后端构建通过。前端 lint 仅保留一个既有未使用测试辅助函数警告，生产构建仅保留既有大 chunk 警告。

### 2026-08-22：同步至上游 `67380eafd`

- 从共同祖先 `49504adc9` 合入上游主线 164 个提交；上游最近发布标签为 `v0.1.179`，目标节点还包含该标签之后的修复。
- `ratelimit_service.go`：同时保留本地调度阈值恢复的启动协调/重试状态和上游 OpenAI API Key 健康缓存。
- `scheduler_snapshot_bulk_event_test.go`：同时保留本地 metadata-only 账户刷新覆盖和上游国产平台批量事件重建范围覆盖。
- `CreateAccountModal.vue` 及测试：国产平台自适应协议的预览 URL 使用 chat-completions 专用地址，同时保留 `account_mode`、`api_protocol`、Grok 占位符、分组选择器和模型同步凭据预览。
- `openai_images_test.go`：上游 429 同账号重试窗口测试改用进程内 Codex manifest 服务，隔离本地动态生图主模型选择的预取网络耗时，不修改生产重试期限。
- 接入上游迁移 `226_add_usage_log_effective_model_indexes_notx.sql`、`227_composite_routes_add_cn_providers.sql` 和 `228_channel_pricing_multipliers.sql`；部署时继续依赖现有迁移器顺序执行。
- 合并提交：[`962d56ec7`](https://github.com/CarterLeeAlt/sub2api/commit/962d56ec7f816d04ef39cae1a10fdb605b3252f3)。本地验证通过 Go 全量 unit/integration、前端 lint/typecheck、17 个关键及冲突专项 Vitest 文件（290 项）、Vite 生产构建和带 `embed` 的后端编译；Windows Go 1.26.6 的 `go vet` 在 `go/types` facts 导入阶段发生工具链访问冲突，未产生代码诊断，最终静态检查以 GitHub Actions 的 Linux `golangci-lint` 为准。

### 2026-08-16：同步至上游 `baeac1f3d`

合并提交：[`78fe75aa0`](https://github.com/CarterLeeAlt/sub2api/commit/78fe75aa0d5d14f6634ac9bd521ab640ad019248)。

本次同步将上游版本推进到 `v0.1.177`，合入分组用量日汇总与时区迁移、Codex turn state/compaction、OpenAI channel restriction、Responses HTTP/WS 路径增强以及相应后端和前端测试。合并保留了 fork 的 OAuth manifest 模型清单、动态生图主模型、自有 GHCR 工作流、版本徽章、手动更新策略、额度百分比语义和界面定制；Git 合并未产生需要手工解决的文本冲突。

合并后的补充修正包括：Docker Go 构建镜像对齐 `backend/go.mod` 的 `1.26.6`、分组汇总集成测试固定数据库时区，以及账号恢复和账号级 Codex 停调阈值的状态协调。这些后续提交均列入下方提交索引和对应 `CUSTOM` 条目。

### 2026-08-19：同步至上游 `49504adc9`

合并提交：[`8acf06e2b`](https://github.com/CarterLeeAlt/sub2api/commit/8acf06e2b834cf7c5c1eafb8fa235e7d6c352745)。

本次同步将上游版本推进到 `v0.1.178`。上游新增了国产供应商一等支持（Kimi、智谱、DeepSeek 的模式/协议、额度与余额探测）、channel monitor 配额模式、国产渠道时段定价、Team linked 错误处理、远程账号选择器以及相应迁移、后端和前端测试。当前合并保留 fork 的 OAuth manifest 模型同步、动态生图主模型、手动 Docker 更新策略、调度阈值与 WHAM 恢复协调、字体和界面定制。

本次有 3 处文本冲突，按功能逐段合并：

- `backend/internal/service/openai_codex_fingerprint.go`：保留上游持久化 `codex_fingerprint_seed`、账号代际保护、prompt cache 处理和显式模式门控；保留本地头部/JSON/raw 载体一致性测试，并统一使用一次生成的 `turnStartedAtUnixMs`。
- `backend/internal/service/ratelimit_service.go`：保留 fork 的通用调度阈值、WHAM 快照与 CAS 恢复状态，同时接入上游 Team linked 和 CN provider 分支。
- `frontend/src/style.css`：保留 fork 的 Inter/Noto Sans SC 字体和合成策略，同时接入上游 light/dark `color-scheme` 设置。

语义复核补充修正：

- 创建账号的国产模型同步预览现在携带 `account_mode` 和 `api_protocol`，后端写入临时账号凭据后再构造模型列表请求。上游把国产账号的原生 Anthropic 路径定义为 `/v1/messages`，模型同步仍统一使用对应模式的 OpenAI 兼容 `/v1/models`；因此不会把 `/anthropic/v1/models` 当作已支持能力。新增 handler 回归覆盖智谱 coding + anthropic 配置的最终 URL。
- 编辑旧 DeepSeek 账号时将历史 `coding` 值归一化为 `payg`，并在保存路径再次强制归一化；新增回归测试。
- 指纹测试显式声明需要 seed 的 session/full 模式；CN 并发配额探测 fake 使用互斥保护；Grok 模型同步测试更新为匹配上游 switch 实现的源码断言，行为未改变。

验证结论（均使用工作区声明的工具链）：后端 Go 1.26.6 的 `internal/service` 全量 unit 测试通过（242.003s），`internal/repository` 全量 unit 测试通过（8.058s），预览 handler 及协议定向测试通过，带 `unit` 标签的全后端包空测试编译通过；前端 5 个受影响测试文件 83 项通过，`vue-tsc --noEmit`、定向 ESLint 和 Vite 生产构建通过。构建仅保留既有 Browserslist、动态导入和大 chunk 警告。

### 2026-08-13：同步至上游 `fbfdcef81`

合并提交：[`5306cbe37`](https://github.com/CarterLeeAlt/sub2api/commit/5306cbe374b0ffffe19d66690baf21851d0d8959)。

本次上游 `main` 相对共同祖先 `5935e674` 新增 26 个提交；本地 fork 同时保留 35 个独有提交。Git 自动合并无文本冲突，但以下 4 个文件发生语义重叠，按功能逐段合并：

- `backend/internal/service/openai_gateway_usage.go`：保留本地 OpenAI OAuth 动态图片模型和 Codex 用量逻辑，同时接入上游 Group → Channel → 内置的逐模型媒体定价、长上下文开关和 Grok 计费路径；未采用整文件 ours/theirs 覆盖。
- `frontend/src/components/account/AccountUsageCell.vue`：保留本地 OpenAI 用量剩余百分比显示，并接入上游 Grok 免费/付费档位判断。
- `frontend/src/components/account/__tests__/AccountUsageCell.spec.ts`：保留本地 Codex 用量断言，同时合并上游 Grok 快照、Free 和 Lite 覆盖。
- `frontend/src/views/admin/AccountsView.vue`：保留本地账户页布局修改，并接入上游 Grok 用量快照增量刷新和订阅档位展示。

本次同步还保留 fork 的 OAuth manifest 模型清单同步、动态生图主模型选择、自有 GHCR 工作流、手动 Docker 更新策略、字体和账户管理界面定制。后端 `internal/service` 单元测试、受影响前端测试、TypeScript 类型检查和生产构建均通过。

本次新增的版本徽章行为：左上角常驻区域仅显示 `v0.1.175` 形式的版本号，`sha-xxxxxxx` 仅在点击后的下拉详情中显示；对应测试位于 `frontend/src/components/common/__tests__/VersionBadge.spec.ts`。

### 2026-08-12：同步至上游 `5935e674`

合并提交：[`810eef47`](https://github.com/CarterLeeAlt/sub2api/commit/810eef477fee4303645b8d04eda21785dd919ed5)。

本次上游改动与 fork 定制路径没有文本冲突，直接合并后按语义复核：

- 接受上游 Codex 指纹收敛功能，并保持未设置或非法配置时默认使用 `session`；只有显式配置 `off` 才关闭；
- 保留 `CUSTOM-001` 的 OAuth manifest 模型同步及 `CUSTOM-002` 的动态生图主模型选择，现有 fork 测试未被上游重复测试替换；
- 确认常规 Codex 转发会共享同一组指纹 ID 改写请求体和请求头；manifest 获取与自定义 `/v1/images` 路径继续使用各自原有流程；
- 同时合入 Responses HTTP/WS v2 可见 TTFT 修复、HTML 403 免惩罚故障转移、嵌套 usage 解析、`service_tier` 计费和版本 `v0.1.175`；
- 修正指纹代码中把 `off` 描述为默认行为的过时注释，使其与实际默认 `session` 一致；
- Codex/OpenAI 定向 Go 测试、完整 `internal/service` 单元测试、8 个受影响前端测试文件共 114 项测试、类型检查和生产构建均通过。

### 2026-08-12：改为手动 Docker 更新策略

为避免上游的在线二进制更新机制覆盖 fork 定制，版本徽标现在只检查并提示上游 Release 是否有新版，不再提供在线更新、服务重启或版本回退入口。后端更新、回退和回退版本接口默认返回 `403`，Docker 镜像的拉取、重建和回退由维护者在宿主机手动执行。

### 2026-08-11：同步至上游 `1e618dbc`

合并提交：[`9f5bde85`](https://github.com/CarterLeeAlt/sub2api/commit/9f5bde85c49185826ffb4c512e9612a412c81fcf)。

唯一的文本冲突仍位于 `backend/internal/service/account_scheduling_threshold_eval_test.go`。处理结果是：

- 保留本地覆盖两个窗口和边界值的 OpenAI 表驱动百分比测试；
- 保留本地 Anthropic 百分比语义测试，删除上游语义重复的两个简单测试；
- 保留上游新增的 4 个陈旧、已重置和新鲜 Codex 快照测试；
- 将本地测试调用适配到上游新增的 `now` 参数；
- `backend/internal/service/openai_images_responses.go` 自动合并，确认本地动态主模型选择与上游流读取错误故障转移同时保留；
- 稳定化内容审核缓存测试，消除 Windows `1ns` TTL 时序假设；
- 定向 Go 测试、完整 `internal/service` 单元测试、39 项受影响前端测试、类型检查和生产构建均通过。

### 2026-08-10：同步至上游 `10a4c6e3`

合并提交：[`57a1f29f`](https://github.com/CarterLeeAlt/sub2api/commit/57a1f29fc6c71168d6a3a092b4a4611c4e3c58ad)。

唯一的文本冲突位于 `backend/internal/service/account_scheduling_threshold_eval_test.go`。处理结果是：

- 保留本地覆盖 OpenAI 与 Anthropic 的表驱动百分比测试；
- 删除上游语义重复、覆盖范围较窄的测试；
- 接受上游生产实现，因为它与本地阈值修复等价；
- 其余上游变更直接合入。

## 从 GitHub Fork 创建点开始的提交索引

GitHub 仓库元数据中的 `created_at` 为 `2026-08-09T17:14:19Z`。按该时间查询上游 `main`，当时的最新节点为 `48eb3766`。以下记录从这个实际 fork 创建节点开始，并按本仓库 `main` 的 first-parent 历史排列。纯文档维护提交不加入此索引，避免记录文件自身造成无意义的递归更新。

| 顺序 | 提交 | 类型 | 结果 |
| ---: | --- | --- | --- |
| 0 | [`48eb3766`](https://github.com/Wei-Shaw/sub2api/commit/48eb3766d2da817b171b45bb3036d42575e42b8f) | GitHub fork 创建点 | 创建 fork 时上游 `main` 的最新提交，上游版本 `v0.1.173`。 |
| 1 | [`d39b99a3`](https://github.com/CarterLeeAlt/sub2api/commit/d39b99a3bd9339882a0c0c6b9eccea7e45aa52dd) | 修复 | 调度用量统一使用百分比语义；生产改动后来被上游吸收。 |
| 2 | [`2e61f7d4`](https://github.com/CarterLeeAlt/sub2api/commit/2e61f7d4a767e8ad833103c26e853da43b2107c4) | 测试 | 增加 OpenAI 与 Anthropic 调度阈值回归覆盖，当前保留。 |
| 3 | [`40a7694b`](https://github.com/CarterLeeAlt/sub2api/commit/40a7694b2ce8cb9aadf18b340d1a875f253de6f8) | CI | 从 `main` 构建 fork 自有 GHCR 镜像。 |
| 4 | [`e7773796`](https://github.com/CarterLeeAlt/sub2api/commit/e77737963b3f66a961dcb9ebd2dc428023fe5143) | 修复 | 从 Codex manifest 同步 OpenAI OAuth 模型。 |
| 5 | [`ec4e3bc9`](https://github.com/CarterLeeAlt/sub2api/commit/ec4e3bc9cb4075b40b4c21a5b5b48538cc03a22f) | 修复 | 只同步 API 可用模型。 |
| 6 | [`12d73937`](https://github.com/CarterLeeAlt/sub2api/commit/12d7393714d5750f13114e5b150173400abdf7bf) | 测试 | 覆盖 OAuth 模型能力同步。 |
| 7 | [`bf11d250`](https://github.com/CarterLeeAlt/sub2api/commit/bf11d250908d1308bea8a10c8f323927c7b02da1) | 修复 | 将 OAuth manifest 设为权威模型清单。 |
| 8 | [`29f5d98e`](https://github.com/CarterLeeAlt/sub2api/commit/29f5d98e9f8060995a7ec3febf073e35ba6e0589) | 修复 | 生图资格不再依赖固定主模型。 |
| 9 | [`527b3aa5`](https://github.com/CarterLeeAlt/sub2api/commit/527b3aa55b1dfbb4575bd25c8d39ad8e0b090ab4) | 功能 | 从 manifest 动态选择 OAuth 生图主模型。 |
| 10 | [`a2829c13`](https://github.com/CarterLeeAlt/sub2api/commit/a2829c138abcbbb60b9e858d207b7a43fbfdc2aa) | 测试 | 覆盖动态 OAuth 生图主模型选择。 |
| 11 | [`c3031d0e`](https://github.com/CarterLeeAlt/sub2api/commit/c3031d0ef726af217307639afd270df71097ab4d) | 临时 CI | 添加一次性源码迁移工作流，现已退役。 |
| 12 | [`abd725ec`](https://github.com/CarterLeeAlt/sub2api/commit/abd725ece1170f3acf831be8a8d7af3c0bc55949) | 修复 | 将动态 Codex 主模型接入实际生图请求。 |
| 13 | [`5791cb14`](https://github.com/CarterLeeAlt/sub2api/commit/5791cb1449ace7ce136e1fd3192fb9d8294b5585) | CI | 删除已完成任务的一次性迁移工作流。 |
| 14 | [`99717aa1`](https://github.com/CarterLeeAlt/sub2api/commit/99717aa1d100cb94da8945589dc86e2be50a2a47) | CI | 镜像构建前增加 fork 定向回归门禁。 |
| 15 | [`57a1f29f`](https://github.com/CarterLeeAlt/sub2api/commit/57a1f29fc6c71168d6a3a092b4a4611c4e3c58ad) | 上游同步 | 合并上游 `10a4c6e3`，按上述策略解决测试冲突。 |
| 16 | [`3e72a088`](https://github.com/CarterLeeAlt/sub2api/commit/3e72a088264568f3d744a60e45be246a82a4e9dc) | 功能 | 镜像和主界面显示一致的 Git SHA 标识。 |
| 17 | [`9f5bde85`](https://github.com/CarterLeeAlt/sub2api/commit/9f5bde85c49185826ffb4c512e9612a412c81fcf) | 上游同步 | 合并上游 `1e618dbc`，保留本地测试和动态生图逻辑，并稳定化 Windows 缓存测试。 |
| 18 | [`810eef47`](https://github.com/CarterLeeAlt/sub2api/commit/810eef477fee4303645b8d04eda21785dd919ed5) | 上游同步 | 合并上游 `5935e674`，接受 Codex 指纹默认 `session`，保留 fork 的 OAuth 模型同步、动态生图逻辑与测试。 |
| 19 | [`5306cbe37`](https://github.com/CarterLeeAlt/sub2api/commit/5306cbe374b0ffffe19d66690baf21851d0d8959) | 上游同步 | 合并上游 `fbfdcef81`，保留 OAuth 动态模型/生图、Codex 用量和界面定制，接入 Grok 4.6、逐模型定价、长上下文与 x_search；版本徽章收起状态只显示版本号。 |
| 20 | [`78fe75aa0`](https://github.com/CarterLeeAlt/sub2api/commit/78fe75aa0d5d14f6634ac9bd521ab640ad019248) | 上游同步 | 合并上游 `baeac1f3d`，推进到 `v0.1.177`，接入分组用量日汇总、Codex turn state/compaction、channel restriction 及相关测试。 |
| 21 | [`5914e9fef`](https://github.com/CarterLeeAlt/sub2api/commit/5914e9fef6e70c493c4318553102a254e72e76c1) | 构建修复 | Docker Go 构建镜像与 `backend/go.mod` 的 `1.26.6` 对齐。 |
| 22 | [`adaf4ed3d`](https://github.com/CarterLeeAlt/sub2api/commit/adaf4ed3d86b287bb3cda96a879a342bfa7a2c2b) | 测试 | 固定分组用量汇总触发器集成测试的数据库会话时区。 |
| 23 | [`23eab2e32`](https://github.com/CarterLeeAlt/sub2api/commit/23eab2e32c5a8db90feb385a0f9ce30abc426557) | 修复 | 额度恢复后清理 OpenAI 账号既有的调度阈值停调状态。 |
| 24 | [`be0367c37`](https://github.com/CarterLeeAlt/sub2api/commit/be0367c37c9ab566eb5ee5517d1508b5dc9e71b6) | 修复 | 统一 Codex 账号级停调阈值优先级，并协调编辑阈值后的既有停调状态。 |
| 25 | [`992b51eb7`](https://github.com/CarterLeeAlt/sub2api/commit/992b51eb7d601bcb2fb490f185b45722d08dfcaa) | 修复 | 为同一 Codex 请求预计算并共享起始时间，消除头、普通 JSON 和 raw 透传路径之间的 1 毫秒竞态。 |
| 26 | [`e7d474548`](https://github.com/CarterLeeAlt/sub2api/commit/e7d47454859c0ff3b618a2497f8e6246df6c1cf3) | 修复 | 以同步单调 WHAM 快照、额度代际 CAS、耐久调度元数据事件和启动重试收紧 Codex 阈值恢复。 |
| 27 | [`27e6582ca`](https://github.com/CarterLeeAlt/sub2api/commit/27e6582ca07c99fe6686267f5b56c32663f64ad3) | 修复 | WHAM 代际 CAS 兼容升级前带本地时区偏移的 RFC3339 快照，避免正常额度刷新被历史值阻塞。 |
| 28 | [`8acf06e2b`](https://github.com/CarterLeeAlt/sub2api/commit/8acf06e2b834cf7c5c1eafb8fa235e7d6c352745) | 上游同步 | 合并上游 `49504adc9`，保留 Codex 指纹/调度阈值/界面定制，接入 CN provider、channel monitor 配额模式、时段定价和 Team linked 错误处理，并补齐国产模型同步预览的协议元数据。 |
| 29 | [`962d56ec7`](https://github.com/CarterLeeAlt/sub2api/commit/962d56ec7f816d04ef39cae1a10fdb605b3252f3) | 上游同步 | 合并上游 `67380eafd`（最近发布标签 `v0.1.179` 之后），保留 OAuth 动态模型/生图、Codex 指纹与调度阈值恢复，组合国产平台自适应协议和账户弹窗覆盖，并隔离生图 429 测试的 manifest 预取。 |
| 30 | [`e8dbe8f0e`](https://github.com/CarterLeeAlt/sub2api/commit/e8dbe8f0e542ed5d894a20c950eafb9a94d9eff5) | 界面 | 将 Codex/OpenAI 剩余额度文案统一为 `x% left`，并同步组件断言。 |
| 31 | [`debfd6231`](https://github.com/CarterLeeAlt/sub2api/commit/debfd62315df793f0b39db0ccb5634b8ca28f07d) | 界面 | 将 Codex/OpenAI 剩余额度红色警示边界调整为 `10%` 及以下，并覆盖 `10%`/`11%` 边界。 |
| 32 | [`83b0ba43a`](https://github.com/CarterLeeAlt/sub2api/commit/83b0ba43a96f236caeb9ab7b637a85f6284846f7) | 上游同步 | 精确合并上游 `aa2c4e8d1`（`v0.1.182` 加版本同步），保留 OAuth manifest、动态生图、WHAM/CAS、结构化 429、显式复选框选择和“代理管理”，排除自动用卡。 |
| 33 | [`3b609d74b`](https://github.com/CarterLeeAlt/sub2api/commit/3b609d74bd3ba7200d47f0e91fe12f2dd7bec844) | 功能 | 周期刷新所有未删除 OpenAI OAuth 主账号的 global/Spark WHAM 与重置卡只读快照，并增加严格 `fetched_at` CAS 和前端陈旧状态。 |
| 34 | [`08305d028`](https://github.com/CarterLeeAlt/sub2api/commit/08305d0288722b5aa2e54bb9308e5dc30a83c705) | 修复 | 关闭 Windows 上的插件 ZIP 文件句柄后再提交包文件，并清理已由专用 OAuth manifest 测试覆盖的旧通用路径测试。 |
| 35 | [`a1caee16c`](https://github.com/CarterLeeAlt/sub2api/commit/a1caee16cca9330bc6b25c52c562c8f431291d87) | 修复 | 保留人工重置成功后的账号恢复、只读额度缓存刷新和账号重载；消费入口仍仅位于人工确认 handler。 |
| 36 | [`bfe5f0689`](https://github.com/CarterLeeAlt/sub2api/commit/bfe5f06893173b7c65713afdf56bfa1c39d8e298) | 测试 | 显式检查重置卡快照类型断言，使周期缓存回归通过 golangci-lint 2.13。 |
| 37 | [`24635d431`](https://github.com/CarterLeeAlt/sub2api/commit/24635d431b478b2556b209b74f310d62b0b09f43) | 上游同步 | 合并上游 `7634e3c23b`（`v0.1.183`），接入 Responses 工具调用 ID、邮箱 alias 并发守卫、Antigravity token clamp、Kimi 403 可恢复、Codex `session-id` 和粘性容量溢出修复；保留 OAuth manifest/动态生图、WHAM/CAS/周期额度快照和手动额度重置，排除自动用卡。 |
| 38 | [`7845cf411`](https://github.com/CarterLeeAlt/sub2api/commit/7845cf411) | 上游同步 | 合并上游 `2ac784c51a`（`v0.1.185`），接入 routed catalog、Spark 模型级 429、图像能力丢失冷却、Fable 模型级阈值、原子配额重置与推理强度列上游实现；`CachePostResetSnapshot` 按 fork CAS 语义落地并退役 [`18f5f3a41`](https://github.com/CarterLeeAlt/sub2api/commit/18f5f3a41) 旧版推理强度展示，继续排除自动用卡。 |
| 39 | [`47cb55daf`](https://github.com/CarterLeeAlt/sub2api/commit/47cb55daf) | 上游同步 | 合并上游 `578785ee7`（`v0.2.1`），接入 GPT-6 Astra（模型注册/定价/归一化/能力持久化）、ultrafast service tier、group 级 Codex manifest 钉定配置、compact 账号列表与 upstream request-id 校验；维持删除自动用卡，保留 CUSTOM-001/009/011/012 定制。 |
| 40 | [`f6fbd8110`](https://github.com/CarterLeeAlt/sub2api/commit/f6fbd81107c06f60dcd9a3dd5270581717e22bb0) | 上游同步 | 合并上游 `bdb42e22f`（`v0.2.4` 及其后 main 顶端），接入 OpenCode/MiniMax 平台、Codex Images 直调与 WS 连接池、group 模型白名单强制等；未耗尽 429 经确认采纳上游可配置冷却语义并改写对应单测，OAuth manifest 同步适配双传输并保留 `supported_in_api` 过滤与 `gpt-image-2` 追加，维持删除自动用卡。 |
| 41 | [`50000212a`](https://github.com/CarterLeeAlt/sub2api/commit/50000212a) | 上游同步 | 合并上游 `881f32026`（`v0.2.5`），接入 Codex 配额窗口 canonical 化、Ollama Cloud 429 异步探测、apicompat 文本恢复与 system 角色归一化、DeepSeek 白名单、订阅批量操作、Antigravity 令牌缓存键隔离等；唯一冲突 `ratelimit_service.go` 结构体字段共存；经用户确认采纳 #7073 批量生图优先级方向反转；无新迁移，维持删除自动用卡。 |
| 42 | [`987abb352`](https://github.com/CarterLeeAlt/sub2api/commit/987abb352) | 测试 | CUSTOM-015：Ollama 429 CAS 测试 re-arm 值 +1ms，消除 Windows 时钟粒度下的新旧冷却相等导致的 flaky。 |
| 43 | [`f1ebcf43b`](https://github.com/CarterLeeAlt/sub2api/commit/f1ebcf43b) | 测试 | 修复合并前即存在的前端测试问题：monitor 提供者数改用 `PROVIDERS.length`、GroupsView spec 补 auth store mock、KeyUsageView 动画代数守卫与 spec 定时器排空。 |
| 44 | [`03977ef07`](https://github.com/CarterLeeAlt/sub2api/commit/03977ef07) | 上游同步 | 合并上游 `aea725f2`（`v0.2.7` 标签），接入 Seedance/Ark 原生视频、CN 配额耗尽 403 停调、paused 账号 token 刷新、plugin 宿主服务与 KV store、响应亲和断连持久化（与 fork 同问题修复，采纳上游结构）；刻意不追 main 顶端，上游尚有 157 个未发版提交待下次同步。 |
| 45 | [`c5dcfdadd`](https://github.com/CarterLeeAlt/sub2api/commit/c5dcfdadd) | 上游同步 | 合并上游 `9a62841fd`（覆盖 `v0.2.8`/`v0.2.9`），接入 OpenCode Go 用量窗口、Codex points + referral、Claude Code 版本同步、TypeSafe 审计引擎与三个新迁移；维持删除自动用卡（含上游新增的调度投影键与新测试），保留 CUSTOM-014 严格语义并叠加上游 points/referral；迁移 239 与 fork 自有 239_backfill 撞号（按 filename 主键无碍）。 |
| 46 | [`c44748524`](https://github.com/CarterLeeAlt/sub2api/commit/c44748524) | 定制 | Claude Code 版本自动同步间隔 1h → 48h，与 Codex 版本同步放缓口径一致。 |

## 下次同步检查清单

1. 获取 `upstream/main`，先比较当前共同祖先和上游新增提交，不直接覆盖本地分支。
2. 检查 `CUSTOM-001` 至 `CUSTOM-014` 的主要文件是否被上游修改。
3. 如果上游已经提供等价功能，比较行为和测试后将对应条目标记为 `upstreamed`；不要长期维护重复生产代码。
4. 对测试冲突按覆盖行为判断，不按来源机械选择；保留覆盖更完整且与当前实现一致的测试。
5. 不恢复 `retired` 的一次性工作流。
6. 完成合并后运行上游测试以及 `.github/workflows/custom-docker.yml` 中列出的 fork 定向回归测试。
7. 更新本文档中的已同步上游节点、冲突处理记录、提交索引和定制状态。
8. 需要云端验证或发布镜像时，取得用户授权后手动触发工作流，确认成功并核对 `latest`、`sha-xxxxxxx` 镜像标签与界面显示的 SHA 一致；普通推送不启动云端构建。

## 高冲突概率文件

后续同步上游时，优先审查以下文件：

- `backend/internal/service/upstream_models.go`
- `backend/internal/service/upstream_models_openai_oauth.go`
- `backend/internal/service/openai_images_oauth_model_selection.go`
- `backend/internal/service/openai_images_responses.go`
- `backend/internal/service/account_scheduling_threshold_eval_test.go`
- `backend/internal/service/content_moderation_runtime_cache_test.go`
- `backend/internal/service/account_usage_service.go`
- `backend/internal/service/openai_gateway_scheduling.go`
- `backend/internal/service/openai_codex_fingerprint.go`
- `backend/internal/service/ratelimit_service.go`
- `backend/internal/service/openai_quota_snapshot_refresh.go`
- `backend/internal/service/openai_quota_service.go`
- `backend/internal/repository/account_repo.go`
- `backend/internal/repository/group_usage_rollup_trigger_integration_test.go`
- `frontend/src/components/account/ModelWhitelistSelector.vue`
- `frontend/src/components/account/EditAccountModal.vue`
- `frontend/src/components/account/OpenAIQuotaResetCell.vue`
- `.github/workflows/custom-docker.yml`
- `Dockerfile`
- `frontend/src/components/common/VersionBadge.vue`

## 2026-09-13 全面审查修复轮

本轮对全仓做了一次分区深度审查（生图链路 / Codex 核心协议 / 调度限流配额 / 网关管道与 WS / 横切面），并按三批修复。与上游语义相关的决策记录如下，后续上游同步时必须复核：

### 生图主模型守卫同源（修复 P1）

- `isOpenAIImagesMainModelError` 增加 request-scoped 变体 `isOpenAIImagesMainModelErrorForRequest`：除静态主模型（env `SUB2API_IMAGES_MAIN_MODEL` 或常量）外，同时匹配 `resolveOpenAIImagesResponsesMainModel` 本请求动态选中的主模型（经 `withOpenAIImagesResolvedMainModel` 写入 ctx）。动态主模型遭遇 plan-gated 400 时透传给客户端，不 failover、不冷却任何账号的图片模型——与上游"静态守卫命中即透传"的行为对齐（上游无动态主模型，本条是 fork 动态选择引入后的必要同步）。
- `selectOpenAICodexImageMainModel` 与 `resolveOpenAIImagesResponsesMainModel` 的 preferred/legacy 回退统一改用 env 感知的 `openAIImagesResponsesMainModelValue()`。
- `/v1/responses` 的 image-only 归一化 `normalizeOpenAIResponsesImageOnlyModel` 增加 mainModel 参数，由 `/v1/responses` 转发路径按账号动态解析后传入（仅 image-only 请求触发解析，普通文本请求零开销），消除与 `/v1/images` 的入口分裂。

### Spark 影子健康检查豁免阈值停调（修复 P1）

- `IsCredentialUsableForShadow` 对 `TempUnschedulableUntil` 的连坐增加来源判断：`TempUnschedulableReason` 命中 `IsAccountSchedulingThresholdReason`（CUSTOM-006 账号调度阈值停调）时**不连坐**影子；401/token 刷新/transport 等来源保持连坐。阈值停调在语义上属于母账号 global 窗口停调，与 `RateLimitResetAt` 同一道，遵守 shadow_routing 的"global 不连坐 spark"承诺。

### WS v2 passthrough `capturedSessionModel` 原子化（修复 P1）

- relay 启动后 c2u policy filter 与 u2c BeforeWriteClient 回调跨 goroutine 读写该值，改为 `atomic.Pointer[string]` 存取（对齐 usageMeta 模式），原"单 goroutine"注释失实已修正。

### passthrough 生图槽位豁免（记录为有意差异）

- 上游 #4476 的设计：handler 仅对**显式** image_generation 意图占 ImageConcurrency 槽位，被动 namespace 声明不参与并发治理，服务层无补偿。fork 的 `acquireOpenAIImageSlotForForward`（openai_gateway_forward.go）是 fork 特有的宽口径补偿扩展；passthrough 路径**刻意**保持与上游一致（不占槽），不得当 bug 恢复。

### 停调恢复证据已知偏差（先止血，留待下轮）

- 已修：x-codex-* 响应头路径的窗口键写入加单调保护，迟到旧响应不再覆盖新状态。
- 已知偏差（下轮处理）：`shouldClearOpenAISchedulingThresholdPause` 的恢复门槛读秒级多来源 `codex_usage_updated_at`，而权威性校验只存在于 WHAM 纳秒代际 CAS；按 CUSTOM-006 的表述，恢复判定应只认 `codex_wham_usage_updated_at`。

### 部署资产指向 fork（CUSTOM-003 补全）

- `deploy/` 下全部 compose、文档与脚本（install.sh、docker-deploy.sh、apple-container、sub2api.service、config.example.yaml）及三个 Dockerfile 的 OCI source label 改指 `CarterLeeAlt/sub2api` 与 `ghcr.io/carterleealt/sub2api`。
- 已知代价：fork 尚未发布任何 GitHub Releases，install.sh 的二进制下载通道在 fork 发布首个 Release 前不可用；Docker 部署走 GHCR 镜像不受影响。后续若配置 goreleaser 发布即可启用。

### 其他修复（简列）

- 周期快照刷新落库后触发 429/阈值停调的权威恢复 Reconcile（补齐 CUSTOM-014 与 CUSTOM-006 的联动）。
- 快照刷新 leader lock 按账号续期（RenewLeaderLock），防止慢账号累积导致单页超过锁的有效期。
- WS 连接池 cleanup 路径改用租约令牌原子判定（对齐 ping sweep 范式），不再误杀刚借出的连接。
- WS 原生路径（v2 forwarder 与 ingress）接入 turn-state 跨账号回带守卫，与 HTTP 路径对齐。
- ingress ctx_pool 断连/抢占路径补 turn 用量排水与 AfterTurn 记账。
- WS v2 pre-token 缓冲加 8MB 上限；passthrough keepalive 提交 200 后终态错误降级为流内事件。
- `/v1/images` 动态主模型解析为空时返回账号级 failover 信号（换号）而非硬 502。
- `codex-auto-*`（除 review 外）转发归一化透传，不再被 `codex` 兜底改写为 gpt-5.3-codex。
- 管理端同步回退裸 gateway 显式声明不做账号熔断（半初始化实例局限）。
- 生图 usage 替换保留 cache-read 明细；terminal usage 非零字段合并；SSE 多行 data 拼接回调；429 reset 只延长；logredact 默认集合并入服务层敏感键清单；错误文本按 rune 截断；若干死代码与失实注释清理。

### 已知限制（记录不改）

- 进程内 per-account sync.Map（`openaiAccountRuntimeBlockLocks`、`openAIAccountRuntimeStats.accounts` 等）：账号删除后条目不回收。单条目约 50-100 字节，万级账号全生命周期增量约 1MB，且运行态 block 状态表本有过期自清理；锁表分片化重构需触碰错误路径并发语义，收益/风险比不划算，明确不做。

### 已知限制：包级测试 -race 噪声（既有，非本轮引入）

- `internal/service` 包大量测试文件在并行测试中直调 `gin.SetMode(gin.TestMode)`，写 gin 包级模式变量；`-race` 下并行执行互报数据竞争（生产无此模式，项目门禁 `go test -tags=unit` 不带 `-race` 故从未暴露）。`openai_compat_model_test.go` 已改为 `sync.Once` helper 作为示范，包级统一改造留待与上游协调（机械替换会在每次上游同步时制造冲突面）。
- `grok_free_quota_gate_test.go:241` 整体重赋值全局 `openaiGrokFreeQuotaGateCache`，与先前测试残留的后台刷新 goroutine 构成竞争（仅测试环境；生产路径从不重赋值该全局）。
- 本轮全部改动区域（WS 连接池/透传 adapter/ingress/生图守卫/配额刷新/SSE 解析/影子健康）经 `-race` 定向验证干净。

## 2026-09-14 全面审查修复轮

第二轮分区深度审查（WS 四路径 / Codex 协议核心 / 调度限流配额 / 生图链路 / apicompat / 横切面）后的修复记录。与上游语义相关的决策如下，上游同步时必须复核：

### WS 原生路径与 HTTP 路径补齐（上轮"对齐"只覆盖了消费侧）

- **turn-state**：WS v2 握手铸造 blob 处补 `noteOpenAICodexTurnStateProvenance`（此前溯源表只有 HTTP 写入，守卫对 WS 铸造值永久盲区）；`BindSessionTurnState/GetSessionTurnState` 增加铸造账号维度（`accountID=0` 历史数据保持放行）；passthrough adapter 在拨号头组装前补守卫（modeRouter 提前 return 曾完全绕开 ingress 守卫）。
- **指纹收敛（#5553）**：WS v2 forwarder / ingress / passthrough adapter 三处补 resolve→stage 生产点。此前 WS 侧只有消费没有生产，收敛在该路径静默失效。
- **生图并发槽**：`OpenAIWSIngressHooks` 新增 `ImageSlotAcquire`，ingress 主循环与 http_bridge 循环按 turn 粒度占/释 `ImageConcurrency` 槽位（桥接注入升级的意图经 `imageBillingModel` 信号覆盖）。此前 WS ingress 注入桥接工具却完全绕过生图并发治理。

### 阈值停调恢复权威化（收口上轮"留待下轮"偏差，CUSTOM-006）

- 恢复判定（`shouldClearOpenAISchedulingThresholdPause`）新鲜度锚从多来源秒级 `codex_usage_updated_at` 换成 `codex_wham_usage_updated_at` 纳秒代际；百分比只读 WHAM 专写键 `codex_wham_<w>_used_percent`（`buildCodexWhamRateLimitExtraUpdates` 落库，头路径不写）。**代价（有意）**：WHAM 长期不可用时账号停留停调直到窗口重置，不再被头数据提前放出来。
- **阈值放宽立即生效**（产品决策）：恢复判定使用当前生效阈值（账号 override → 当前全局表 → 触发时记录值兜底）；`AccountUsageService`/`OpenAIQuotaSnapshotRefreshService` 新增可选 `SetSettingService` 接线。
- 429 路径头快照（`persistOpenAICodexSnapshot`）改走 `UpdateCodexUsageExtraIfNewer` 单调守卫；通用 `SetRateLimited` 对 OpenAI OAuth 账号加"只延长"守卫（瞬时在途 429 不再覆盖数天级配额边界并删除 WHAM 恢复 marker）；WHAM 落库不再回退次要时间戳 `codex_usage_updated_at`（SQL 条件合并）。

### ctx_pool current-turn 重放

- sendAndRelay 的 429 failover 错误在主循环收尾处以 `newOpenAIWSCurrentTurnFailoverError` 包装（账号无关原始帧 + 全量 input 序列，与 http_bridge 同构）。此前第 N>1 轮被 429 换号会把会话首包重放给新账号，客户端收到错位回答。

### passthrough 流写竞态与其他管道修复

- `ensureResponseFailedTerminal` 前无条件 `stopKeepalive`（零输出路径心跳未停，与终态写并发写同一原始 ResponseWriter）。
- forwarder_v2 的 error/response.failed 客户端写出副本补 `sanitizeOpenAICapacityShedErrorCodeForClient`（原三条路径已覆盖，Codex CLI 对原始降载码判致命）。
- staged 头被 keepalive 抢跑（`Written()` 后无法补发头）确认为物理限制：头丢失可接受，且此时**不应**补记溯源（客户端未收到该 blob，记录反而污染守卫）——该路径行为保持，仅注释说明。
- turn-state 溯源过期分支改为"先按铸造账号判定剥离、再删除记录"；ingress ctx_pool 对非 JSON 上游帧 MarkBroken（与 forwarder_v2 口径一致）；WS turn 2+ 的 usage 记录按当轮 payload 刷新哈希。

### 生图链路

- `/v1/responses` image-only 归一化加 OAuth 门控（非 OAuth 账号不再被改写成 Codex slug）；解析失败与 `/v1/images` 同源返回账号级 failover；`input_fidelity` 进 Responses 桥接透传清单；plan-gated 主模型守卫移到错误透传规则与 `ShouldHandleErrorCode` 之前。
- **批量生图仅支持按张计费**（产品决策）：`BatchImageUnitPrice` 对 token 计费模式显式拒绝（此前把每 token 价当每张价，几乎免费出图）；此类模型不进可用列表、提交即报错，走普通生图入口。
- 批图 indexing 持久性故障（输出丢失、provider 摘除）加重试上界（5 次，与 settlement 一致），超限转 failed 并释放冻结；`IncrementBatchImageJobIndexRetry` 为新增 repo 方法；成功计数按解析 ImageCount 而非行数；async image 任务崩溃后滞留 processing 由轮询惰性 reaper 转超时失败。

### 协议与其他

- apicompat：未映射 Responses 输出项（local_shell/mcp/tool_search）维持丢弃但记 warn 日志（产品决策）；`response.failed` 兜底映射 stop 记日志；显式小 `max_tokens` 不再被 clamp 到 128（尊重客户端约束）；终态 output 复用流中 item ID；块 stop 后迟到的工具参数 delta 丢弃并记日志。
- `normalizeCodexToolChoice` 的 function 分支补 `input.additional_tools` 双查；悬空 `item_reference`（指向已剥 rs_* 的 reasoning 项）丢弃（#1957 同族）。
- 指纹 seed：ensure SQL 与 backfill 迁移 239 覆盖 setup-token（运行时判定早已接受该类型，两套口径不一致导致经 API 直设收敛模式时静默失效）。
- pinned manifest 合并对无 slug 条目按规范化 JSON 指纹去重。
- **删除分组统计接口**（产品决策）：`GET /admin/groups/:id/stats` 端点、`AdminService.GetGroupAPIKeyStats`、`APIKeyRepository.CountGroupAPIKeyStats`、前端 `groupsAPI.getStats` 一并移除——无前端消费者且全历史聚合有慢查询隐患，日后需要时从 git 历史恢复。
- 删除死文件 `backend/internal/service/prompts/codex_opencode_bridge.txt`（全库零引用）。
- Codex 批量导入报错行号改为追踪真实输入行（原 `len(values)+1` 在多条目/空行场景错位）。
- **生产验证后追加两项决策**：① `bindHTTPResponseAccount` 的 ctx 改为 `WithoutCancel` + 3s 预算——bind 在响应写回后执行，非流式客户端已断开时原 ctx 必取消，Redis 绑定写必失败；粘性丢失会让 `previous_response_id` 续链退回普通调度，owner 绑定丢失会让后续请求 400（回归测试 `TestBindHTTPResponseAccount_SurvivesCanceledRequestContext`）。② **有意不修**：生图/对话非流式请求在客户端断开后继续完成上游并记账——`openai_images.go:617` 注释明确（断连取消会导致"网关不扣费、上游已计费"的资损），上游 ctx 发出前已无条件脱钩；客户端断开产生的 `broken pipe` WARN 仅观测。后续若有人把"断连取消上游"当优化提上来，以本条为准拒绝。

