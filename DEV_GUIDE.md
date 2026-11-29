# sub2api 项目开发指南

> 本文档记录项目环境配置、常见坑点和注意事项，供 Claude Code 和团队成员参考。

## 一、项目基本信息

| 项目 | 说明 |
|------|------|
| **上游仓库** | Wei-Shaw/sub2api |
| **Fork 仓库** | CarterLeeAlt/sub2api |
| **技术栈** | Go 后端 (Ent ORM + Gin) + Vue3 前端 (pnpm) |
| **数据库** | PostgreSQL 16 + Redis |
| **包管理** | 后端: go modules, 前端: **pnpm**（不是 npm） |

## 二、本地环境配置

### PostgreSQL 16 (Windows 服务)

| 配置项 | 值 |
|--------|-----|
| 端口 | 5432 |
| psql 路径 | `C:\Program Files\PostgreSQL\16\bin\psql.exe` |
| pg_hba.conf | `C:\Program Files\PostgreSQL\16\data\pg_hba.conf` |
| 数据库凭据 | user=`sub2api`, password=`sub2api`, dbname=`sub2api` |
| 超级用户 | user=`postgres`, password=`postgres` |

### Redis

| 配置项 | 值 |
|--------|-----|
| 端口 | 6379 |
| 密码 | 无 |

### 开发工具

golangci-lint 使用与 CI 一致的 **v2.15.0**，从官方发布包解压到仓库 `.toolchains/`；本地运行工作区副本。Windows x64 的版本检查入口如下：

```powershell
./.toolchains/golangci-lint-2.15.0/golangci-lint-2.15.0-windows-amd64/golangci-lint.exe version

# 前端工具链（需要 PowerShell 7、curl、tar；在仓库根目录运行）
pwsh -NoProfile -File tools/frontend.ps1 setup
```

## 三、CI/CD 流水线

### GitHub Actions Workflows

| Workflow | 触发条件 | 检查内容 |
|----------|----------|----------|
| **backend-ci.yml** | 手动 `workflow_dispatch` | 部署脚本、后端单元及集成测试、前端类型及关键测试、golangci-lint v2.15.0（含 gosec）、发布工具检查 |
| **security-scan.yml** | 手动 `workflow_dispatch` | govulncheck、pnpm audit 及已登记例外核对 |
| **custom-docker.yml** | 手动 `workflow_dispatch` | 自定义 OpenAI 回归及镜像构建推送 |
| **release.yml** | 手动 `workflow_dispatch`，指定 `tag` | 按选定源码构建发布；`dry_run` 只验证产物，`simple_release` 仅发布 x86_64 GHCR 镜像 |

CI、安全扫描、镜像构建和 Release 均须明确授权后手动触发；推送代码、创建 PR 或 tag 都不会自动启动。获准启动前，按项目 `AGENTS.md` 核对全部失败运行并修复，云端全部通过后再留存证据及清理已解决的失败记录。

### CI 要求

- Go 版本必须是 **1.27.4**：三个 workflow 都用 `go-version-file: backend/go.mod` 取版本，随后硬断言 `go version | grep -q 'go1.27.4'`。升级 Go 时要同时改 `backend/go.mod`、`backend-ci.yml`（两处）、`release.yml`、`security-scan.yml` 里的这句断言，**以及三个 Dockerfile 里的 Go 构建镜像**（`Dockerfile` / `deploy/Dockerfile` 的 `ARG GOLANG_IMAGE`、`backend/Dockerfile` 的 `FROM golang:`）。前者漏了 CI 会在版本校验步骤直接失败；**后者漏了 CI 不会报，而是等到有人用这些 Dockerfile 构建时才失败**（`go.mod requires go >= X (running Y; GOTOOLCHAIN=local)`）。
- 前端通过 `pwsh -NoProfile -File tools/frontend.ps1 install --frozen-lockfile` 安装，必须提交 `frontend/pnpm-lock.yaml`。
- 前端 Node.js **24.22.3**、pnpm **12.23.0** 由 `frontend/package.json` 锁定。本地、CI 和 Docker 使用同一个隔离执行器 `tools/frontend.mjs`。原生入口为 `tools/frontend.ps1`，Docker 从指定版本镜像复制 Node 到相同的仓库工具目录。pnpm 使用官方 `@pnpm/exe.<平台>-<架构>` 原生包，Linux 按 glibc/musl 选择对应发行包，并校验下载完整性。

### 前端强制隔离

- `setup` 校验下载文件后将 Node、pnpm 安装到 `.toolchains/`；其他命令要求工具已就绪，路径或版本不符直接退出。已有符合版本的工作区副本会复用。
- 执行器使用绝对路径启动工具，向子进程传递项目内的 pnpm store、缓存、状态和配置目录，并将项目内 Node、pnpm 入口置于 PATH 首位。外部目录、指向仓库外的目录链接、全局安装和位置覆盖参数在启动 pnpm 前拒绝。
- store 使用 `.cache/security-scan-fix/pnpm-store`，缓存使用 `.cache/security-scan-fix/pnpm-cache`，其他状态位于 `.cache/frontend/`；混合工具目录为 `.toolchains/pnpm-home/`。目录与依赖覆盖规则由 `pnpm-workspace.yaml` 和执行器的 `pnpm_config_*` 环境设置，不依赖用户全局配置。`.npmrc` 仅设置 npm 缓存。
- `package.json` 的安装及任务入口校验隔离环境。构建通过当前已校验 Node 直接运行 i18n 测试、类型检查与 Vite，避免再次从 PATH 查找包管理器。`pnpm-workspace.yaml` 的 `pmOnFail: error` 要求版本不符时直接报错；`dangerouslyAllowAllBuilds: true` 保持项目允许依赖构建脚本的既有策略。升级时同步检查锁文件的包完整性；Docker 镜像源参数使用 `PNPM_CONFIG_REGISTRY`。
- 回归入口：`pwsh -NoProfile -File tools/frontend.ps1 run test:toolchain`，验证污染 PATH、嵌套调用、外部缓存、目录链接、缺少工具、错误版本和生产构建。临时验证数据位于 `.tmp/frontend-isolation-*`。
- 这是仓库入口与受支持工具的执行约束，不是操作系统文件沙箱；任意另写的程序或主动绕开入口的外部命令仍受其自身权限约束。

### 本地测试命令

```bash
# 后端单元测试
cd backend && go test -tags=unit ./...

# 后端集成测试
cd backend && go test -tags=integration ./...

# 代码质量检查
cd backend && golangci-lint run ./...

# 前端依赖安装（仓库根目录）
pwsh -NoProfile -File tools/frontend.ps1 install --frozen-lockfile
```

## 四、常见坑点 & 解决方案

### 坑 1：pnpm-lock.yaml 必须同步提交

**问题**：`package.json` 新增依赖后，CI 的冻结锁文件安装失败。

**原因**：上游 CI 使用 pnpm，lock 文件不同步会报错。

**解决**：
```bash
pwsh -NoProfile -File tools/frontend.ps1 install  # 更新 pnpm-lock.yaml
git add frontend/pnpm-lock.yaml
git commit -m "chore: update pnpm-lock.yaml"
```

---

### 坑 2：npm 和 pnpm 的 node_modules 冲突

**问题**：之前用 npm 装过 `node_modules`，pnpm install 报 `EPERM` 错误。

**解决**：
```bash
# 先确认并移走冲突的 frontend/node_modules，再从仓库根目录重新安装。
pwsh -NoProfile -File tools/frontend.ps1 install --frozen-lockfile
```

---

### 坑 3：PowerShell 中 bcrypt hash 的 `$` 被转义

**问题**：bcrypt hash 格式如 `$2a$10$xxx...`，PowerShell 把 `$2a` 当变量解析，导致数据丢失。

**解决**：将 SQL 写入文件，用 `psql -f` 执行：
```bash
# 错误示范（PowerShell 会吃掉 $）
psql -c "INSERT INTO users ... VALUES ('$2a$10$...')"

# 正确做法
echo "INSERT INTO users ... VALUES ('\$2a\$10\$...')" > temp.sql
psql -U sub2api -h 127.0.0.1 -d sub2api -f temp.sql
```

---

### 坑 4：psql 不支持中文路径

**问题**：`psql -f "D:\中文路径\file.sql"` 报错找不到文件。

**解决**：复制到纯英文路径再执行：
```bash
cp "D:\中文路径\file.sql" "C:\temp.sql"
psql -f "C:\temp.sql"
```

---

### 坑 5：PostgreSQL 密码重置流程

**场景**：忘记 PostgreSQL 密码。

**步骤**：
1. 修改 `C:\Program Files\PostgreSQL\16\data\pg_hba.conf`
   ```
   # 将 scram-sha-256 改为 trust
   host    all    all    127.0.0.1/32    trust
   ```
2. 重启 PostgreSQL 服务
   ```powershell
   Restart-Service postgresql-x64-16
   ```
3. 无密码登录并重置
   ```bash
   psql -U postgres -h 127.0.0.1
   ALTER USER sub2api WITH PASSWORD 'sub2api';
   ALTER USER postgres WITH PASSWORD 'postgres';
   ```
4. 改回 `scram-sha-256` 并重启

---

### 坑 6：Go interface 新增方法后 test stub 必须补全

**问题**：给 interface 新增方法后，编译报错 `does not implement interface (missing method XXX)`。

**原因**：所有测试文件中实现该 interface 的 stub/mock 都必须补上新方法。

**解决**：
```bash
# 搜索所有实现该 interface 的 struct
cd backend
grep -r "type.*Stub.*struct" internal/
grep -r "type.*Mock.*struct" internal/

# 逐一补全新方法
```

---

### 坑 7：Windows 上 psql 连 localhost 的 IPv6 问题

**问题**：psql 连 `localhost` 先尝试 IPv6 (::1)，可能报错后再回退 IPv4。

**建议**：直接用 `127.0.0.1` 代替 `localhost`。

---

### 坑 8：Windows 没有 make 命令

**问题**：CI 里用 `make test-unit`，本地 Windows 没有 make。

**解决**：直接用 Makefile 里的原始命令：
```bash
# 代替 make test-unit
go test -tags=unit ./...

# 代替 make test-integration
go test -tags=integration ./...
```

---

### 坑 9：Ent Schema 修改后必须重新生成

**问题**：修改 `ent/schema/*.go` 后，代码不生效。

**解决**：
```bash
cd backend
go generate ./ent  # 重新生成 ent 代码（json.RawMessage 字段会生成为同类型的 jsontext.Value，属预期）
git add ent/       # 生成的文件也要提交
```

---

### 坑 10：前端测试看似正常，但后端调用失败（模型映射被批量误改）

**典型现象**：
- 前端按钮点测看起来正常；
- 实际通过 API/客户端调用时返回 `Service temporarily unavailable` 或提示无可用账号；
- 常见于 OpenAI 账号（例如 Codex 模型）在批量修改后突然不可用。

**根因**：
- OpenAI 账号编辑页默认不显式展示映射规则，容易让人误以为“没映射也没关系”；
- 但在**批量修改同时选中不同平台账号**（OpenAI + Antigravity/Gemini）时，模型白名单/映射可能被跨平台策略覆盖；
- 结果是 OpenAI 账号的关键模型映射丢失或被改坏，后端选不到可用账号。

**修复方案（按优先级）**：
1. **快速修复（推荐）**：在批量修改中补回正确的透传映射（例如 `gpt-5.3-codex -> gpt-5.3-codex-spark`）。
2. **彻底重建**：删除并重新添加全部相关账号（最稳但成本高）。

**关键经验**：
- 如果某模型已被软件内置默认映射覆盖，通常不需要额外再加透传；
- 但当上游模型更新快于本仓库默认映射时，**手动批量添加透传映射**是最简单、最低风险的临时兜底方案；
- 批量操作前尽量按平台分组，不要混选不同平台账号。

---

### 坑 11：PR 提交前检查清单

提交 PR 前务必本地验证：

- [ ] `go test -tags=unit ./...` 通过
- [ ] `go test -tags=integration ./...` 通过
- [ ] `golangci-lint run ./...` 无新增问题
- [ ] `pnpm-lock.yaml` 已同步（如果改了 package.json）
- [ ] 所有 test stub 补全新接口方法（如果改了 interface）
- [ ] Ent 生成的代码已提交（如果改了 schema）

## 五、常用命令速查

### 数据库操作

```bash
# 连接数据库
psql -U sub2api -h 127.0.0.1 -d sub2api

# 查看所有用户
psql -U postgres -h 127.0.0.1 -c "\du"

# 查看所有数据库
psql -U postgres -h 127.0.0.1 -c "\l"

# 执行 SQL 文件
psql -U sub2api -h 127.0.0.1 -d sub2api -f migration.sql
```

### Git 操作

```bash
# 同步上游
git fetch upstream
git checkout main
git merge upstream/main
git push origin main

# 创建功能分支
git checkout -b feature/xxx

# Rebase 到最新 main
git fetch upstream
git rebase upstream/main
```

### 前端操作

```bash
# 安装依赖（仓库根目录）
pwsh -NoProfile -File tools/frontend.ps1 setup
pwsh -NoProfile -File tools/frontend.ps1 install --frozen-lockfile

# 开发服务器
pwsh -NoProfile -File tools/frontend.ps1 run dev

# 构建
pwsh -NoProfile -File tools/frontend.ps1 run build
```

### 后端操作

```bash
# 运行服务器
cd backend
go run ./cmd/server/

# 生成 Ent 代码
go generate ./ent

# 运行测试
go test -tags=unit ./...
go test -tags=integration ./...

# Lint 检查
golangci-lint run ./...
```

## 六、项目结构速览

```
sub2api/
├── backend/
│   ├── cmd/server/          # 主程序入口
│   ├── ent/                 # Ent ORM 生成代码
│   │   └── schema/          # 数据库 Schema 定义
│   ├── internal/
│   │   ├── handler/         # HTTP 处理器
│   │   ├── service/         # 业务逻辑
│   │   ├── repository/      # 数据访问层
│   │   └── server/          # 服务器配置
│   ├── migrations/          # 数据库迁移脚本
│   └── config.yaml          # 配置文件
├── frontend/
│   ├── src/
│   │   ├── api/             # API 调用
│   │   ├── components/      # Vue 组件
│   │   ├── views/           # 页面视图
│   │   ├── types/           # TypeScript 类型
│   │   └── i18n/            # 国际化
│   ├── package.json         # 依赖配置
│   └── pnpm-lock.yaml       # pnpm 锁文件（必须提交）
└── .claude/
    └── CLAUDE.md            # 本文档
```

## 七、参考资源

- [上游仓库](https://github.com/Wei-Shaw/sub2api)
- [Ent 文档](https://entgo.io/docs/getting-started)
- [Vue3 文档](https://vuejs.org/)
- [pnpm 文档](https://pnpm.io/)
