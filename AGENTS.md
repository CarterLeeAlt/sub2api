# 上游合并

1. 合并上游前，以本地 `backend/internal/domain/platforms.go` 的平台清单确定范围；当前为 OpenAI、Claude（Anthropic）、Antigravity、Grok、智谱 GLM、DeepSeek，另支持 Composite 组合分组。平台范围仅随用户明确要求调整，不随上游清单自动扩展。
2. 只合入已有平台的相关变更及其依赖的共用代码、基础设施和安全修复，相关测试、配置、数据库迁移与文档同步适配。按实际调用和依赖判断相关性，不只按文件名或模型名筛选；已有平台使用的 Gemini 协议、Antigravity 的 Gemini 模型、Claude Vertex 认证等仍属范围内。
3. 未纳入或已裁剪平台的专属实现、入口、配置、存储结构、测试与文档不合入，也不得在冲突处理或自动合并中恢复；新增或恢复平台须由用户明确要求。
4. 上游提交或文件混有范围内外变更时，拆分保留相关部分。合并后复核平台清单、前后端入口、依赖和迁移，确认范围外平台未被引入，并验证已有平台及共用功能。

# 云端构建

1. CI、安全扫描、镜像构建和 Release 仅手动触发，须有用户明确授权；推送不代表授权云端构建。
2. 纯文档、注释或项目指令修改只做本地检查，不重跑完整测试或云端构建。
3. 启动获准的云端构建前，完整分页查询本仓库所有分支、所有工作流的失败运行（`failure`、`timed_out`、`startup_failure`），阅读日志、修复根因并通过对应本地检查，再提交、推送并手动启动工作流。
4. 等待相关云端工作流全部通过；出现失败则继续修复和验证。
5. 云端全部通过后，将失败日志、运行 ID、修复提交及验证结果留存在项目日志目录，逐个复核后删除本仓库已结束的失败运行，再完整分页确认清理结果。未解决的失败、成功记录、取消记录、运行中的任务及工作流定义均保留。

# OpenAI 上游交互

1. 涉及 OpenAI 平台与上游交互的业务逻辑（请求头、`User-Agent`/`originator`/`version`、Beta 标记、请求体规范化、认证与 Token 刷新、`/wham/*` 额度与重置卡查询、WebSocket 握手与多轮帧、TLS 与连接池隔离等），一律以官方 `openai/codex`（`codex-rs`）客户端实现作为权威参考；改动前先核对官方源码或协议行为，禁止东拼西凑或凭猜测混用过期版本、废弃 Beta 头与浏览器伪装头。
2. 出站协议规范化面向协议本身、保持客户端无关，不与特定下游客户端绑定；同一账号在 HTTP、WebSocket、额度查询与认证刷新各链路上的出站身份、会话/缓存键格式及账号连接隔离必须首尾自洽。
3. 确因业务需要而偏离官方客户端默认行为的策略（如多用户高并发、活跃账号高频刷新、重置卡缓存复用、新账号默认关闭数据训练等），须有明确业务依据并尽量缩小偏离面；涉及上游风控或协议兼容性的关键传输改动，须先实测验证后再落地。

# 工作区清理

用户要求清理本项目时，默认按“只保留纯净 Git 源码（及受保护本地配置/留存日志）”执行：先确保需要提交的改动已提交，按以下步骤安全清理（遵循全局删除规范，全部移入回收站，不得改动任何 Git 追踪文件）：

1. **先检查 `git worktree` 与目录联接（Junction/Symlink）**：若 `.tmp/` 等目录中挂载了已清理分支的 `git worktree`，先核对工作区无未保存改动并回收工作树目录后执行 `git worktree prune`；若存在指向仓库外的 Junction（如测试夹具 `.tmp/frontend-isolation-*/external-link`），必须先单独移走链接本身，严禁沿链接递归遍历或删除目标盘。
2. **默认清理范围**：
   - 临时目录与工作区工具链/缓存：`.tmp/`、`.cache/`、`.toolchains/`、`.gocache/`、`backend/.gocache/`、`.vite/`
   - 依赖与构建产物：`node_modules/`、`frontend/node_modules/`、`frontend/dist/`、`frontend/coverage/`、`frontend/tsconfig*.tsbuildinfo`、`frontend/vite.config.{js,d.ts}`、`backend/internal/web/dist/`（若存在受追踪的 `.keep` 则保留）、`backend/bin/`、`dist/`、`build/`、`release/`、`output/`
3. **必须保留（绝不纳入清理）**：
   - 本地敏感配置与环境文件：`.env`、`.env.*`（`.env.example` 为追踪文件）、`backend/config.yaml`、`deploy/config.yaml`、`deploy/docker-compose.override.yml`、`backend/data/`
   - 未提交的用户工作文件与按“云端构建”规范留存的 CI 诊断日志及文档（如 `logs/` 下留存记录），除非用户明确要求清理。

清理后核对工作区无多余工具链、缓存与临时目录残留；默认不触碰仓库外路径。后续恢复本地开发时再重新准备 `.toolchains/` 与依赖。
