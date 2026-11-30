# 平台裁剪验收记录

验收日期：2026-11-29 至 2026-11-30。工作区：`D:/OpenCode/Sub2API`。本记录覆盖代码验收、生产数据清理、已部署版本及上线补验；后续额度与计价改动的组合状态见审阅报告。

## 交付范围

- 移除 Gemini、TypeSafe / Jev、Kimi、MiniMax、OpenCode GO、Command Code、Cline 直连平台及专属实现，平台清单保留 Anthropic、OpenAI、Antigravity、Grok、Zhipu GLM、DeepSeek；分组另支持 Composite。
- 保留 Antigravity 的 Gemini 模型、保留平台上的同名模型、Gemini 原生协议及中转别名、Claude Vertex 服务账号认证、TypeSafe 内容审计和 OpenCode 客户端配置。
- 移除依赖 Gemini 账号的批量生图和显式缓存；迁移 261 移除四张专属表、三个分组字段及用户冻结余额字段，并收紧监控 provider 约束。迁移对未清理记录、非零冻结余额和旧监控数据提供保护。
- 界面固定中文，忽略浏览器语言和旧英文偏好，移除英文界面资源及语言切换；邮件模板仍支持选择内容语言。
- 共用令牌缓存使用 `AccessTokenCache`，错误脱敏与通用协议规则独立命名；模型定价、协议兼容和审核能力按实际调用关系保留。

## 验证

| 项目 | 命令或验收路径 | 结果 |
|---|---|---|
| 后端全包单元回归 | `go test -tags unit ./... -timeout 15m` | 全部包通过；作业 `sh_22775e84e001ePJu1zxPc17DNP` 的完成通知记录了完整结果 |
| 最后修改的原生 Gemini 目录 | `go test -tags unit ./internal/handler -run TestAntigravityGemini -timeout 5m` | 通过；覆盖别名、白名单、Composite、强制平台、OAuth 裸名变体及 API Key 自定义目标 |
| PostgreSQL/Redis 集成回归 | Linux repository 测试二进制，`-test.parallel=1 -test.timeout=15m` | 通过，含 1622 条 PASS 记录；见 `repository-integration.log` |
| 迁移保护 | `TestRemoveDirectPlatformStorageMigration` | 空数据迁移及重复执行通过；四张非空表、非零余额和旧监控数据均按预期拒绝迁移 |
| 前端全量回归 | `tools/frontend.ps1 run test:run --silent --reporter=dot` | 388 个文件、3192 项用例全部通过，51.45 秒；见 `frontend-tests.log` |
| 前端静态检查 | `tools/frontend.ps1 run lint:check` | 通过 |
| 前端生产构建 | `tools/frontend.ps1 run build` | 类型检查、翻译键检查及 Vite 构建通过，最近构建 26.46 秒 |
| 后端构建 | `go build ./...`、`go build -tags embed -o ../.tmp/Platform_Removal/sub2api.exe ./cmd/server` | 均通过；嵌入前端的程序实际启动，`/health` 返回 `{"status":"ok"}` |
| 浏览器真实操作 | Chrome 158.0.8127.38，隔离 PostgreSQL/Redis | 六个平台账号创建、编辑和刷新；七类分组创建、编辑和刷新；中文登录失败提示；TypeSafe 独立密钥配置保存；OpenCode 配置展示；退出登录，全部通过 |
| 窄屏与桌面 | 1440×1000、390×1000；账号、分组、设置、风控、密钥页面 | 十个页面无整页横向溢出、无页面脚本异常；另实际查看窄屏创建弹窗及 OpenCode 配置截图 |
| 残留与差异检查 | 下列 `rg` 检索及 `git diff --check` | 无旧接口/组件名命中，差异空白检查通过 |

提交前将暂存版本导出到独立临时目录，复用工作区工具链与依赖验证：`go build ./...`、`vue-tsc -b`、`vite build` 全部通过；渠道定价及用量表相关前端测试和翻译键检查共 6 个文件、55 项用例通过；`go test -tags unit ./internal/service ./internal/server/routes ./internal/handler -run 'Pricing|AntigravityGemini|AdminRoutes|Platform' -timeout 5m` 三个包通过。暂存内容的旧平台标识与旧组件名检索无命中，`git diff --cached --check` 通过。

```text
rg -n 'Platform(Gemini|Typesafe|Jev|Kimi|Minimax|OpenCode|CommandCode|Cline)|GeminiTokenCache|OpenCodeGoProtocolRule|locales/en|LocaleSwitcher' backend/internal frontend/src
```

网关与 TypeSafe 审核调用由隔离上游夹具验证；浏览器使用隔离测试账号。TypeSafe 官方在线调用测试需要单独提供有效测试密钥，本轮未运行该可选测试。生产构建浏览器日志见 `browser-production.log`。开发模式页面验收作业为 `sh_2277fb926001IyCsjaoTBpxyGE`；该作业及后端全包回归的临时输出文件在归档时已不存在，以上结果依据会话中的完成通知记录。

本机工具链为工作区 Go 1.27.4、Node 24.22.3、pnpm 12.23.0、PostgreSQL 15.14、Redis 8.10.3；服务器集成验证为 Docker 29.7.2、PostgreSQL 18.4，限制 `GOMAXPROCS=1 GOMEMLIMIT=96MiB`。工作区工具链和依赖保留。

隔离应用、开发服务器、PostgreSQL 和 Redis 已关闭，测试端口 18089、18090、55439、56389 均无监听。本地 `.tmp/Platform_Removal` 已移入回收站；服务器 `.tmp/platform-removal` 已在恢复文件归档后清理。保留本目录验收记录、测试日志和服务器生产备份。

## 生产数据与恢复

生产服务器 `38.95.78.111` 上已经导出后清除：Gemini 软删除账号 13、34，分组 4、6，API Key 3、7；删除 `fallback_model_gemini`，清理九个额度/调度设置及一条监控配置中的 Gemini 直连项。其他六个平台账号、分组及关联业务记录均为零。

清理后再次核查所有关系字段、JSON 平台项、额度、账务、订单、用量、路由、监控、任务和缓存记录，目标残留均为零；所有冻结余额为零，未发现专属批量生图文件。Antigravity 中的 Gemini 模型和原有 `kiro` 监控配置保留。

备份目录：`/root/sub2api-deploy/backups/platform-removal-20261129/`，含完整数据库、目标记录、调度缓存导出、恢复脚本及 `README.md`。完整库恢复、目标记录恢复、再次清理、结构迁移均已在独立恢复容器验证。恢复容器及临时数据卷已经移除，生产健康检查通过。

| 文件 | SHA-256 |
|---|---|
| `database.dump` | `a6912351a65fc18a2c4ed4edf6d953aba69d9b38c8f442f71c8931557d14a1e2` |
| `removed_records.json` | `f453009a8857977932e3cb687ba027b4ebff514fda20b316f704ed18f5a5c7a0` |
| `scheduler_cache.json` | `58ac0b42cfe155886729d097e44d01ba4a76d21c0f04d1c5149206f22921b7cf` |

## 已部署版本与上线补验

生产运行 `5889d2d68693a4fc065180b850fa75a8127633ab`，镜像摘要为 `sha256:9f2bd879a6880aac30898d28c7169a75c234122d19ebdea0bfe1276d0eee7cca`。发布工作流 `46315170022` 成功；迁移 261—265 已应用并核对校验和，四张旧专属表均不存在。容器为 healthy、0 重启，`StopTimeout=45`。发布与初次大图验收证据见 `.tmp/Ops_Media_Downstream/Verification.json`；本轮独立服务器复核与文本请求证据在 `.tmp/Platform_Removal_Followup/`。

旧程序遗留的调度元数据共 120 个字符串键、30 个 `sched:buckets` 成员，均已在备份和原值校验后精确清理，保留平台的索引成员完整。首次清理 88 键/22 成员后，全平台核对发现下划线命名的 `opencode_go`、`command_code` 尚有 32 键/8 成员，随后补齐；旧的“88 键已全部收尾”判断不作为完整验收结果。清理只涉及 `sched:active:`、`sched:epoch:`、`sched:ready:`、`sched:ver:` 的旧平台元数据及相应集合成员。

两次备份分别位于服务器 `/root/sub2api-deploy/backups/platform-removal-followup-20261129_225443/scheduler_metadata.json`、`/root/sub2api-deploy/backups/platform-removal-followup-20261129_231055/scheduler_metadata.json`，目录权限 0700、文件 0600。备份包含精确键名、字符串原值、类型、PTTL 和清理前全部索引成员；目标键均无过期时间。最后清理后 329 秒复核，全部非保留平台的键及成员仍为零、保留成员完整，正常 OpenAI 调度版本从 41598 推进到 41599；容器 healthy、0 重启。证据为 `Scheduler_Verified.json`，含两份备份 SHA-256；迁移 261—265 的生产校验和再次与本地文件逐项匹配。

| 线上入口 | 结果 |
|---|---|
| `/v1/models` | HTTP 200，返回当前 OpenAI 分组的 16 个模型 |
| `/v1/responses` JSON | HTTP 200，文本 `OK`，状态 completed，回执与官方账目均为 0.005788 USD |
| `/v1/responses` SSE | HTTP 200，文本 `OK`，收到完整 `response.completed`，回执与官方账目均为 0.005788 USD |
| `/v1/chat/completions` JSON | HTTP 200，文本 `OK`，finish_reason=stop，回执与官方账目均为 0.00036 USD |

三笔文本请求使用已有账号 21、分组 2、API Key 13。每笔只有一条客户计费回执、一条 complete/settled 官方账目及一条完整 Ops 交付记录，合计 0.011936 USD；请求 ID 与用量在 `Online_Text.jsonl`、`Online_Text_Billing.json`。图片交付的既有线上结果为两笔成功、合计客户扣费 0.08083 USD；其中混合图片工具官方用量仍有缺口，不能据此声称全部工具费用已核实。

生产仅 OpenAI 账号 21 开放调度；Antigravity 账号 61 关闭调度，其他平台没有账号，Composite 没有路由。因此真实上游线上验收覆盖现用 OpenAI，其他保留分支的证据仍为隔离回归。本轮没有改变这些业务启用状态。额度紧凑界面、pending 活性、混合工具部分计价及在用模型价目表的新代码已完成本地组合验收，随后获准的提交、推送和镜像构建记录于 `logs/github-actions/`；上述生产结果只对应 `5889d2d68`。

后续本地最终验收为后端 unit 32370 通过/0 失败/11 条条件性跳过，后续静态收尾相关复验 119 项及 36 项通过，前端 391 文件/3292 项通过，lint、嵌入服务端及两个维护 CLI 构建通过；仓储全包 integration 为 1867/0/0，原 29 个存储环境缺口均在最终 unit 中实际执行通过。最终源码清单为 `7ce77d69888c7c144079968cd5d27bf242331f79f41cf2cf3637d18fd497482b`，详见 [审阅与后续验收记录](../Code_Review_20261129.md)。本轮独立 PG 55447、Redis 56347 已关闭，端口与进程退出已核对，临时数据库目录已移入回收站。
