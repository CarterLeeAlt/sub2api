# Sub2API 独立代码审阅与改进方案

本轮共列出 22 项需处理的问题：4 项 P1、18 项 P2，其中官方价目表解析保护为已复现的条件性缺口。优先处理升级边界、流式结算和停机顺序，再修正配额身份、价格计算与前端异步状态。功能重构围绕这些实际边界逐步推进。

三批审阅修复与官方计价两批实现已合入生产版本 `5889d2d68693a4fc065180b850fa75a8127633ab`。上线后的额度界面、pending 活性、图片工具计费和价目表筛选修正已完成本地组合验收：后端完整 unit 32370 通过、0 失败、11 条条件性跳过，后续静态收尾定向 119 项和 36 项均通过；前端 391 文件/3292 项通过，最终 lint、嵌入服务端和两个维护 CLI 构建通过。服务器补验、旧缓存清理、源码清单及验收边界见“上线后七项收尾”；用户已另行授权本轮提交、推送和手动镜像构建，其运行结果记录于 `logs/github-actions/`，部署不在该授权范围。各阶段原始证据与源码清单独立保留。

## 审阅范围与方法

审阅基线为 `d65a80030995340ca8a379d78a20f2d871209552`。重点范围为 2026-11-22 至 2026-11-29 的修改，并向上下游追踪当前实现；该区间主分支第一父链有 47 个提交，累计差异涉及 1524 个文件，新增 67470 行、删除 110883 行，其中包含生成代码、上游合并和平台裁剪。

本轮采用业务链路阅读、提交差异核对、已有回归、隔离反例验证和服务器只读核查。三个子审阅分别覆盖平台裁剪与迁移、计费与账号调度、前端与工程入口；主审覆盖运维采集、官方价目表、服务器及结果复核。审阅阶段未修改业务源码；获准后的三批修复及当前验收状态见文末。生产数据库、运行配置和 Git 暂存区保持原状，仓库原有未跟踪运维补录日志保留。

优先级含义：P1 为优先修复的业务正确性问题；P2 为有明确触发条件的功能、数据展示或验收缺口；P3 为维护与可用性改进。下面区分实际复现、源码确认与条件性改进，不把已有测试通过等同于业务链全部正确。

## 对实际业务的理解

根据本轮任务约束、`FORK_NOTES.md` 和当前调用链，系统需要维护以下约束：

- 对外是一套稳定的模型网关，对内管理不同认证方式、上游账号、分组、渠道和协议。用户请求的公开型号、发给上游的型号、上游实际回报的型号需要分别记录。
- 余额、订阅、API Key 额度与账号成本有不同归属；失败、取消、重试和异步交付不能造成重复收费、漏结算或账单归属漂移。
- 调度依赖模型能力、并发、权威额度和认证状态；后台旧请求不能覆盖重新授权或管理员刚保存的配置。
- 运维数据要反映真正交付的输出及请求结果；上游失败、客户断开、业务拒绝与测量缺失应区分。
- 接入平台限制为 Anthropic、OpenAI、Antigravity、Grok、智谱 GLM、DeepSeek，另有 Composite 分组。协议、模型和审核引擎不等同于接入平台，不能按关键词一起删除。
- 管理界面固定中文；后台刷新应保护正在编辑的草稿，价格与额度获取失败不能伪装成正常的零值、空值或默认值。
- 图片计费有明确区别：异步 Images 按张计价使用最终可取得的图片数；token 计价使用上游报告用量，包括生成、上传或交付失败的情况，依据 `docs/ASYNC_IMAGE_TASKS.md:33`。非流式断连后继续执行并记账也是既定决定，见 `FORK_NOTES.md:923`。

## 已确认的问题

### A1：迁移未拦截有效旧平台配置，运行期可进入错误转发链（P1）

位置：`backend/migrations/261_remove_direct_platform_storage.sql:7`；`backend/internal/service/gateway_scheduling.go:991`、`admin_group_duplicate.go:216`、`gateway_upstream_request.go:30`、`:63`。

迁移 261 只检查专属表、冻结余额和监控 provider，未检查有效旧平台账号、分组及 Composite 路由。隔离 PostgreSQL 15.14 实测：插入七类旧平台账号、Gemini 分组及组合路由后，真实迁移执行成功且保留这些记录。普通旧分组仍可复制并进入平台解析；假密钥调用真实出站构造器时，缺省基址的七类旧 API Key 账号均生成发往 `https://api.anthropic.com/v1/messages?beta=true` 的请求，并携带该假密钥。

数据库与构造行为已验证；未发送该请求，不声称发生了真实密钥泄露。专属入口删除后，存量普通分组落入共用转发的边界未封闭。这是 `39a09f325` 的升级保护缺口。

修复：升级前检查有效旧平台配置，报告具体对象并拒绝继续；复制、批量更新、调度及出站入口共用平台校验，历史账单和审计记录保留。回归覆盖七类旧平台和全部保留平台，断言旧配置无法构造上游请求。生产目前旧平台账号、分组和组合路由均为零，因此本服务器当前没有该触发条件，但仍应完善通用升级保护。

### A2：Gemini 中转读取异常后丢失已有可结算结果（P1）

位置：`backend/internal/service/antigravity_gateway_gemini_proxy.go:248`，`gemini_stream_client_abort.go:19`；`backend/internal/handler/gemini_v1beta_handler.go:487`、`:537`。

客户端仍在线时，上游已返回用量或图片，随后发生 `unexpected EOF` 等读取错误，proxy 返回 `nil, err`，handler 在结算入口之前返回。实测两个场景：最终用量事件后读取异常；已成功写出 234 字节图片事件、观察图片数为 1 后读取异常。两者均丢失 ForwardResult。

修复：请求错误与可结算结果分别返回；异常仍记录失败，已有可结算用量和已交付图片保留并结算一次，已交付内容后不重新换号生成。覆盖终态前后断流、零用量、图片交付、客户端取消和写失败。该行为由旧实现迁入 `39a09f325` 的新 proxy，不宜全部归因为本次新引入。

### A3：Gemini 图片流提前结束时，零图片也回退计为一张（P1）

位置：`backend/internal/service/antigravity_gateway_gemini_proxy.go:215`、`:245`、`:275`，`gemini_image_output_accounting.go:79`，`gateway_usage_billing.go:1114`。

图片模型只返回文本/进度和用量，未返回图片或 finishReason，随后 EOF。当前实现按正常结束返回，并仅凭模型名回退到一张图片。隔离实测：`observed_images=0, ImageCount=1, ClientDisconnect=false, InputTokens=10, OutputTokens=2`；加 `[DONE]` 仍一样。按张计费时会形成无图片依据的费用；本轮没有执行真实扣款。

修复：分别记录协议终止、流读取结束与实际图片输出；异常或未完成响应不得仅凭图片模型名推定张数。覆盖正常终态、提前 EOF、`[DONE]`、零图片、inlineData/fileData、多候选及读取错误。该 EOF/回退逻辑在裁剪前已存在。

### B1：停机未等待异步图片生产者，已交付结果可漏结算（P1）

位置：`backend/internal/handler/image_task_handler.go:129`、`openai_images.go:419`；`backend/cmd/server/wire.go:309`、`:440`，`main.go:187`。

异步图片协程脱离 HTTP 请求后没有注册生命周期等待。任务已完成结果存储、尚未提交计费时，计费池和合并器均认为已排空，随后关闭数据库。两者虽有停止后同步执行兜底，也无法重新打开已关闭的数据库。

真实 `Submit → Images → Deliver → RecordUsage` 链路、实际 Stop 方法和 `database/sql` 关闭行为复现得到：`task_status=completed, image_count=1, total_cost=0.25, late_billing_error=sql: database is closed`。上游与存储使用隔离桩；捕获回执的 `actual_cost=0` 来自结算失败，生产用量日志如果共用关闭的数据库也无法写入。

修复：停止接纳图片任务，等待在途任务完成交付及账单提交，再排空结算、更新缓存、关闭 Redis/DB。用屏障固定“结果已存储、账单未提交”的状态验证停机不能越过它。若要求超时强退后自动补账，应另设计可恢复的持久化待结算事件。该生命周期问题是存量缺口；近期 `6482acad4` 的先交付后提交路径使窗口更明确。

### B2：WHAM 配额刷新未以当前成员身份约束写入和恢复（P2）

位置：`backend/internal/repository/account_repo.go:3273`，`backend/internal/service/account_scheduling_threshold_eval.go:260`、`ratelimit_service.go:583`、`openai_quota_service.go:281`。

成员 A 发出的查询在账号重新授权成成员 B 后返回；持久化只按账号 ID 和观测时间防乱序，恢复判定没有核对新增的 `codex_wham_member_identity` 与当前凭据。反例中 A 的配额快照搭配 B 的凭据，得到 `trusted=true, quota_recovered=true`。SQL 并发写入缺口由源码确认，恢复判定已动态复现；未做真实数据库并发重授权测试。

修复：请求携带查询时的身份快照，持久化原子检查当前身份，恢复再次验证身份与匹配证据。覆盖同工作区换成员、跨工作区授权、迟到响应和上游身份不匹配。`5fbb74bef` 的凭据 CAS 与 `08493b020` 的配额证据尚未贯通此链路。服务器当前 13 个有效 OAuth 账号的哈希身份全部匹配，未发现当前错配。

### B3：原生 Images 漏读图片缓存拆分，路由不同费用不同（P2）

位置：`backend/internal/service/openai_images.go:975`、`openai_gateway_response_handling.go:1783`、`openai_images_direct.go:245`。

同一 usage 含 `input_tokens_details.cached_tokens_details.image_tokens`，公共解析漏读、Codex direct 解析会读。在同一测试价卡下，实际两个解析及计价入口得到：原生图片缓存 0、direct 图片缓存 40；费用分别为 `0.000205` 和 `0.000179`。

修复：明确报告的缓存拆分由共用 usage 解析负责，端点解析只补端点特有语义。覆盖缓存总量存在/缺失、图文明细、显式零和边界，并以各路由同输入同价卡金额一致验收。属于当前仍存在的存量差异。

### B4：账号成本分档把输出计入上下文，选档口径与客户计价不同（P2）

位置：`backend/internal/service/account_stats_pricing.go:227`、`billing_service.go:1763`。

相同区间价卡下，账号统计按输入+输出+缓存选档，客户计价按输入+缓存选档。实际两条计算路径复现：输入 90、输出 20、档位分界 100，客户金额为 `0.000110`，账号成本为 `0.000220`。该问题影响账号自定义统计价卡、利润及相关统计，不代表用户扣费直接翻倍。

修复：复用统一 token 分桶、区间选档和计算入口，保留账号统计原有价源优先级。覆盖输出跨档、缓存跨档、恰等阈值与图文混合用量。近期 `8e3407c65` 涉及同函数，但差异在此前已存在。

### B5：计费缓存先停止时，API Key 窗口更新被丢弃（P2）

位置：`backend/internal/service/billing_cache_service.go:595`、`:700`，`backend/internal/repository/billing_cache.go:24`，`backend/cmd/server/wire.go:309`。

清理并发停止计费池与缓存池。后续数据库结算成功，再入队更新 API Key 的 5h/1d/7d 用量时，入队失败被忽略。实测停止后提交三类更新，余额更新 1 次、订阅更新 1 次、Key 窗口更新 0 次。该缓存 TTL 为 7 天，命中时直接使用，可影响重启或其他实例的限额准入。

修复：缓存消费者在结算排空后停止；入队失败同步更新，失败时失效对应 Key 的缓存并暴露错误。覆盖队列关闭、满队列、补写失败及下次准入从数据库恢复。生产当前没有启用窗口限额的有效 Key，因此当前配置未触发该限制偏低的业务后果。

### A4：Gemini 模型目录遗漏公开别名，并包含渠道禁用模型（P2）

位置：`backend/internal/service/antigravity_gemini_models.go:28`、`:72`，`channel_service.go:593`，`gateway_forward.go:979`。

目录候选不包含渠道公开别名；列表/详情虽会做渠道映射和账号映射检查，却未执行真实调度的渠道限制。实测 `public-gemini → gemini-2.5-flash`：列表遗漏别名，详情能查到；渠道禁止的 `gemini-2.5-pro`：列表和详情均存在，调度禁止。完全不匹配账号映射的型号已正确排除，不能误述为整个白名单失效。

修复：候选集加入公开别名，列表、详情和选号共用模型解析及限制判定。覆盖三种计费基准、精确/通配符、分组白名单、Composite 与强制 Antigravity 路由。属于 `39a09f325` 新目录链路缺口。

### A5：Antigravity 连接测试未复用真实转发的别名和协议解析（P2）

位置：`backend/internal/service/account_test_service.go:2415`、`:2465`。

真实连接测试配合 HTTP stub 复现：`public-gemini → gemini-2.5-flash` 被发往 `/antigravity/v1/messages`；`gemini-custom-* → gemini-2.5-flash` 的请求则把原别名发往 Gemini URL。前者先按原名选协议，后者只做精确映射，因此连接测试能失败而实际转发可用。

修复：复用真实转发的模型解析和协议判定，覆盖公开别名、通配符、原生模型和反向映射到 Claude。属于存量问题，裁剪保留链路时没有覆盖此差异。

### A6：Claude Vertex 服务账号不能通过通用导出导入恢复（P2）

位置：`backend/internal/handler/admin/account_data.go:202`、`:695`。

实际管理 GET/POST 路由往返测试得到：导出 HTTP 200，导入 `account_created=0, account_failed=1`，错误为 `account type is invalid: service_account`。导出保留类型，导入前置白名单拒绝，发生在凭据验证之前。创建和真实 Vertex 转发仍保留，受影响的是迁移/备份恢复入口。

修复：导入复用创建链路的平台及类型规则，允许合法 Anthropic service_account，同时拒绝已裁剪平台。验收包含凭据、区域、模型映射的完整往返。此校验来自旧提交 `b4bd46d067`。

### F1：默认价格的迟到响应覆盖管理员输入（P2）

位置：`frontend/src/components/admin/channel/PricingEntryCard.vue:423`、`:441`；条目组件索引键见 `frontend/src/views/admin/ChannelsView.vue:454`。属于当前仍存在的存量问题。

触发：向空条目加入型号 A，默认价请求未返回时手工改价并追加型号 B。返回后的回填使用旧 `newModels`，并无条件设置价格。组件复现实测把 `input_price='123'`、`models=['gpt-a','gpt-b']` 改为 `3`、`['gpt-a']`。继续保存会落入非预期渠道定价。

修复：使用条目稳定身份和编辑版本；请求返回后只回填仍未被用户编辑的目标字段，核对型号和计费模式仍匹配，保留当前型号列表。覆盖慢响应期间改价、追加/删除型号、切模式、删除条目及组件复用。

### F2：关闭帮助提示会连带关闭编辑弹窗（P2）

位置：`frontend/src/components/common/FloatingTooltip.vue:63`、`:124`，`frontend/src/components/common/BaseDialog.vue:113`、`:159`。统一浮层提交 `0092304cf` 后仍存在，旧帮助组件亦有同类问题。

触发：编辑弹窗里打开帮助提示，再按 Escape。真实 `BaseDialog + HelpTooltip` 组件组合复现：父弹窗也发出 `close`。两个 document 监听器缺少嵌套浮层的事件归属，可能结束未保存的编辑会话。

修复：让最上层浮层消费 Escape，父弹窗识别已消费事件；同一 document 冒泡阶段仅调用 `stopPropagation()` 不足以阻止其他监听器。验收为第一次 Escape 仅关闭帮助并保留输入，第二次才关闭父弹窗；另验证卸载与焦点恢复。

### F3：点击式帮助缺少键盘操作和辅助语义（P2）

位置：`frontend/src/components/common/HelpTooltip.vue:16`，`frontend/src/components/common/FloatingTooltip.vue:54`、`:178`。

触发：Tab 聚焦点击式帮助图标后按 Enter 或空格，无法打开；鼠标点击正常。已用真实组件复现。触发器是可聚焦的 `div`，没有原生按钮键盘行为，亦缺少内容关联；关闭按钮仍使用英文 `aria-label="Close"`。

修复：优先采用原生按钮；允许自定义触发器时明确键盘契约，补展开状态、内容关联和中文辅助标签。验收包含实际聚焦、Enter、空格、Escape 与焦点返回。

### F4：仪表盘后台刷新丢失成功快照，额度响应可乱序覆盖（P2）

位置：`frontend/src/views/user/DashboardView.vue:55`、`:67`、`:89`、`:93`。切回刷新提交 `933a22c71` 让已有快照时的这些失败路径更容易发生。

已复现三条路径：图表刷新失败清空已有图表；额度刷新失败清空已有额度；额度旧响应晚到覆盖新响应，实测新限额 `10` 被旧值 `999` 覆盖。控制台输出没有向页面说明数据获取失败，空结果容易被理解为没有用量或额度。

修复：同一查询条件后台刷新失败时保留成功快照，独立维护错误与过期状态；额度请求复用 `useLatestRequest`。查询条件变化时标明旧快照的所属条件。测试首次失败、成功后失败、乱序成功、迟到失败和卸载。

### F5：专属倍率读取失败被显示为默认倍率（P2）

位置：`frontend/src/views/user/AvailableChannelsView.vue:114`，`frontend/src/components/channels/AvailableChannelsTable.vue:103`，`frontend/src/components/common/GroupBadge.vue:14`。

触发：渠道列表刷新成功、用户专属倍率刷新失败。接口异常被转换为 `{}` 并覆盖原值；已有 `0.5x` 专属倍率变成默认倍率，页面没有错误提示。组件复现实测 `{7:0.5}` 被清空。

修复：分别提交两个请求的成功结果，失败时保留倍率并提示未刷新；首次失败应显示价格信息未取得。合法的“成功返回空映射”仍须清除旧配置，不能与请求失败混用。

### F6：官方参考价与实际生效价的界面语义不清（P2）

位置：`frontend/src/i18n/locales/zh/admin/channels.ts:51`，`backend/internal/service/platform_pricing.go:258`，`backend/internal/handler/admin/channel_handler.go:620`。

新价目表 `c2231e36a` 明确是独立参考目录，实际计费和自动回填仍走原有 BillingService。页面默认显示“平台基础价目表”“官方优先”“官方价格已同步”，未明确本次更新的生效范围。管理员可能据此误判实际扣费价源。此项由调用链与文案确认，未声称实测账单已经错误。

用户确定官方计费为权威价源，并安排另一会话实现实际计费接入。F6 按该并行实现核对界面、自动回填与账单的价源关系，不再采用“官方目录仅作参考”的说明。渠道覆盖、分组倍率、账号成本和请求时刻定价的优先级须按最终实现准确呈现，并以真实账单对照验收；本轮不重复实现另一会话负责的计价链。

### T1：关键测试入口静默漏测（P2）

位置：根 `Makefile:11`、`:20`、`:63`，调用入口 `.github/workflows/backend-ci.yml:61`。

31 个明确测试路径中有 3 个已不存在：`OpenAIReferralCell.spec.ts`、`OpenAIReferralCell.transport.spec.ts`、`OpenCodeGoProtocolRulesEditor.spec.ts`。平台裁剪后现名 `ProtocolRulesEditor.spec.ts` 未加入清单。实测给 Vitest 同时传入有效路径和已删除路径，会只执行有效测试并返回 0，因此 CI 绿色不能证明这些预期用例被执行。

前两条由 2026-10-04 的 `ffa982242` 删除，属于存量遗漏；第三条来自本次裁剪。另扫描 60 个构建/脚本/工作流文件并核对 192 个裁剪路径，未发现其他裁剪引起的文件引用遗漏。

修复：同步清单，并在执行前校验每个明确路径存在；不存在立即失败。验收覆盖新旧名称检索、清单全量存在性及实际执行的测试文件集合。平台裁剪验收需要覆盖工具入口和配置，而不仅是 `backend/internal` 与 `frontend/src` 中的标识符。

第一批 T1 定向验收通过。根 `Makefile` 的清单现为 29 个文件，包含 `ProtocolRulesEditor.spec.ts`；入口为 `tools/frontend.ps1 test-files <文件...>`，复用 `tools/frontend.mjs` 在启动 pnpm/Vitest 前逐个校验文件。路径相对仓库 `frontend/` 解析，与调用者工作目录无关，Windows 路径分隔符统一转换后交给 Vitest；空列表、缺失路径、目录及越界路径均拒绝。测试入口的临时目录可由 `SUB2API_FRONTEND_TEST_TMP` 指定为仓库内路径。

实际验证（命令在仓库根目录执行，除特别注明外均退出 0）：

```bash
SUB2API_FRONTEND_TEST_TMP=D:/OpenCode/Sub2API/.tmp/Review_Fixes_Batch1/Validation ./.toolchains/node-v24.22.3-win-x64/node.exe --test --test-name-pattern='explicit test|critical test|nested pnpm|external stores|directory links|direct package|missing tools' tools/frontend.test.mjs
VITEST_MAX_THREADS=2 VITEST_MIN_THREADS=1 VITEST_MAX_FORKS=2 VITEST_MIN_FORKS=1 ./.toolchains/mingw-15.2.0/bin/mingw32-make.exe test-frontend-critical
pwsh -NoProfile -File tools/frontend.ps1 test-files src/components/account/__tests__/ProtocolRulesEditor.spec.ts src/i18n/__tests__/initialLocale.spec.ts
pwsh -NoProfile -File tools/frontend.ps1 test-files src/components/account/__tests__/ProtocolRulesEditor.spec.ts src/missing.spec.ts
./.toolchains/mingw-15.2.0/bin/mingw32-make.exe test-frontend-critical 'FRONTEND_CRITICAL_VITEST=src/components/account/__tests__/ProtocolRulesEditor.spec.ts src/missing.spec.ts'
```

结果依次为：执行器 7 项测试通过；Makefile 实际执行清单全部 29 个文件、571 项测试通过（36.95 秒）；PowerShell 成功入口 2 文件、7 项通过；PowerShell 缺失分支退出 1；Makefile 缺失分支退出 2。两个缺失分支均在 Vitest 启动前报告具体缺失文件。从 `frontend/` 目录用绝对脚本路径调用同一缺失分支也正确退出 1。现有 SettingsView 测试仍输出 jsdom 网络错误和 `router-link` 警告，断言全部通过；该测试隔离噪声未在 T1 范围改动。

Windows 已实测 Node 24.22.3、pnpm 12.23.0、GNU Make 4.4.1。Linux 上使用校验 SHA-256 后的 Node 24.22.3，在服务器隔离临时目录实际执行 `node --test --test-concurrency=1 --test-name-pattern='explicit test|critical test' tools/frontend.test.mjs`，路径校验与清单检查 2 项通过（0.289 秒）。Linux CI 的 `make test-frontend → tools/frontend.ps1 → frontend.mjs` 共用调用链另经静态核对；Linux 整条 PowerShell/Make/Vitest 链未在本轮实际执行。Make 与下述 race 所需 GCC 使用 `.toolchains/mingw-15.2.0/` 工作区副本（从本机 MinGW 15.2.0 复制，约 754 MB），未修改全局环境。

### T2：Grok 配额回归等待了查询次数，未等待缓存发布（P2）

位置：`backend/internal/service/grok_free_quota_gate_test.go:84`，`grok_free_quota_gate.go:233`、`:253`。

本轮后端全量 unit 回归唯一失败为 `TestFilterGrokFreeQuotaAccountsOnlyBlocksExplicitFreeOAuth`：期望账号 `[2,3,4]`，实际 `[1,2,3,4]`。单独重复 30 次全部通过。测试等待 `repo.calls >= 1`，该条件成立时后台 goroutine 还可能没有执行缓存 Store；下一次筛选按既定 cache miss fail-open 规则放行。

源码确认了这个同步缺口，实际全包失败与它相符；尚未通过调度追踪排除所有其他时序影响，故不能声称已唯一定位所有偶发失败原因。修复测试时应等待具体缓存条目发布并确保后台任务结束，不增加固定 sleep，不改变业务的 cache miss 策略。验收要求定向高重复、相关测试组合及一次完整回归通过。

第一批 T2 定向验收与主线程完整后端回归通过。根因验证使用查询返回屏障：固定 `repo.calls == 1` 且缓存尚未发布的状态，再次调用实际筛选器得到 `[1,2,3,4]`；释放屏障后等待预期缓存条目及最终 in-flight 清理，筛选结果为 `[2,3,4]`。测试仅修改 `grok_free_quota_gate_test.go`：成功、失败负缓存、滚动恢复、负载均衡和清扫场景都等待真实发布完成；`t.Cleanup` 等待刷新收尾后才删除本实例的空 in-flight 根项；统计桩计数、查询 ID 和起点通过互斥锁读取；查询起点断言使用实际请求起止区间。没有固定 sleep 或业务缓存策略变更。

并发状态核查确认：目标测试实际使用 scheduler 实例缓存，原先五处 `openaiGrokFreeQuotaGateCache = sync.Map{}` 与被测路径无关，现已移除；滚动恢复测试也不再强删在途账号标记。生产诊断计数器是原子变量，本文件唯一的 `t.Parallel()` 只检查账号类型；相关组合另外覆盖 Gateway/legacy OpenAI 的共享缓存 sticky 路径。

定向验证使用工作区 Go 1.27.4，在 `backend/` 执行：

```bash
GOTOOLCHAIN=local GOMAXPROCS=4 ../.toolchains/go-1.27.4/go/bin/go.exe test -tags unit -p 2 ./internal/service -run 'Test(FilterGrokFreeQuotaAccounts|ResolveGrokFreeQuotaGateSettings|IsExplicitGrokFreeOAuthAccount|OpenAIAccountSchedulerLoadBalanceAppliesGrokFreeQuotaGate|GrokFreeQuotaGateIsSchedulerOnlyAdminPathUnfiltered|SweepGrokFreeQuotaGateCache)' -count=100 -timeout=5m
GOTOOLCHAIN=local GOMAXPROCS=4 ../.toolchains/go-1.27.4/go/bin/go.exe test -tags unit -p 2 ./internal/service -run '^TestFilterGrokFreeQuotaAccountsOnlyBlocksExplicitFreeOAuth$' -count=1000 -cpu=1,4,8 -timeout=5m
PATH='/d/OpenCode/Sub2API/.toolchains/mingw-15.2.0/bin:'"$PATH" CC=D:/OpenCode/Sub2API/.toolchains/mingw-15.2.0/bin/gcc.exe CGO_ENABLED=1 GOTOOLCHAIN=local GOMAXPROCS=4 ../.toolchains/go-1.27.4/go/bin/go.exe test -race -tags unit -p 2 ./internal/service -run 'Test(FilterGrokFreeQuotaAccounts|ResolveGrokFreeQuotaGateSettings|IsExplicitGrokFreeOAuthAccount|OpenAIAccountSchedulerLoadBalanceAppliesGrokFreeQuotaGate|GrokFreeQuotaGateIsSchedulerOnlyAdminPathUnfiltered|SweepGrokFreeQuotaGateCache|GetSchedulableAccount_AppliesGrokFreeSoftGate|OpenAIGetSchedulableAccount_AppliesGrokFreeSoftGate|GrokQuotaTopKAndPinnedRetry|DefaultOpenAIAccountScheduler_ShouldEscapeStickyAccount_ThresholdBoundary)' -count=100 -shuffle=on -timeout=5m
```

三条命令均退出 0：10 项测试各重复 100 次（5.701 秒）；原失败用例在 1/4/8 CPU 下各重复 1000 次（最终版本共 3000 次，10.154 秒）；相关组合在 race 检测与随机顺序下重复 100 次（最终版本 15.862 秒），未报告数据竞争。首次编译曾受其他代理正在修改的 Gemini 旧函数引用阻挡；对应修改落齐后原命令通过。完整后端回归由主线程统一执行，本子任务没有运行全包测试。

### O1：错误日志队列没有完整的停机收尾（P2）

位置：`backend/internal/handler/ops_error_logger.go:134`、`:150`、`:274`、`:291`；生产收尾 `backend/cmd/server/wire.go:143`。属于存量问题，本轮沿近期运维变更追踪确认。

生产代码检索只找到 `StopOpsErrorLogWorkers` 的定义，没有调用。即使补上调用，worker 每轮仍读取全局 `opsErrorLogQueue`，Stop 会将其置为 nil，可能使尚未进入接收或正在完成一批的 worker 阻塞在 nil channel。隔离复现中，刚启动的空队列关闭返回 `drained=false`，耗时 10.0006 秒。生产退出时队列尾部日志没有可靠的排空保证。

修复：worker 持有启动时的固定 channel，关闭后按该 channel 排空；将服务生命周期接入应用收尾，先停止产生任务，再排空队列，最后关闭数据库。测试空队列立即停止、带积压停止、正在写数据库时停止、重复停止及超时返回。不能只延长超时时间。

### O2：复用解析结果时丢失测量不完整标记（P2）

位置：`backend/internal/pkg/opsdelivery/downstream.go:27`、`:59`，`backend/internal/pkg/opsdelivery/responses_text.go:87`、`:115`；引入路径为 `369c5f5b7`。

OutputCapture 内部创建的 Body 没有 Session。文本快照与先前增量不一致、内容部件超过上限等分支直接调用 `b.Session.Missing()`，在这个路径中不会留下标记；Commit 只传递由显式 Invalid 设置的 missing 状态。

已复现：先收到增量 `abc`、随后最终快照 `xyz`，最终结果是 `incomplete=false, chars=3, outcome=completed`。无法可靠核对的吞吐样本仍会被当作完整样本。

修复：解析器内部记录测量质量，随 OutputObservation 一起传到成功写出后的提交边界。不要直接把 Session 注入提前解析路径，否则未交付的缓存内容会提前影响统计。回归覆盖快照冲突、部件上限、无效 JSON，以及写出失败时不发布未交付计数。

### R1：官方价目表的格式变化保护存在缺口（P2，条件性问题）

位置：`backend/internal/service/openai_official_pricing_parser.go:90`、`:121`、`:142`、`:209`。

当前官方文档已独立下载并通过现有实测测试，解析为 56 个模型、236 条费率、9 条适用说明。没有发现当前文档整体不可用。

两个反例已复现：将一个聊天表的表头 `Model` 改为 `Model name`，解析器不报错而静默漏掉该表；模型带 `<128K context length` 时，解析结果仍使用全局 `272000` 阈值。后一情形不在本次下载的现行文档中，属于支持语法与解析契约不一致，不应描述为现行价格已错误。

修复：在支持区段内识别并验证所有表格，出现未知表头时保留上一成功快照并提示失败；模型自身的阈值应被解析或被明确拒绝，不能忽略后套用其他阈值。增加完整真实文档夹具及结构变更用例，保留来源版本和可追溯性。

## 维护与交互改进

- 官方价目表成功加载后只在 `updating` 时轮询，没有切回浏览器页签时重新读取；组件验证推进 601 秒并触发可见事件，GET 仍只有一次。建议面板复用 `usePageVisible`，读取服务器快照与手动触发官方更新保持不同语义。位置：`PlatformPricingPanel.vue:131`、`:157`。
- `DEV_GUIDE.md:50` 仍写 push/PR、每周扫描及 tag 发布，当前工作流为 `workflow_dispatch`；文档中的 lint 版本与当前 `v2.15.0` 不一致。更新文档和实际执行入口的对应关系即可，无需触发云端工作流。
- 多实例部署下，`ops_delivery_coverage` 只有 bucket 主键（迁移 257 第 19 行），当前完整覆盖判定不能区分某个实例漏采而另一个正常。当前未执行多实例故障验证；若要承诺集群完整覆盖，需先定义实例集合、采集代际和缺口合并语义。
- 运维测量清理使用整段 DELETE（`ops_cleanup_service.go:352`），与其他表分批清理不同。未做大数据量压测；建议在容量治理阶段核对删除规模、锁等待、WAL 和超时，再决定分批或分区方案。
- 余额预留在 `billing_inflight_reservation.go:114` 的 HandlerDone 停止续期，即使异步计费引用尚在。若排队超过剩余 TTL，保护可能提前消失；本轮未复现该长队列条件，作为待压测疑点保留。

## 跨端点图片计费口径

Responses 图片工具采用按张价卡时，本轮经用户选择，按成功交付的完整图片数收费；断流前未交付的图片不计张数，与 Images 口径一致。token 价卡继续按上游报告用量结算。审阅时实测 Responses 流在下游写出 0 字节时仍返回 `imageCount=1`，Images 流式端点同条件计数为 0；第二批按已确定口径修正并验证跨端点金额、部分交付和去重。

异步 Images 的“失败仍按上游 token 收费”已有明确文档和对应测试，符合当前规则，不列为缺陷，也不纳入本轮修复方案。

## 生产服务器核查

使用用户提供的 SSH 密钥连接 `38.95.78.111`，核查时刻为 2026-11-29 23:12—23:15（数据库时区 +08）。SQL 在 READ ONLY 事务中执行，并设置 10 秒语句超时与 1 秒锁等待；未修改生产状态。

| 项目 | 实际观察 | 对结论的影响 |
|---|---|---|
| 部署版本 | 容器 healthy，OCI revision 为 `148a1dbd125309a26ee9d654de5bcfab1758f284` | 比本轮本地基线少 5 个提交，不能把本地新功能视为已经上线 |
| 数据库 | PostgreSQL 18.4；最新迁移 `260_ops_delivery_timing.sql` | 迁移 261 尚未执行，结构删除仍需与新版部署配套 |
| 旧平台配置 | 七类旧平台账号/分组为零，旧目标 Composite 路由为零 | A1 的存量触发条件当前不存在 |
| 旧专属存储 | 四张专属表记录均为零，非零冻结余额为零 | 当前数据满足迁移已有的这些前置条件；没有在生产执行迁移 |
| 有效账号 | OpenAI OAuth 13，Antigravity OAuth 1 | Antigravity API Key proxy 相关反例当前无对应生产账号 |
| 近七天用量 | 2737 条，其中 387 条图片用量、387 张；原生 Gemini 端点 0 条 | 图片功能存在实际使用；A2/A3 当前没有线上请求样本 |
| 图片入口 | edits 384 条、generations 1 条、responses 2 条 | 存在 Responses 图片用量，但不能据此判断其是否发生交付失败 |
| 配额身份 | 13 个 OAuth 快照身份与当前成员哈希全部匹配，member mismatch 为 0 | 未发现 B2 当前已形成错配，不排除重授权时的窗口 |
| Key 窗口限额 | 启用 5h/1d/7d 限额的有效 Key 为 0 | B5 的准入后果当前未启用 |
| 异步图片后台配置 | `image_storage_config` 设置记录不存在 | 尚不能确定异步功能关闭，代码允许从配置文件回退；本轮未读取完整敏感配置 |
| 错误记录 | 近七天保留 8 条；图片/原生 Gemini 路径中 4 条 429、1 条 502 | 未发现已记录的数据库关闭/用量提交失败证据，记录数量不等于全部历史故障数 |
| 文件日志 | 现存文件约 9.3 MB、21656 行，时间戳约 2026-11-29 03:30—23:15 | 固定错误模式未命中；文件不足七天，且漏记本身是审阅项，不能证明从未漏账 |

按生产 revision 对应源码比较，异步图片 handler、direct 图片解析、计费缓存文件与本轮相同；账户统计及停机 wiring 在后续平台裁剪中有删除变更。以上线上数据只用于判断触发条件和可见影响，不能替代故障注入复现。

## 现有设计值得保留的部分

- 平台统一清单、共用协议代码与平台专属能力分开，是此次裁剪的正确方向。历史 SQL 迁移、其他平台可承载的同名模型、Antigravity Gemini 协议及独立内容审核不能按字符串命中删除。
- 权威 WHAM 配额、凭据观测代际、数据库与调度 outbox 的原子更新，以及请求级定价时刻，都是维护账号状态和结算一致性的必要机制。
- 运维采集与账单用量分离、只统计成功写出后的输出、对缺少 tokenizer/logprobs 的场景明确使用字符单位，方向合理。
- 前端已有 `useLatestRequest` 和 `useTableLoader` 可复用；账号编辑按重新打开或账号 ID 变化回填，而不是随每次后台刷新重置草稿，相关现有测试通过。
- 官方价目表保留成功缓存、区分 null 与零价格、标明来源和版本、限制下载大小及重定向范围，应继续保留。

## 渐进解耦与代码规范方案

### 先固定业务结果，再提取公共流程

先修复已确认问题并保留原触发路径的回归。转发层统一表达已交付输出、上游已报告用量、协议终态、客户端断开、可否继续换号等事实，沿用现有 ForwardResult 和 RecordUsage 输入收敛字段。计费和运维各自消费这些事实，避免在多层通过字符串或 HTTP 200 推断业务成功。

通用部分优先抽取当前确实重复的准入、尝试状态和结算提交代码；各协议的流解析、终止条件和供应商认证继续由明确的适配实现负责。此次只有六个平台，没有必要先引入新的插件框架或通用工作流引擎。

### 收敛状态写入与服务生命周期

账号凭据、配额快照、模型目录和可调度状态应有清楚的写入所有者；所有会与后台刷新竞争的写入沿用 revision/CAS 与 outbox 约束。停机采用依赖顺序：停止接纳和产生任务，等待或取消在途业务，排空结算与日志，再关闭存储。并行只用于没有依赖关系的步骤。

OpsService 的方法名应对应实际生命周期；例如 `StopRuntimeSettingsRefresh` 同时关闭 Delivery Collector，会使调用方难以看出依赖。可先拆出显式停止职责，再逐步把全局错误日志队列变成注入的服务实例。

### 官方价源与账单一致

官方价源负责下载、解析、版本和有效期，账单计算统一由计费管线消费请求时刻的价格快照。用户指定的权威计价接入由另一会话实施；本轮负责解析边界回归及界面语义核对，最终验证用户账单、账号成本和利润门使用已确定的规则。

### 按已有业务保存边界拆前端

当前 `SettingsView.vue` 为 13203 行，`GroupsView.vue` 为 6696 行，账号创建与编辑分别为 6511、6134 行。后端 `openai_account_scheduler.go` 为 3272 行，`ops_error_logger.go` 为 2701 行。行数本身不是缺陷，但对应文件同时承担多个配置域、异步状态或业务阶段，已出现可观察的竞态和生命周期问题。

先拆已有独立读取/保存接口的设置区；随后提取账号创建/编辑共享的字段区域和载荷转换。保持编辑草稿、远端成功快照、后台刷新状态分离，统一首次失败、刷新失败、空数据和旧数据的页面语义。每次迁移一个业务区并验证完整保存流程。

### 代码规范以边界和错误语义为主

保持现有格式化和静态检查，避免仅为统一外观大范围改动。新增约束重点放在：接口输入与枚举的验证、显式错误返回、失败与空值区分、异步请求版本保护、后台任务停止契约，以及 SQL 持久化职责归属。公共协议和平台名称使用统一来源，测试清单和工具入口必须随重命名更新。

## 建议实施顺序与验收

| 批次 | 范围 | 实施边界与验收 |
|---|---|---|
| 第一批：升级与结算 | A1—A3、B1、B5、O1、T1、T2 | 封闭旧平台入口、修正 Gemini 结算事实、按依赖顺序停机，完善测试入口；逐条原触发路径通过，结算次数准确，关闭期间无遗失任务 |
| 第二批：身份与价格一致性 | B2—B4、A4—A6、Responses 图片交付计费、异步计费预留续期 | 原子身份校验、共享用量解析与选档、统一模型发现/测试、补齐 Vertex 往返；真实存储竞态、各路由金额对照、失败结算与导出导入全部通过 |
| 第三批：编辑与观测 | F1—F6、O2、R1、价目快照刷新、开发文档、运维覆盖口径与分批清理 | 保护草稿与成功快照、修复浮层键盘行为、讲清价源、传播测量质量、严格验证文档格式；组件反例、真实浏览器完整操作和数据库清理验证通过 |

修复各项时以本报告的触发条件为回归入口。公共接口或模块关系变更后跑后端全包 unit、受影响的 PostgreSQL/Redis 集成、前端全量测试和构建；涉及页面操作的部分再做真实浏览器验证，覆盖首次加载、刷新失败、迟到响应、保存、关闭和重新打开。平台升级以隔离数据库验证成功/拒绝路径；上线后复核镜像 revision、迁移 261、存量保护与旧调度空索引。

三批修复均已获执行授权，当前验收状态见下文。生产升级、迁移和缓存清理等待新版部署；Responses 按张计费采用成功交付的完整图片数。用户选定运维覆盖只表示已收到样本的时段，多实例完整性未验证；过期测量数据采用有界分批清理，接受耗时及写入开销增加，以缩小锁范围并保留取消前进度。

## 验证记录与范围限制

### 第一批修复与验收

第一批范围为 A1—A3、B1、B5、O1、T1、T2。用户确定的停机策略为尽快重启、允许中断未完成图片任务；完成结果与冻结账单先持久化，重启只补账。完整单元回归、全仓静态检查、构建和相关真实存储验收通过。

| 项目 | 修复行为与验证依据 |
|---|---|
| A1 | 迁移检查有效旧平台账号、分组和组合路由；管理写入、调度及出站共用平台边界。七类旧平台与六个保留平台的迁移、接口、协议回归通过。 |
| A2、A3 | Gemini 异常与可结算结果分别返回；只有完整写出的实际图片参与按张计费；零图按张/按次价卡费用为 0，显式 token 价按已知用量收费。真实 handler 的 532 个组合及 16 个请求语义场景通过；协议矩阵的 30 轮随机竞态检查通过。 |
| B1 | 取消未完成生成和上传；终态与冻结用量同一次 PG 提交。专属 worker 原子提交扣费、回执和图片平台额度，严格失效缓存后确认；重复恢复不重复扣费。提交回执丢失、失败 token 费用、并发认领、重启恢复、预留交接、单任务故障不阻塞健康账单及停止后禁止新增 SQL 均通过。 |
| B5 | 缓存队列关闭或已满时同步更新 API Key 窗口用量，更新失败后用独立超时失效缓存。真实 Redis 覆盖队列满、已停止、响应丢失、并发普通用量与恢复读取。 |
| O1 | 日志 worker 捕获固定队列，修复满队列日志的锁重入；生产收尾在依赖的存储关闭前排空。空队列、积压、并发停止、重复停止及超时后继续等待通过。 |
| T1、T2 | 关键清单 29 文件、571 项通过，缺失文件在 Vitest 启动前失败；Grok 配额测试等待缓存真正发布，原失败用例 3000 次和相关组合 100 轮竞态检查通过。完整后端 unit 回归通过。 |

实际组合验证：

- 根目录运行 `PATH="$PWD/.toolchains/go-1.27.4/go/bin:$PATH" GOTOOLCHAIN=local GOMAXPROCS=4 GOFLAGS=-p=4 .toolchains/mingw-15.2.0/bin/mingw32-make.exe -C backend test-unit`，全包通过；handler 71.800 秒，service 338.424 秒。此前两轮失败分别暴露平台测试旧夹具、接口桩缺失及同组 profile 替身污染，均按原断言修正后重跑。
- 完整 `make -C backend test` 入口复验通过：unit 全包通过，handler 重跑 64.310 秒；`golangci-lint run ./...` 为 `0 issues`。该入口复用 `test-unit`；lint 启用同一 `unit` 标签，覆盖实际单测文件，新增的类型检查保留原值断言。共享指针测试 helper 在 unit/integration 标签下均可用，依赖 unit 夹具的两份纯单测声明正确标签；service 的 integration 标签编译通过。
- `go test -p 1 -race -tags unit ./internal/handler ./internal/service -run 'Test.*(AsyncImage|ImageTask|Inflight)' -count=5 -timeout=8m`，两个包通过，分别 7.752、32.002 秒。
- 隔离 PG 15.14 和 Redis 8.10.3 的四批组合共 116 组、200 个子测试通过，无失败或跳过。范围包含迁移 261/262/263、终态存储、冻结账单、平台额度窗口与管理显示、实际 Redis Lua、B5、预留及账单回执。PG overlay 仅替换测试 harness，不替换生产实现。
- 数据隔离复核纠正了首次分库验收的局限：本批 durable usage 夹具留下 12 条回执、12 个用户，导致后续活跃用户断言得到 13。补齐按夹具自身 ID 的清理后，同进程、同库的“管理重置 → durable usage → 完整日志套件”连续三轮通过，共 9 组执行、174 子测试；原始宽组合 69 组、181 子测试通过，夹具相关对象残留为 0，统计断言保持原值。扩大组合另遇存量 `TestUsageLog_UpstreamModelMismatchFilterAndPartialIndex` 的索引计划断言失败；该查询计划问题未在本批扩展修改，不能把本次定向集成结果描述成全仓 integration 全通过。
- `CGO_ENABLED=0 go build -trimpath -o ../.tmp/Review_Fixes_Batch1/server.exe ./cmd/server` 成功，Wire 依赖已重新生成；`git diff --check` 通过。
- Linux Docker Compose 5.4.0 在服务器隔离临时目录通过简易模式环境检查及四入口 `stop_grace_period=45s` 渲染检查；本机安全和网关配置脚本通过。本机缺少 Docker，简易模式脚本首次本地执行失败，故改在上述隔离目录验证；生产 Compose 配置未修改。

平台额度的持久化图片部分独立于普通 Redis 绝对快照；管理页和准入按同一窗口合计，窗口版本阻止重置前快照回写。窗口外图片额度事件按 720 小时清理，每轮最多 16×1000 行、预算 5 秒；原账单去重保留独立控制。未配置平台额度的缓存命中路径保持零次 SQL。

本轮临时 PG/Redis 进程均停止，测试数据库已回收。服务器的临时前端/Compose 检查目录已清理；Linux Node 24.22.3 保留在服务器项目 `.toolchains/`。本机临时前端与部署打包文件、验证用服务可执行文件已移入回收站；用于后续批次复验的夹具和脚本仍集中在 `.tmp/`。

已确定的限制：恢复保证以 PG 中已经提交的冻结账单为边界；强制终止前尚未持久化的任务不自动重新生成。停机停止本实例的预留续期，Redis 预留保留到恢复释放或原 TTL 到期。迁移 261—263 与 45 秒停机宽限期尚未部署到生产。

### 第二批修复与验收

第二批范围为 B2—B4、A4—A6，并包含用户选定的 Responses 图片交付计费及普通异步计费预留续期。定向验证通过；早期完整回归暴露的两处测试同步问题已修正并定向复验。官方计价合入后的完整组合又发现五组交叉失败，按下文分工修正后，最终完整 unit、lint 与 embed 构建通过。

| 项目 | 修复行为与验证依据 |
|---|---|
| B2 | WHAM 请求携带实际使用的身份，写入、阈值恢复、quota-429 恢复在数据库内核对凭据、成员、工作区及 FedRAMP；Spark 写入锁定母账号并核对归属。真实 PG 的 30 个并发重授权组合通过。独立复核补齐 reset 后处理与额度缓存的同一身份保护：18 个并发身份变化、10 个新运行状态保护及事务回滚通过；迟到结果不清新状态，也不写入旧身份展示缓存。 |
| B3、B4 | 图片缓存拆分共用解析；三条真实 ForwardImages 路由在同价卡下费用一致。账号成本和客户计价共用输入上下文选档，原反例金额均为 `0.000110`；161 组定向及 48 组 race 通过。 |
| A4—A6 | 目录候选包含公开别名，列表、详情和调度按同一映射及限制判定；连接测试按映射后模型选协议；Vertex 服务账号管理 HTTP 导出导入往返通过。扩大定向及五轮 race 均通过。 |
| 共享账号缓存 | 扩大 race 揭示生产模型映射缓存内部读写竞争；完整不可变状态改为一次原子发布。原渠道测试保留共享账号和并行执行，新增共享账号八类状态回归；专项五轮 race 的 service/repository 为 1.829/8.310 秒，平台扩大五轮 race 的 handler/admin/service 为 17.610/7.376/287.936 秒，全部通过。 |
| Responses 图片计费 | HTTP、JSON、SSE→JSON、compact 和 WS 桥接按实际成功写出并完成 flush 的完整图片计数，SSE 必须写出事件结束空行。上游完整输出事实独立保存，零交付不切换 token 价源；显式按张价卡的零图费用为 0，token 卡保留上游用量。失败结果返回后停止重试，风控和普通结算共用单次账务提交。真实 handler、188 个价卡子测试及独立 HTTP 反例通过，包括 `net/http.Server` 缓冲后连接关闭。 |
| 预留续期 | 普通、固定费用、订阅和 API Key 范围在全部计费引用结束前保持续期；真实队列屏障、40 个终止路径、并发引用和真实 Redis 验证通过。 |

主线程合并检查使用 Go 1.27.4、MinGW 15.2.0、PostgreSQL 15.14：HTTP/handler/flush 定向组合通过（service 6.022 秒、handler 5.894 秒）；独立 HTTP overlay 全部通过（4.434 秒）。配额重置真实 PG 复验通过（4.394 秒），随后停止该隔离数据库；服务构建成功。子任务中一次自动安全检查中断了代理，主线程核对已落盘代码和记录后完成接回及复验。

最终三轮定向 race 的 service/handler/httputil 分别为 29.260/6.257/1.097 秒，全部通过。该筛选未命中管理端实际测试名称，随后使用 `^TestOpenAIResetQuota|^TestOpenAIRefreshQuota|^TestOpenAIQuotaEmptyUsage|^TestNewOpenAIOAuthHandlerKeepsNil` 补跑管理端三轮 race，通过（1.992 秒）；未将零命中结果计为验收通过。

完整 `make -C backend test` 的 service 包运行 338.684 秒，失败两项：`TestScopedAdminOpenAIUsageReadPreservesSchedulingPause` 的成功夹具未提供新的身份匹配证据；`TestPassthroughIngressFollowUpCallsBeforeTurnAfterBeforeRequest` 只等客户端收到响应，未等写出后的结算回调完成。前者补齐身份夹具后相关 10 轮 race 通过（12.438 秒），后者按真实回调同步后四项各 100 轮 race 与 passthrough 组合通过；业务断言保持。其他 unit 包通过，单独全仓 lint 为 `0 issues`。这些后端结果对应官方计价接入之前的代码；接入后的完整组合通过结果见下文。

### 第三批实施与并行边界

前端 F1—F6、页面可见刷新、O2 测量质量、覆盖口径和分批清理均通过定向验收，前端完整合并检查通过；后端与官方计价第一批组合的完整 unit、lint 及 embed 构建通过。开发指南已按现有四个手动 workflow 与 golangci-lint v2.15.0 更新。

F1/F6 与价目页可见刷新完成独立验收：6 个生产文件、3 个测试文件，定向 Vitest 8 文件/92 项通过（7.75 秒），Chrome 真实路由流程通过（24.76 秒）。四个入口均使用稳定条目对象和逐字段编辑保护，覆盖价格 0、主动清空、型号增删、模式/平台往返、相邻/当前条目及外层规则删除、关闭重开。实际保存 6 次，含受控失败重试；请求载荷保留价格编辑且不保存查询来源元信息。前端显式传递所在平台，接收可空基础价、来源、版本及端点限定缓存提示；切回标签仅 GET 缓存，手动更新才 POST，失败保留成功数据，卸载后不重启轮询。主线程回读桌面/390 px 截图，显示正常，服务和浏览器已停止。

上述浏览器使用受控本地 HTTP。真实后端回填核对发现“型号存在但无 Standard 价”分支的 `found:false` 与来源 `unpriced` 契约不一致，计价会话已修正并补 fast-only 型号断言；主线程回读确认该分支返回 `unpriced`。前端按 `found:false` 显示无可回填基础价。

F4/F5 完成独立验收：5 个生产文件、5 个测试文件，定向 9 文件/54 项通过。图表、额度保存成功快照并阻止旧响应回写；旧图表明确标注原日期/粒度，后台刷新保留 canvas。渠道与倍率独立发布成功结果，首次失败显示未知，后续失败保留倍率，成功空映射才清除专属配置；GroupBadge 原有 null 语义保持，14 个直接调用文件已核对。Chrome 16 组真实页面场景覆盖登录、刷新失败、条件切换、恢复、乱序、空结果、真实标签切回、卸载重进及退出，页面异常和意外请求均为 0。主线程回读条件变化图表和窄屏倍率未知截图，提示及布局正常。受控 API、Vite 和 Chrome 已停止，临时浏览器资料已回收。

O2 已复现并修正解析器内部质量标记丢失：快照内容冲突、较短或空的最终快照、条目标识冲突、标识过长、内容部件上限均保存本地测量标记，随成功写出的观察提交；丢弃的观察不影响真实会话，计数仍等待成功 flush。完整 `opsdelivery` 包三轮 race 通过（5.767 秒）。真实 writer 的成功、丢弃、写失败及 flush 失败，以及大型混合图片的 handler 三轮 race 通过（32.142 秒）。大图原有 1 秒测试配置在普通三轮运行通过（4.405 秒，含质量 writer 回归），但竞态检测开销使两个 5 MiB 帧的处理超过该期限；测试预算改为 30 秒，保留计时扫描器路径与全部业务断言。生产超时行为未改。

O2 独立复核未发现新增实质问题，额外 3 个测试函数、14 个场景通过（0.504 秒），覆盖丢弃后迟到观察、空 Commit、不重放质量标记、正常空/短快照、不同 item/part 和 WS 下一轮隔离。质量标记在写入成功后的 Commit 进入 Session，字符数在成功 Flush 后发布，延续原有 Invalid 路径的提交语义。

F2/F3 的公共 Escape 层及原生帮助按钮实现通过 12 文件、70 项组件测试；Chrome 158.0.8127.38 的 9 组真实组合组件交互通过，包含草稿保留、两次 Escape、Enter/Space、关闭后焦点、嵌套弹窗/提示、自定义 trigger、卸载重挂载、390 px 窄屏及明暗主题，页面脚本错误为 0。核对全部 70 处浮层调用及 8 处自定义 trigger，无嵌套按钮；主线程回读草稿、窄屏和深色截图，未见溢出。定向 ESLint 通过。追加复核修正了事件截断导致其他下拉菜单不能关闭的新回归：最上层帮助在 window 捕获阶段消费 Escape，普通弹窗保持既有 document/window 处理；原/新版本浏览器对照 30 条、修正后 15 条断言与 24 项组件用例通过。没有帮助时，同次 Escape 同时关闭下拉框和允许关闭的父弹窗是已核实的存量行为，本轮保持。

运维覆盖与清理已通过定向验收。界面在零、部分、全部所选时段有样本时都说明“基于已观测数据，多实例完整性未验证”；主线程回读 1440 px 桌面和 390 px 提示浮层截图，换行及显示正常。清理采用 coverage → buckets → requests、每批 5000 行及 5 秒期限，独立提交；请求选择加行锁，等待并发完成后重新检查保留条件。真实 PG 的三阶段锁等待、取消进度、重跑、截止时间边界、未结束请求宽限及并发完成均通过；超时约 5.1 秒，取消约 0.10～0.16 秒，已提交的 5000 行进度保留。service/repository 定向 race 分别通过（19.428/4.512 秒），前端组件与语言键 10 项通过。

最终清理样本使用 PG 15.14：10 万请求/20 万桶为 1.582 秒、27.0 MiB WAL；50 万请求/100 万桶为 20.405 秒、306.6 MiB WAL。该完整分批实现与前期 helper 对照的删表方式不同，两个样本不作为等价性能对比。相较原整段清理，分批写入开销增加；缩小锁范围、保留取消进度是用户已选择的取舍。验证 PG、浏览器及 devserver 已停止，55450/28104 端口释放，测试数据和临时运行文件已回收。

另一会话正在实施用户授权的官方权威计价，新增 `openai_price_selection.go`、上下文开闭边界等计价契约；主线程确认归属后保留其改动，暂停同一解析器的并行写入。F6 的价源说明和 R1 的独立阈值回归按该契约调整。接口落齐前，`OpenAIConsumptionIdentity` 未定义曾阻挡 service/handler 的合并编译；本轮不以临时桩绕过该依赖，也不覆盖并行实现。

用户授权会话间通信后，双方确认生产计价与解析器由 `ses_dd904b799ffeZRD3NqA9GD32iJ` 负责，本轮负责前端交叉文件及独立回归。它已报告 `TestOfficialPricing*` 与 `TestPlatformPricing*`（含本轮反例和完整原文）通过。回填接口增加显式 `platform=openai`，使用同一快照的 Standard/短上下文基础价并返回来源、版本；不支持值为 null，免费为 0，端点限定缓存价留空。前端按此契约接入，完整组合验证在双方共同停止后端编辑的窗口完成。

用户提供截图后，主线程核对提交 `369c5f5b7` 与会话最终回复，定位下游大图采集及待发布会话为 `ses_de1d0ab93ffeTIJOElLEZoRzwY`（`opencdoe 的 nextseek 是否支持四款生图模型 (fork #2)`），并向它和计价会话发送协调消息。本轮组合验收结果已交回；计价会话同步其后续工作完成边界，发布会话等待第二批完成后核对最终代码稳定点及原用户授权范围。

计价会话确认停止后端编辑后，主线程执行完整 `make -C backend test`（托管作业 `sh_228c16424001J1BD1x5lq5A3la`），随后执行含前端资源的构建。回读其 `Pricing_Exemptions_Summary.json` 为 716 项通过、0 失败/跳过；`Frozen_Settlement.jsonl` 与汇总为 16 项通过、0 失败/跳过，覆盖冻结价格与版本的 JSON 恢复、真实 PG 图片回执失败事务回滚、重放不重复累计和普通扣款失败后的恢复。该定向证据与全量验收分别记录。

该次全量 unit 未通过：handler、routes、service 三包共 5 个测试函数出现失败，service 耗时 334.208 秒，`make` 退出 2，未运行其后 lint。失败为 `TestResponsesImageDeliveryErrorSettlesOnce` 的按图片段、`TestCompositeCompatibleImagesEndToEnd` 的三条成功路由、`TestImagesBillOnlyDeliveredOutputs` 的 token 价卡、`TestForwardAsChatCompletions_StructuredInputRetrySafetyBoundaries` 的两条带用量错误、`TestGPT62RecordUsageUsesRequestPricingAt` 的时段价。主线程核对 HEAD 与历史提交 `aa1a1b11c`：按张开关仅作用于专用图片端点，Responses 用例需显式配置模型按图价卡；图片 token 价留空继承目录图片价。handler 夹具补明确按图模型配置，0/.25 金额及交付、单次结算断言保持；其余夹具、生产路径和失败用量契约由计价会话修正。单独 `go build -p 4 -tags embed -trimpath` 成功；全仓 lint 发现 `openai_gateway_service.go`、`openai_gateway_usage.go` 两处 gofmt 问题，随计价文件修正一并处理。该轮失败保留记录，修正后的复验结果如下。

五组失败修正后，计价会话定向汇总为 362 项通过、0 失败/跳过，结构化错误用量另有 28 项通过、0 失败/跳过。主线程回读确认：Composite 的显式分组图价恢复专用 Images 路径；内嵌精确型号价卡复用既有 Ultrafast 能力与促销边界，保存分段有效期并将实际价卡纳入版本；失败响应保留用量且仍只发一次请求；图片 token 夹具补显式图片输出价，并增加留空继承目录的独立断言。主线程独立执行两组真实 handler 的三轮 race 通过（7.002 秒），原交付与金额断言保持。完整 `make -C backend test` 在修正后的第二次静止窗口通过：handler 75.891 秒、routes 12.992 秒、service 331.072 秒，全仓 lint 为 `0 issues`；托管作业 `sh_228d0803b0016fM29UwQngIuUc`。随后 `CGO_ENABLED=0 GOTOOLCHAIN=local GOMAXPROCS=4 go build -p 4 -tags embed -trimpath` 再次通过，`git diff --check` 通过。普通 unit 输出不汇总测试内的跳过数量，不能据此声称零跳过；真实存储依赖由上述定向 PG/Redis 验证覆盖，不代表全仓 integration 通过。

本次窗口记录后端代码及嵌入资源清单于 `.tmp/Review_Fixes_Batch3/Coordination/Backend_State.json`：HEAD 为上述 `d65a8003…`，相对 HEAD 的 231 个后端改动路径及 184 个已构建前端文件；清单 SHA-256 为 `5f0a31fba688d5ea24e06335436671be0b1a9f84925d7585f28008e2889027dd`。构建后运行 `Backend_State.mjs verify`，逐文件内容与记录完全一致；结果交回计价与发布会话后解除静止窗口，计价第二批可继续。本轮未暂存、提交、推送或触发云端构建，最终发布文件集与授权范围由发布会话再核对。

本轮后台测试、临时数据库与浏览器作业均已结束，第二批及第三批验证用 `server.exe` 已移入回收站，必要验证证据与代码清单保留。计价会话继续使用的独立测试数据库及第二批临时草稿由该会话管理。

全量期间计价会话保持后端静止，并开始第二批前端双窗口额度展示，涉及 `types`、`AccountUsageCell.vue`、`UsageProgressBar.vue`、中文文案及对应测试；配套 `official_quota` 后端尚待实施。这批新改动不在上述 391 文件/3281 项及前端构建的通过快照内，需由计价会话完成前后端最终验收。当前后端完成通知仅结束本轮静止窗口，不表示第二批已就绪；发布会话已获同步。当前 embed 构建使用上一轮已通过的前端 dist。

发布会话确认三方共用 `D:/OpenCode/Sub2API` 的 `main`；主线程实读当前 HEAD 为 `d65a80030995340ca8a379d78a20f2d871209552`，本轮测试针对该 HEAD 加共享工作区未提交后端改动。发布会话保持后端和暂存区不动，等待两方最终交付后核对实际文件集、稳定点及原用户授权范围；官方计价第二批仍未完成，生产数据回填不在其发布授权内，部署由用户执行。其 31699 项/114 包结果仅对应线上基线加大图采集补丁，不作为当前组合结果。

前端合并检查：`tools/frontend.ps1 run build` 通过语言键检查、vue-tsc 和生产构建，Vite 构建 23.47 秒；`run lint:check` 在修正新增测试两处调用换行后通过。首次全量 Vitest 为 390 文件通过、1 文件失败，3280 项通过/1 项失败（200.87 秒）；运维详情测试的 i18n 桩缺少 `locale`，补齐后两份受影响测试共 49 项通过，lint 再次通过，完整 Vitest 复跑 391 文件、3281 项全部通过（202.61 秒），包含计价会话新增的官方消耗显示状态。构建仍提示旧 Browserslist 数据、Node DEP0190 和现有较大代码块；未为这些提示更改依赖或分包方案。

严格 ABA（身份字段和版本全部改回完全相同值）的区分不在当前 CAS 能力内；已验证的拒绝条件是当前身份、凭据版本或待恢复运行状态与请求快照不同。没有新增全局身份修订号。

### 三方最终组合交回

官方计价会话 `ses_dd904b799ffeZRD3NqA9GD32iJ` 完成第二批双窗口估算、活跃采样、质量归档与历史统计校正工具，并在完成时间归属、客户/官方计价时刻分离及 ResetCredit 事务修正后重新执行最终验收。以下结果由该会话执行，主线程回读证据核对，复用与当前源码一致的结果。

| 验证 | 最终结果与证据 |
|---|---|
| 后端完整 unit | 原始 `Backend_Final_Full.jsonl` 独立计数为 32186 个通过事件、40 个跳过事件，未发现 fail 事件；汇总退出 0。计数包含父测试及子测试。 |
| 静态检查与构建 | `Backend_Lint.log` 为 `0 issues`；`Final_Checks_Summary.json` 中 embed 服务端、CLI 构建及帮助入口均退出 0。 |
| 相关真实 PG/Redis | 两份 ResetCredit 事务集成汇总为 137+5=142 项通过、0 失败/跳过；覆盖事务内账号快照的提交和回滚。 |
| 三轮竞态检查 | `Completion_Race_Summary.json` 为 642 项通过、0 失败/跳过，包含终态接收时间与真实 handler 路径；数量包含三次重复执行。 |
| 前端完整检查 | `Frontend_Acceptance_Vitest.log` 为 391 文件/3285 项通过；lint、typecheck、build 均退出 0。 |
| 真实浏览器 | `Frontend_UI_Acceptance/Results.json` 记录 48 组通过，使用实际组件与本地 DTO 夹具；覆盖明/暗、390/1280 px 及查询、重置、详情、错误恢复。 |
| 历史统计 CLI | 6 项真实 CLI 验收通过，预览后导入 2 条/0.003 USD、重复导入 0 条，客户余额、订阅、配额及历史扣费保持一致；此为隔离数据库验证。 |

证据均位于 `.tmp/OpenAI_Quota_Investigation/Implementation/`。主线程运行 `Backend_State.mjs verify .tmp/OpenAI_Quota_Investigation/Implementation/Backend_Final_State.json` 成功：HEAD 为 `d65a80030995340ca8a379d78a20f2d871209552`，258 个后端改动路径及 184 个 dist 文件与验收时完全一致，清单 SHA-256 为 `3bac7c975037ee21b55905269153627c325967fad29c61fc12667b0971de4714`。前一阶段的 231 路径清单保持原字节，SHA-256 仍为 `5f0a31fba688d5ea24e06335436671be0b1a9f84925d7585f28008e2889027dd`。两份清单分别描述各自阶段，不混用。

40 项跳过逐项列于 `Closeout_Summary.json`：29 项其他 DB/Redis 夹具未注入、5 项外网/真实账号条件、4 项占位/历史/平台限制、2 项非流式不适用组合。142 项相关集成不代表消除了这些跳过。运维清理等与前一阶段清单相比未改动的源码沿用此前真实存储证据；发生变化的账号、计价和转发链采用本轮组合结果。本轮仍未运行全仓 integration，原索引计划断言失败保留原记录。

发布交接另纳入 `.gitignore` 对 `docs/OPENAI_CONSUMPTION.md` 的例外及该操作文档、迁移 264/265、统计校正 CLI 的范围核对。全部业务改动仍未暂存/提交；本会话仅更新验收报告并发送证据核对结果，未触发推送、云端构建、生产迁移或正式回填。没有真实收费上游、生产覆盖和长期在线观察证据；缺少原始用量或历史价卡的数据不能精确恢复，生产回填须另获授权。详细交付与启用清单见 `Implementation/Delivery.md` 和 `docs/OPENAI_CONSUMPTION.md`。

### 上线后七项收尾

用户授权继续处理剩余问题并进入服务器测试。本轮生产验证基线为 `5889d2d68`，新代码的提交、推送、云端构建及生产历史账目回填不在本次执行范围。所有本轮原始证据集中于 `.tmp/Platform_Removal_Followup/`。

| 项目 | 当前结果与边界 |
|---|---|
| 旧平台调度缓存 | 已完成。120 个旧字符串元数据键、30 个 bucket 成员已备份并精确清理；最后清理后 329 秒，全平台复核旧项为零、保留成员完整，正常调度版本已推进。首次匹配漏掉下划线平台名，发现后已更正完成判定并补清 32 键/8 成员。 |
| 保留功能线上补验 | 现用 OpenAI 的模型目录、Responses JSON/SSE、Chat JSON 通过；三笔独立回执、官方完整账目与 Ops 交付核对通过，合计 0.011936 USD。其他平台/Composite 缺少已启用生产配置，保留真实上游覆盖缺口。 |
| 紧凑额度界面及 pending 活性 | 本地实现与组合验收完成。原 UI、WindowStats、三次有效观测及小增量区间已落地；CLI 默认只读预览，按账号和 legacy-before 限定旧调用，应用要求全体相关旧实例退出确认及证据引用。owner 有界清理、迟到真实用量替换未知占位与并发去重最终 race 363 项及追加 27 项通过；此前核心四包 1419 项通过。旧混合图片的真实 incomplete 保留，生产旧 pending 尚未执行维护。 |
| 图片工具部分计价 | 本地实现与组合验收完成。缺缓存信息时 515 个图片输出 token 的客户/官方定向结果均为 0.01545 USD；真实 PG 定向 120/0/0，最终四包三轮 race 939/0/0，检查型断言收尾后另有 17/0/0。最终静态收尾与共同 full/lint/build 已通过，生产历史账目未回填。 |
| 集成缺口及索引计划 | 已完成本项验证：仓储全包 1867 通过、0 失败、0 跳过；原 29 个存储依赖跳过已逐项补验通过，统计与索引三轮复验通过。 |
| 验收文档 | 已完成。本报告、平台裁剪记录和现行功能说明同步最终本地结果、生产基线、剩余覆盖限制及维护边界。 |
| 在用模型价目表 | 本地实现与组合验收完成：后端定向 156 项、真实数据库 2 项、组件 12 项、浏览器 36 场景通过，计价主会话已核对源码及桌面/手机截图。与额度恢复合并后的前端全量 391 文件/3292 项通过，lint/typecheck/build 均通过。 |

生产容器 healthy、0 重启、停机宽限 45 秒，迁移 261—265 已应用。缓存备份、清理范围和线上入口结果详见 [平台裁剪验收记录](platform-removal/verification.md)。两笔既有线上大图的完整交付不等于图片工具用量完整：混合样本 `b074ad36-d503-4e7f-9eac-f7e34e712a0c` 的主模型金额为 0.04565 USD，工具部分为 `tool_usage_incomplete`；缺失原始字段证据，不能精确追溯具体失败标志或把工具金额 0 解释为免费。

图片工具修复证据在 `.tmp/OpenAI_Image_Tool_Billing/`：最初协议回归为 145 通过/66 跳过，随后真实 PG 定向为 120/0/0，最终 `Partial_Final_Race.jsonl` 原始事件为 939/0/0。此后检查型类型断言收尾的 `Evidence_Assertion_Targeted.jsonl` 为 17/0/0；主审逐项核对当前 13 文件与 `Source_State.json` 完全一致，清单 SHA-256 为 `eeff563aeb9d165210e703b61cc7837a4f0a73c8ea9c11915c80f60cab645de9`。早期交回正文的 `f14177…` 已由含静态检查收尾的清单取代，最终组合应以当前源码重新捕获清单。

历史重算保留冻结字段证据与价卡；仅能核实部分金额时显示 `partial_preview` 和 `known_cost_usd`，保持 incomplete，不进入 `eligible_cost_usd` 或导入队列，即使 `--apply` 也不写入此类统计。主审已回读该分支、原始测试事件和清单，独立核对结果为 `.tmp/Platform_Removal_Followup/Image_Handoff_Verified.json`。生产历史账目没有回填。

仓储组合失败根因及修正：

- 复用库导致前轮已提交账号进入后续全表断言；完整集成验证改在新建隔离库运行。空库组合仍暴露仪表盘测试的基线准备错误：先读未聚合基线，再聚合周额度测试的 3147 条既有用量，期望 3 条而得到 3150 条。现在两次快照前使用相同聚合窗口，数量断言保持；预期费用按 PostgreSQL DECIMAL 相同的十进制相加后转 float64，继续精确相等比较，避免 `751.0029999999999` 与 `751.003` 的表示差异。
- 索引计划测试只有两条数据时，优化器可以选择已有时间索引，禁用顺序扫描也不能保证指定索引。现补 4000 条同时间窗的其他型号记录并 ANALYZE，保持三个指定索引命中断言，使用正常优化器设置。业务过滤结果仍在补背景数据前独立断言。
- 并发查询测试的旧跳过来自 `6d01be0c3`，其 Lua 动态拼键实现随后已由 `54fe36325` 改为显式 Pipeline；当前测试命名空间能覆盖实际读取键。移除旧 Skip 后原并发数、等待数及负载百分比断言连续五次通过，未改业务实现。
- 完整仓储集成在新库最终通过 1867 项、无失败/跳过；原脏库中统计及索引测试三轮复验 138 项通过、无失败/跳过。命令、原始事件和汇总分别见 `Followup_Repository_Complete.*`、`Followup_Stats_Reused_Database.*`、`Followup_Concurrency_Restored.*`。计数包含父测试与子测试。

原 40 个跳过中的 29 个 PostgreSQL/Redis 依赖用例现已逐项匹配到 pass 事件，见 `Storage_Coverage.json`：审核模块完整 232 项、认证缓存及额度重置 12 项、Ops 清理 9 项均为零失败/跳过，Ops 仓储用例包含在上述仓储全包中。仍保留原 11 项外网/真实账号、历史占位或不适用组合的条件限制，不将其改记为通过。此补验只证明相关代码和夹具，不代替其他会话修改后的全量组合验收。

最终 Go 全量、lint、嵌入构建和 backend/dist 清单由计价主会话在三方稳定窗口统一执行。通过 `Unit_Storage_Environment.json` 注入六个本地存储变量，复用现有 `Implementation/Verify.py`，最终 unit 实际运行了此前缺环境的用例。审核测试使用独立 `followup_audit` 库，避免其 public 表清理影响其他测试。该连接配置作为本轮验收快照保留，临时数据库已在最终验收后关闭并回收，复跑需重建隔离环境。

第 3、7 项稳定交回的最终前端原始日志在 `.tmp/Restore_Quota_UI/Final_Frontend/`；主审已回读 391 文件/3292 项通过及四步检查 exit 0，当前 dist 对应这次合并构建。`Quota_Repository_CLI_Race_Summary.json` 为 363/0/0，`Quota_Late_Callback_Race_Summary.json` 为 27/0/0。维护 CLI 的隔离执行结果由计价会话报告为关闭 7 条、保留 2 条且其他账号不变；生产未运行维护命令。第 4 项也已确认停止源码编辑，计价主会话可执行唯一最终后端验收，并构建 `correct-openai-consumption`、`recover-openai-consumption` 两个受影响 CLI。

共同验收的 Go 全量作业为 `sh_229ad3055001JdOdoXfO6fq4hh`，注入六个隔离存储变量；首次静态检查/构建作业为 `sh_229ad4ead001lQkPoN6RC2Qjg6`。首轮 lint 退出 1，8 项 errcheck（legacy 恢复错误路径 Rows.Close、生命周期 WS 测试关闭/错误通道读取、价目表测试类型断言）和 1 项 staticcheck（历史部分用量校验布尔表达式等价简化），共 9 项。原始输出另保存在 `.tmp/Platform_Removal_Followup/Combined_Lint_First.log`，该轮构建因 lint 失败未启动。

源码静止期间完成的最终 unit 为 32370 通过、0 失败、11 跳过；主审独立解析原始 JSONL，确认原 29 个存储依赖用例全部出现 pass，剩余 11 个跳过逐名匹配原有条件。全量清单 `Backend_Final_State.json` 的 SHA-256 为 `68a7ebce343aad52512ecdeb3f37bf188391d7c84356b6ebb3254b2e8958590a`。

全量结束后，计价主会话仅对 `openai_consumption_legacy.go`、`openai_consumption_correction.go`、`openai_consumption_lifecycle_test.go`、`platform_pricing_models_test.go` 做静态检查收尾，相关仓储/service/两个 CLI 定向复验 119/0/0。收尾清单 `Backend_Closeout_State.json` 的 SHA-256 为 `f56f3b26664cf1580ec1f5cf3fdf83c6a92b5ba6fe58c3775139a3af649904b4`；主审实算两个清单哈希并对比，确认仅上述四文件变化、HEAD 及 184 个 dist 文件相同，当前 54 个后端路径和 dist 经 `Backend_State.mjs verify` 完全匹配收尾清单。原始事件与差异核对结果在 `.tmp/Platform_Removal_Followup/Combined_Coverage.json`。

第二轮 lint 在两个测试文件中报告 4 项：剩余两个单值类型断言，以及错误通道显式丢弃写法与 staticcheck S1005 冲突。计价主会话补齐检查型断言并记录终止通道返回结果，保留原套接字关闭、执行终止及超时断言。最终 `Static_Test_Closeout.jsonl` 原始事件为 36/0/0；最终 lint 作业 `sh_229bbf63a0015ILBHXXmOm9CGU` 为 `0 issues`，当前 dist 的嵌入服务端、统计校正 CLI、遗留调用维护 CLI 构建及两 CLI 帮助入口全部 exit 0。主审回读原始日志和 `Final_Checks_Summary.json` 确认通过。

最终 `Backend_Verified_State.json` 的 SHA-256 为 `7ce77d69888c7c144079968cd5d27bf242331f79f41cf2cf3637d18fd497482b`。主审实际运行 `Backend_State.mjs verify`，54 个后端路径、184 个 dist 文件与当前工作区完全一致；相比 `f56…` 清单仅 `openai_consumption_lifecycle_test.go`、`platform_pricing_models_test.go` 变化，产品代码及 dist 保持同一版本。`Combined_Coverage.json` 保存三轮原始事件计数、29 项覆盖映射、清单差异及最终六步检查结果。

本轮独立复核与环境收尾完成。审阅会话已用原启动脚本关闭 PostgreSQL 55447（PID 36976）和 Redis 56347（PID 29840），确认两个进程退出、两端口无监听；Redis 托管作业 `sh_22985f15e001YmQZ3c7F1EAj4K` 正常结束。`Image_Completion_PG` 临时数据目录已移入回收站，工具链、脚本、源码清单与必要验证证据保留。当前没有本会话测试或数据库后台任务。

七项中六项已完成本轮处理与本地交付；第 2 项已完成现用 OpenAI 线上补验，其他保留平台因停用或未配置而未做真实上游验证。验收时生产为 `5889d2d68`，新代码、迁移 266 和 legacy 维护未在生产执行；旧 pending 不会因升级自动清零。后续新版本上线后，先核实全部相关旧实例已退出，再按账号限定预览和处理旧调用；这与历史费用回填是不同操作。剩余 11 个条件性跳过继续如实保留。验收阶段没有提交、推送、云端构建、部署或生产历史账目修改；随后获准的提交、推送和镜像构建独立记录，生产操作仍以对应授权为准。

### 审阅基线记录

- 复现材料保存在同目录 [Code_Review_20261129_Evidence.zip](Code_Review_20261129_Evidence.zip)，共 25 个文件、36128 字节；逐文件回读与 ZIP 完整性检查通过，SHA-256 为 `f8143a7b605696ce969dedef0d96a157ed3e6455ce1afa5bd4d6b29f19abccbb`。使用说明见包内 Evidence.md。临时目录已移入回收站，子审和测试作业均已结束。
- 后端全量命令：在 backend 目录执行 `GOTOOLCHAIN=local GOMAXPROCS=4 ../.toolchains/go-1.27.4/go/bin/go.exe test -tags unit -p 4 ./... -timeout 15m`。服务包耗时 333.467 秒，退出码 1；唯一失败测试为 T2，其他测试包通过。随后该测试 `-count=30` 单独运行通过，不能据此将全量结果改记为通过。
- 计费复核：五个确定问题 B1—B5 均经主审重跑反例；分别覆盖真实 handler 停机链路、配额恢复判定、图片缓存解析、区间选档和停止后缓存更新。B2 的数据库并发保护缺口仍属源码证据，其他隔离条件见对应条目。
- 平台复核：主审重跑 `TestReviewPlatform*`，覆盖五种流终态、目录与限制、七平台复制/构造、别名探测及 Vertex 管理路由导入导出，全部复现。测试断言的是当前行为，其 PASS 不代表问题修好。迁移反例由平台子审在新建 PostgreSQL 15.14 执行；临时数据库已停止并清理。
- 官方当前文档：通过代理下载 `https://developers.openai.com/api/docs/pricing.md`，执行 `TestOfficialPricingDownloadedDocument` 通过；得到 56 模型、236 费率、9 适用说明。
- 现有运维交付与价目表相关回归通过，包括大图片、流/非流、上游终态、客户端写出失败、传输限制、首输出时序、缓存恢复和更新取消。
- 主审采用 Go overlay 注入隔离测试，未改原文件；错误队列关闭、测量质量标记、未知价目表头、模型独立上下文阈值四个反例均复现。反例测试以失败断言揭示当前缺陷，其失败不等于执行器故障。
- 前端代理执行 117 项已有相关测试，全部通过；另 8 项临时检查成功复现问题。验证使用真实 Vue 组件与 jsdom，控制 API 响应和时序，不代表真实浏览器整站验收。
- 本轮没有执行生产迁移、调用真实上游收费接口、修改生产数据或触发云端工作流。此前平台裁剪验收记录可供追溯，但不代替本轮新增反例的验证。
- 外部文档工具因配额不可用时，对 HTTP Shutdown 行为改用本地 Go 1.27.4 标准库源码核对；官方价格则直接下载原文验证。
