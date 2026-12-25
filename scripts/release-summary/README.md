# 发版内容 AI 自动总结推送

当 `deploy` 合并进 `main` 时，自动把「上次发版 → 本次发版」之间的提交整理成中文发版总结，推送到企业微信群机器人，替代人工写发版说明。

一份核心逻辑（`scripts/release-summary/`，**Go 1.22+**，仅标准库、无第三方依赖），三个平台入口：

| 平台 | 入口文件 | 触发 |
| --- | --- | --- |
| GitHub | `.github/workflows/release-summary.yml` | push 到 `main`（或手动 workflow_dispatch 干跑） |
| GitLab | `.gitlab-ci.yml` 里的 `release-summary` job | `main` 的 push pipeline（或 web 手动 pipeline） |
| Gitea / 裸 Git 仓库 | `hooks/post-receive` | 推到 `main` 的 `post-receive` 钩子 |

三个入口只负责算出本次区间（`before → after`）并调用同一个核心脚本；「上次已推送的 commit」由状态文件记录，脚本据此计算真正的增量区间并去重。

## 目录结构

```
scripts/release-summary/
├── go.mod                  # Go 模块（仅标准库，无第三方依赖）
├── main.go                 # 入口：CLI 参数 / 环境变量 / 主流程
├── git.go                  # git 采集、区间计算、噪音过滤、改动统计
├── summary.go              # 提示词、大模型调用（Anthropic / OpenAI 兼容）、规则分类
├── render.go               # 消息渲染、4096 字节截断、版本 / 时间
├── wecom.go                # 企业微信 markdown 推送与重试
├── pr.go                   # GitHub / GitLab / Gitea PR/MR 信息
├── state.go, lock_*.go     # 状态文件与文件锁
├── release_summary_test.go # 全部离线可跑的测试（go test）
├── config.example.env      # 环境变量示例（复制为 .env 或 CI 变量，不要提交真实密钥）
├── examples/
│   └── sample-output.md    # 本地干跑示例输出
├── README.md               # 本文档：接入配置、Secrets、测试
└── 使用说明.md              # 给团队看的使用说明
.github/workflows/release-summary.yml   # GitHub Actions 入口
.gitlab-ci.yml                          # GitLab CI 入口
hooks/post-receive                      # Gitea / 裸仓库钩子
```

## 工作原理

```
入口（GitHub Actions / GitLab CI / post-receive）
  │  传入本次 commit（--to / RELEASE_SUMMARY_TO）和 before（--fallback-from）
  ▼
release-summary run（编译后的二进制）
  1. 读状态文件：last_pushed_commit = 上次「成功推送」的 commit
     - 本次 commit 已推送过 → 跳过（同一 commit 只推一次）
     - 否则区间 = last_pushed_commit..本次 commit
     - 没有记录时依次退化：--from → before → 最近 tag → 最近 20 个提交
  2. git log / git diff 收集：提交列表（作者、标题、正文）、文件统计、diff 摘要
     + 尽力通过平台 API 取 PR/MR 标题与描述（GitHub / GitLab / Gitea，没配 token 就用 merge commit 标题）
  3. 按可配置正则过滤噪音提交（默认：merge commit、chore:/docs:/ci:/build:/style:/test:）
  4. 调用大模型生成固定结构的 JSON（新功能 / 优化 / 修复 / 影响范围），
     失败时降级为规则分类（heuristic），不会因为模型抖动而漏发
  5. 渲染企业微信 markdown 消息：版本 / 时间 / 分支 + 四段结构，≤ 4096 字节（默认 4000），超长按行截断
  6. 加文件锁 → 再读一次状态去重 → POST webhook（失败重试，默认 3 次）→ 成功后原子写入状态文件
```

## 本地干跑（不需要任何密钥）

需要本机有 Go 1.22+。在仓库根目录先编译一次（产物放到任意位置，这里用 `/tmp/release-summary`）：

```bash
(cd scripts/release-summary && go build -o /tmp/release-summary .)
```

然后：

```bash
# 用示例 commit 区间干跑（没有模型 Key 时自动用规则分类）
/tmp/release-summary dry-run --from HEAD~10 --to HEAD

# 指定区间 / 分支 / 时区 / @ 人
/tmp/release-summary dry-run \
  --from v1.0.0 --to HEAD --branch main --mentions zhangsan,lisi

# 只看收集到的提交与噪音过滤结果（JSON，不调用模型）
/tmp/release-summary collect --from HEAD~10 --to HEAD

# 用真实模型生成（不推送），验证模型配置
ANTHROPIC_API_KEY=sk-ant-xxx /tmp/release-summary dry-run --from HEAD~10 --to HEAD

# 真正推送一次（会更新状态文件）
WECOM_WEBHOOK='https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx' \
ANTHROPIC_API_KEY=sk-ant-xxx \
/tmp/release-summary run --from HEAD~10 --to HEAD
```

不想先编译也可以直接 `go run`（注意 `--repo` 要指向仓库根目录）：

```bash
(cd scripts/release-summary && go run . dry-run --repo ../.. --from HEAD~10 --to HEAD)
```

`dry-run` 只把渲染后的消息打印到 stdout，不推送、不更新状态；日志打到 stderr。
干跑时如果该 commit 已经推送过，会直接提示「已经推送过」；加 `--force` 可以预览（干跑不会真的重推）。

## 核心工具 CLI 与环境变量

### 命令

| 命令 | 说明 |
| --- | --- |
| `run`（默认） | 正常执行：收集 → 总结 → 推送 → 更新状态 |
| `dry-run` | 同 `run --dry-run`：打印消息，不推送、不更新状态 |
| `collect` | 只输出收集到的上下文 JSON（提交、噪音数、文件统计），用于排查 |

### 常用参数

| 参数 | 环境变量 | 默认 | 说明 |
| --- | --- | --- | --- |
| `--repo` | `RELEASE_SUMMARY_REPO` | 当前目录 | Git 仓库路径（裸仓库也行） |
| `--from` | `RELEASE_SUMMARY_FROM` | 状态里的 `last_pushed_commit` | 区间起点，显式指定时覆盖状态；`EMPTY` 表示从第一个提交开始 |
| `--to` | `RELEASE_SUMMARY_TO` | `HEAD` | 区间终点 |
| `--fallback-from` | `RELEASE_SUMMARY_FALLBACK_FROM` | — | 没有状态记录时用的起点（入口传 `before` sha，全 0 会被忽略） |
| `--branch` | `RELEASE_SUMMARY_BRANCH` | `main` | 分支名，仅用于消息展示 |
| `--dry-run` | `RELEASE_SUMMARY_DRY_RUN=1` | 关 | 干跑 |
| `--force` | `RELEASE_SUMMARY_FORCE=1` | 关 | 忽略去重强制重推 |
| `--provider` | `RELEASE_SUMMARY_PROVIDER` | `auto` | `auto` / `anthropic` / `openai` / `heuristic` |
| `--model` | `RELEASE_SUMMARY_MODEL` | — | 模型名，优先于 `ANTHROPIC_MODEL` / `LLM_MODEL` |
| `--state-file` | `RELEASE_SUMMARY_STATE_FILE` | `<repo>/.release-summary-state.json` | 状态文件路径 |
| `--noise-pattern`（可重复） | `RELEASE_SUMMARY_NOISE_PATTERNS`（换行分隔；`none` 关闭） | 见下 | 噪音过滤正则，设置后**替换**默认列表 |
| `--no-noise-filter` | `RELEASE_SUMMARY_NO_NOISE_FILTER=1` | 关 | 关闭全部噪音过滤 |
| `--include-merges` | `RELEASE_SUMMARY_INCLUDE_MERGES=1` | 关 | 不把 merge commit 当噪音 |
| `--mentions` | `WECOM_MENTIONS` | 空 | 要 @ 的成员 userid，逗号分隔 |
| `--max-bytes` | `RELEASE_SUMMARY_MAX_BYTES` | `4000` | 消息字节上限（硬上限 4096，超过自动压到 4096） |
| `--version` | `RELEASE_SUMMARY_VERSION` | tag 或 `vYYYY.MM.DD-shortsha` | 版本号 |
| `--timezone` | `RELEASE_SUMMARY_TZ` | `Asia/Shanghai` | 消息里的时间时区 |
| `--retries` / `--retry-delay` | `RELEASE_SUMMARY_RETRIES` / `_RETRY_DELAY` | `3` / `1` 秒 | 推送失败重试次数与指数退避基数 |
| `--timeout` | `RELEASE_SUMMARY_PUSH_TIMEOUT` | `15` 秒 | 单次推送超时 |
| `--llm-timeout` | `RELEASE_SUMMARY_LLM_TIMEOUT` | `90` 秒 | 模型调用超时 |
| `--max-commits` | `RELEASE_SUMMARY_MAX_COMMITS` | `20` | 无状态、无 tag、无 before 时回溯的提交数 |
| `--diff-limit` | `RELEASE_SUMMARY_DIFF_LIMIT` | `8000` | 传给模型的 diff 字符上限 |
| `--output-file` | `RELEASE_SUMMARY_OUTPUT_FILE` | — | 把渲染后的消息额外写到文件 |
| `--no-fallback` | `RELEASE_SUMMARY_NO_FALLBACK=1` | 关 | 模型调用失败时直接报错，不降级为规则分类 |

### 模型相关环境变量

| 变量 | 说明 |
| --- | --- |
| `ANTHROPIC_API_KEY` | Anthropic API Key（`auto` 时优先使用） |
| `ANTHROPIC_MODEL` | Anthropic 模型名，默认 `claude-sonnet-5-6` |
| `ANTHROPIC_BASE_URL` | 自定义 Anthropic 兼容地址（默认 `https://api.anthropic.com`） |
| `RELEASE_SUMMARY_PROVIDER=openai` | 使用 OpenAI 兼容接口（`/chat/completions`） |
| `LLM_API_KEY`（或 `OPENAI_API_KEY`） | OpenAI 兼容接口的 Key |
| `LLM_BASE_URL`（或 `OPENAI_BASE_URL`） | 接口地址，默认 `https://api.openai.com/v1` |
| `LLM_MODEL`（或 `OPENAI_MODEL`） | 模型名（`openai` 模式下必填） |
| `RELEASE_SUMMARY_PROVIDER=heuristic` | 不调模型，纯规则分类（离线测试用） |

`auto` 的选择顺序：有 `ANTHROPIC_API_KEY` → anthropic；有 `LLM_API_KEY` / `OPENAI_API_KEY` → openai；
都没有时干跑用 heuristic，正式运行直接报错（退出码 2），不会静默发一条空消息。

### PR / MR 信息（可选，自动识别）

| 平台 | 需要的变量 | 说明 |
| --- | --- | --- |
| GitHub | `GITHUB_REPOSITORY`、`GITHUB_TOKEN`（workflow 自动注入，`permissions: pull-requests: read`） | 调 `/repos/{repo}/commits/{sha}/pulls` |
| GitLab | `CI_PROJECT_ID`、`GITLAB_TOKEN`（`read_api`）或 `CI_JOB_TOKEN` | 调 `/projects/{id}/repository/commits/{sha}/merge_requests` |
| Gitea | `GITEA_URL`、`GITEA_REPO=owner/repo`、`GITEA_TOKEN` | 调 `/api/v1/repos/{repo}/commits/{sha}/pull` |

拿不到 API 时退回解析 merge commit 标题（如 `Merge pull request #12 from ...`），拿不到也不影响推送。

### 噪音过滤

默认过滤规则（匹配 commit 标题，且默认过滤所有 merge commit）：

```
^Merge\b
^chore(\([^)]*\))?!?:
^docs(\([^)]*\))?!?:
^ci(\([^)]*\))?!?:
^build(\([^)]*\))?!?:
^style(\([^)]*\))?!?:
^test(\([^)]*\))?!?:
```

- 自定义：`--noise-pattern '^chore' --noise-pattern '^release\(deps\)'`，或 `RELEASE_SUMMARY_NOISE_PATTERNS`（换行分隔）。自定义后**替换**默认列表。
- 关闭：`--no-noise-filter` 或 `RELEASE_SUMMARY_NOISE_PATTERNS=none`。
- 保留 merge commit：`--include-merges`。
- 区间内全部是噪音提交时不推送，也不更新状态（下次有新提交时噪音仍会被过滤掉）。

### 去重与状态文件

状态文件（默认 `<repo>/.release-summary-state.json`，已加入 `.gitignore`）：

```json
{
  "last_pushed_commit": "9f3c2a1...",
  "last_pushed_at": "2026-12-25T14:30:00+08:00",
  "last_version": "v2026.12.25-9f3c2a1",
  "last_range": {"from": "a1b2c3d...", "to": "9f3c2a1...", "commits": 5},
  "history": [ ... 最近 50 次推送 ... ]
}
```

- 同一 commit（或已被上次推送覆盖的祖先 commit）再次触发 → 跳过，退出码 0。
- 状态只在**推送成功**后原子写入（临时文件 + rename）；推送失败（重试耗尽）不写状态，退出码 1，下次触发自动重试。
- 并发：脚本对 `<状态文件>.lock` 加 `flock` 排他锁，拿到锁后再读一次状态；后到的进程发现已推送会跳过。
  跨机器并发由入口的串行化配置保证：GitHub Actions `concurrency`、GitLab `resource_group`、Gitea 钩子在同一台机器上走 `flock`。
  如果多个入口指向不同机器，请让它们共用同一个状态文件（共享存储），或只启用其中一个入口。
- 状态文件在 CI 里的传递：GitHub Actions 用 `actions/cache`（成功才 save），GitLab 用 `cache`（job 成功才写回）。

### 企业微信消息

- 消息类型：`markdown`（企业微信群机器人 webhook），固定结构：版本 / 时间 / 分支 / 区间 + ✨ 新功能 / ⚡ 优化 / 🐛 修复 / 📦 涉及模块（影响范围）。
- 字节上限：企业微信 markdown 消息最长 4096 字节（UTF-8）。默认控制在 4000 字节以内，超长按行截断并追加 `> …（内容过长，已截断）`。
- @ 人：企业微信 markdown 消息不支持 `mentioned_list`，需要用 `<@userid>` 写在正文里。脚本会把 `WECOM_MENTIONS` / `--mentions` 里的 userid 以 `<@zhangsan> <@lisi>` 追加在消息末尾（截断后仍保留）。`userid` 在企业微信管理后台 → 通讯录 里查看（不是姓名，也不是手机号；markdown 不支持按手机号 @）。

## 平台接入

所有密钥都通过环境变量 / CI Secrets 传入，代码里不写任何密钥。三个入口需要的是同一组变量：

| 变量 | 是否必填 | 放哪里 |
| --- | --- | --- |
| `WECOM_WEBHOOK` | 必填（除干跑） | Secrets（Masked） |
| `ANTHROPIC_API_KEY` | 必填（默认模型） | Secrets（Masked） |
| `WECOM_MENTIONS` | 可选 | Variables / env 文件 |
| `ANTHROPIC_MODEL` | 可选，默认 `claude-sonnet-5-6` | Variables / env 文件 |
| `RELEASE_SUMMARY_PROVIDER` | 可选，默认 `auto` | Variables |
| `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL` | 可选（OpenAI 兼容接口） | Secrets / Variables |
| `GITLAB_TOKEN` | 可选（读取 MR） | Secrets（Masked） |
| `GITEA_URL` / `GITEA_REPO` / `GITEA_TOKEN` | 可选（读取 PR） | env 文件 |

`WECOM_WEBHOOK` 获取：企业微信群 → 群设置 → 群机器人 → 添加机器人 → 复制 Webhook 地址。由群管理员提供。

### GitHub Actions

1. 把 `.github/workflows/release-summary.yml` 和 `scripts/release-summary/` 提交到仓库。
2. 仓库 Settings → Secrets and variables → Actions：
   - Secrets 新建 `WECOM_WEBHOOK`、`ANTHROPIC_API_KEY`（可选 `LLM_API_KEY`）；
   - Variables 可选新建 `WECOM_MENTIONS`、`ANTHROPIC_MODEL`、`RELEASE_SUMMARY_PROVIDER`、`LLM_BASE_URL`、`LLM_MODEL`。
3. 触发：`deploy` 合并进 `main` 后自动运行。workflow 已配置 `concurrency` 串行执行，并用 `actions/cache` 传递状态文件。
4. 测试：Actions → **Release Summary** → **Run workflow**，`from` / `to` 留空、`dry_run` 保持勾选 → 看 job 日志里的消息预览（不会推送）。
   取消勾选 `dry_run` 可正式发一次。
5. 需要 `fetch-depth: 0`（已配置）才能拿到完整历史；`permissions` 已包含 `pull-requests: read` 用于读取 PR 标题/描述。

### GitLab CI

1. 把 `.gitlab-ci.yml` 放到仓库根目录；仓库已有 `.gitlab-ci.yml` 时，把里面的 `release-summary` job 整段复制进去（或单独存成文件后 `include: local`）。job 用 `stage: .post`，不依赖自定义 stages。
2. Settings → CI/CD → Variables 添加：
   - `WECOM_WEBHOOK`（Masked）、`ANTHROPIC_API_KEY`（Masked）；
   - 可选：`WECOM_MENTIONS`、`ANTHROPIC_MODEL`、`RELEASE_SUMMARY_PROVIDER`、`LLM_API_KEY`、`LLM_BASE_URL`、`LLM_MODEL`、`GITLAB_TOKEN`（Masked，`read_api`）。
3. 触发：`main` 的 push pipeline（`deploy` 合并进 `main` 的提交）自动运行。job 已配置 `resource_group: release-summary`（串行）与 `GIT_DEPTH: "0"`（完整历史）。
4. 测试：CI/CD → **Run pipeline** 选 `main` 分支，添加变量 `RELEASE_SUMMARY_DRY_RUN=1` 后手动运行 `release-summary` job；日志里可看到消息预览。
5. 默认 `image: golang:1.22`（docker 执行器，仅标准库无第三方依赖）；shell 执行器请删掉 `image` 行并确保 runner 上有 Go 1.22+。
6. GitLab 的 `cache` 依赖 runner 配置；如果 runner 不带共享缓存，请把 `RELEASE_SUMMARY_STATE_FILE` 指到共享存储，或固定使用同一台 runner。

### Gitea / 裸 Git 仓库（post-receive）

1. 安装钩子：
   - **裸仓库**：`cp hooks/post-receive /path/to/repo.git/hooks/post-receive && chmod +x /path/to/repo.git/hooks/post-receive`
   - **Gitea**：Gitea 把仓库放在 `gitea-repositories/<owner>/<repo>.git`，建议放到 `hooks/post-receive.d/release-summary`（Gitea 自己的钩子在 `post-receive.d/gitea`，互不影响）：
     ```bash
     cp hooks/post-receive /path/to/gitea-repositories/<owner>/<repo>.git/hooks/post-receive.d/release-summary
     chmod +x /path/to/gitea-repositories/<owner>/<repo>.git/hooks/post-receive.d/release-summary
     ```
2. 配置：在裸仓库根目录创建 `release-summary.env`（`chmod 600`，不要提交到仓库）：
   ```bash
   WECOM_WEBHOOK=https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxxx
   WECOM_MENTIONS=zhangsan,lisi
   ANTHROPIC_API_KEY=sk-ant-xxxx
   ANTHROPIC_MODEL=claude-sonnet-5-6
   RELEASE_SUMMARY_PROVIDER=anthropic
   # 可选：读取 Gitea PR 标题/描述
   # GITEA_URL=https://gitea.example.com
   # GITEA_REPO=owner/repo
   # GITEA_TOKEN=xxxx
   ```
   模板见 `scripts/release-summary/config.example.env`。
3. 钩子的工作方式：
   - 监听 `refs/heads/main`（可用 `RELEASE_SUMMARY_BRANCH` 改分支）；
   - 从本次推送的 commit 里取出 `scripts/release-summary` 的 Go 源码，编译后运行（源码随仓库走，服务器不用单独安装；也可以用 `RELEASE_SUMMARY_BIN` 指定预编译二进制，或 `RELEASE_SUMMARY_DIR` 指定源码目录）；
   - 状态文件 `release-summary-state.json`、日志 `release-summary.log` 都在裸仓库根目录；
   - 服务器需要 `git`、`tar` 和 Go 1.22+（仅标准库，无第三方依赖；服务器装不了 Go 时设置 `RELEASE_SUMMARY_BIN` 指向预编译二进制）；
   - 钩子失败不影响 push，日志会写明原因；状态未更新时下次推送自动重试。
4. 测试：往 `main` 推一个提交后查看 `<裸仓库>/release-summary.log`；或手动干跑：
   ```bash
   # 在本地克隆（有工作区）里编译，然后对裸仓库运行干跑；git 操作指向裸仓库
   (cd scripts/release-summary && go build -o /tmp/release-summary .)
   /tmp/release-summary dry-run --repo /path/to/repo.git --from HEAD~5 --to HEAD
   ```
   （`dry-run` 也可以在本地仓库直接跑，不需要钩子。）

## 复制到其他仓库

1. 复制 `scripts/release-summary/` 目录、`hooks/post-receive`，以及对应平台的入口文件（`.github/workflows/release-summary.yml` / `.gitlab-ci.yml`）。
2. 把 `.release-summary-state.json`、`.release-summary-state.json.lock` 加入目标仓库的 `.gitignore`。
3. 按上面的「平台接入」配置 Secrets / Variables / `release-summary.env`。
4. 先干跑验证：`(cd scripts/release-summary && go build -o /tmp/release-summary .) && /tmp/release-summary dry-run --from HEAD~5 --to HEAD`。
5. 只启用一个入口，或让多个入口共用同一个状态文件，避免跨机器重复推送。

## 测试

```bash
# 全部测试（离线，不需要任何密钥；会起本地 mock HTTP 服务）
(cd scripts/release-summary && go test ./... -v)

# 静态检查
(cd scripts/release-summary && go vet ./... && gofmt -l .)   # gofmt 应无输出

# 入口配置语法检查
ruby -ryaml -e 'YAML.load_file(".github/workflows/release-summary.yml"); YAML.load_file(".gitlab-ci.yml"); puts "yaml ok"'
bash -n hooks/post-receive && echo "hook syntax ok"

# 本地用仓库真实提交区间干跑
(cd scripts/release-summary && go build -o /tmp/release-summary .) && /tmp/release-summary dry-run --from HEAD~10 --to HEAD
```

测试覆盖：结构化中文输出、固定三段结构、噪音过滤（默认/自定义/关闭）、区间计算（显式 / 状态 / before / tag / 回溯窗口）、
同一 commit 去重、并发只推一次、失败重试与状态不落盘、4096 字节截断与 @ 人保留、企业微信 markdown 载荷、
Anthropic / OpenAI 兼容调用与失败降级、PR/MR 获取。

## 常见问题

- **没收到消息？** 看入口日志：`[skip]` 表示该 commit 已推送过或全是噪音提交；`[error]` 会写明缺哪个变量或接口返回。
- **想补发一次？** 本地或 CI 加 `--force` / `RELEASE_SUMMARY_FORCE=1`（会重新调用模型并重推）。
- **消息太长被截断？** 模型总结每条都限 60 字；也可以在提示词/噪音规则里收敛提交范围，或调小 `--max-bytes` 之外的展示项。截断时末尾会有 `> …（内容过长，已截断）`。
- **想换模型？** 设 `RELEASE_SUMMARY_PROVIDER=openai` + `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL`，或 `RELEASE_SUMMARY_PROVIDER=anthropic` + `ANTHROPIC_MODEL`。
- **想不调模型？** `RELEASE_SUMMARY_PROVIDER=heuristic`，按 `feat:` / `fix:` / `perf:` 等前缀做规则分类。
- **`@` 没生效？** 企业微信 markdown 只支持 `<@userid>`，且 userid 必须是企业通讯录里的账号（不是姓名/手机号），填在 `WECOM_MENTIONS` 里。
