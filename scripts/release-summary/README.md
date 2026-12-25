# 发版内容 AI 自动总结推送

`deploy` 合并进 `main`（`main` 有新提交）时，自动把「上次已推送的 commit → 本次 commit」之间的提交交给大模型，生成中文发版总结并推送到企业微信群。

核心工具在 `scripts/release-summary/`（Go 1.22+，仅标准库，无第三方依赖）。三个平台入口调用同一份工具：

| 平台 | 入口文件 | 触发 |
| --- | --- | --- |
| GitHub | `.github/workflows/release-summary.yml` | push 到 `main`；或手动 Run workflow（可干跑） |
| GitLab | `.gitlab-ci.yml` 的 `release-summary` job | `main` 的 push pipeline；或 web 手动 pipeline |
| Gitea / 裸仓库 | `hooks/post-receive` | 推到 `main` 的 post-receive 钩子 |

## 它是什么，需要什么

- **不需要下载或安装**：它跑在 GitHub Actions（GitLab CI / 服务器钩子同理）的云端环境里，代码就在本仓库中；你只需要正常往 `main` 合并代码。
- **不是独立服务 / 接口**：没有要部署的服务器或域名。它只是一段自动化脚本 + workflow，对外只调用两个现成接口：

  ```
  main 有新提交 → GitHub Actions 运行 scripts/release-summary
                → 调模型网关生成中文总结
                → 调企业微信群机器人 webhook 发到群
  ```

- **要跑起来需要三样**：

  | 要配的东西 | 说明 |
  | --- | --- |
  | 仓库里的 `scripts/release-summary/` + `.github/workflows/release-summary.yml` | 代码和触发器（本仓库已就绪） |
  | `WECOM_WEBHOOK` | 企业微信群机器人 webhook，发到哪个群 |
  | 模型网关：`LLM_API_KEY`、`LLM_BASE_URL`、`LLM_MODEL`、`RELEASE_SUMMARY_PROVIDER=openai` | 让 AI 写总结（或改用 `ANTHROPIC_API_KEY`） |

- **用到别的仓库**：复制 `scripts/release-summary/` 和对应入口文件，在对方仓库的 Settings → Secrets and variables → Actions 填上面几项即可。同一个企业微信 webhook、同一个模型 Key 可以被多个仓库共用；GitLab / Gitea 分别用 `.gitlab-ci.yml` / `hooks/post-receive`。

## 触发规则（分支与谁提交）

同一个仓库可以有多条分支：`main` 是发布分支，`deploy` 是测试分支，`feature/xxx` 等是开发分支。**只有 `main` 有新提交才会触发总结**：

| 操作 | 是否触发 |
| --- | --- |
| 任何人把提交推到 `main`（直接 push、网页提交、合并 PR 到 `main`） | ✅ 触发，汇总「上次已推送 commit → 这次 `main`」之间的全部新提交（可包含多人多个提交） |
| `deploy` 合并进 `main`（正常发版流程） | ✅ 触发 |
| 推到 `deploy`、`feature/xxx` 等其他分支 | ❌ 不触发（测试 / 开发阶段不刷屏） |
| 提 PR / issue / 评论但没合并进 `main` | ❌ 不触发 |
| 打 tag、建 Release | ❌ 不触发 |
| 提交全是 `chore:` / `docs:` / `ci:` / `build:` / `style:` / `test:` 或 merge commit | ❌ 过滤后没有内容就不发 |
| 改仓库设置、wiki | ❌ 不触发 |

- 不区分是谁提交的：任何人的提交进了 `main` 都会触发。
- 消息发到 webhook 所在的企业微信群，群里所有人都能看到；想 @ 某人，把他的 userid 加到 `WECOM_MENTIONS`（消息末尾 `<@userid>`）。
- 接入大仓库时注意：每次运行 `fetch-depth: 0` 拉完整历史，仓库很大时 checkout 会慢一些（可调小 fetch-depth，但首次无记录时找旧 tag 可能受影响）；私有仓库会消耗 Actions 分钟数；频繁往 `main` 推会每次发一条（已串行、同一 commit 不重复），想少发就约定 `main` 只通过合并 `deploy` 更新。

## 目录结构

```
scripts/release-summary/
├── main.go / git.go / summary.go / render.go / wecom.go / pr.go / state.go / lock_*.go
├── go.mod                  # 仅标准库
├── release_summary_test.go # 离线测试（go test）
├── config.example.env      # 环境变量示例
├── examples/sample-output.md
├── README.md               # 本文档
└── 使用说明.md              # 给团队看的说明
.github/workflows/release-summary.yml
.gitlab-ci.yml
hooks/post-receive
```

## 本地试跑

```bash
# 编译（仓库根目录）
(cd scripts/release-summary && go build -o /tmp/release-summary .)

# 干跑：只打印消息，不推送、不写记录（没有模型 Key 时用规则分类）
/tmp/release-summary dry-run --from HEAD~10 --to HEAD

# 用真实模型生成（不推送）
ANTHROPIC_API_KEY=sk-ant-xxx /tmp/release-summary dry-run --from HEAD~10 --to HEAD

# 真正推送一次（会写状态文件）
WECOM_WEBHOOK='https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx' \
ANTHROPIC_API_KEY=sk-ant-xxx \
/tmp/release-summary run --from HEAD~10 --to HEAD

# 只看收集到的提交 / 噪音过滤结果（JSON，不调模型）
/tmp/release-summary collect --from HEAD~10 --to HEAD
```

不编译也可以：`(cd scripts/release-summary && go run . dry-run --repo ../.. --from HEAD~10 --to HEAD)`。
干跑时如果该 commit 已推送过会提示「已经推送过」，加 `--force` 可预览。

## 配置（Secrets / 环境变量）

| 变量 | 必填 | 说明 |
| --- | --- | --- |
| `WECOM_WEBHOOK` | 是（除干跑） | 企业微信群机器人 webhook（群设置 → 群机器人） |
| `WECOM_MENTIONS` | 否 | 要 @ 的成员 userid，逗号分隔（markdown 用 `<@userid>`） |
| `RELEASE_SUMMARY_PROVIDER` | 否 | `auto`（默认）/ `anthropic` / `openai` / `heuristic` |
| `ANTHROPIC_API_KEY` | Anthropic 时必填 | 模型名 `ANTHROPIC_MODEL`，默认 `claude-sonnet-5-6` |
| `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL` | OpenAI 兼容时必填 | 请求 `<LLM_BASE_URL>/chat/completions`（如网关 `https://gw.opentoken.io/v1`） |
| `GITLAB_TOKEN` | 否 | 读 MR 标题/描述（`read_api`） |
| `GITEA_URL` / `GITEA_REPO` / `GITEA_TOKEN` | 否 | 读 Gitea PR |

所有密钥只放 Secrets / 本地 env 文件，不写进代码。

其它可选变量：`RELEASE_SUMMARY_BRANCH`（默认 `main`）、`RELEASE_SUMMARY_TZ`（默认 `Asia/Shanghai`）、
`RELEASE_SUMMARY_MAX_BYTES`（默认 4000，硬上限 4096）、`RELEASE_SUMMARY_NOISE_PATTERNS`（换行分隔，`none` 关闭）、
`RELEASE_SUMMARY_DRY_RUN=1`、`RELEASE_SUMMARY_FORCE=1`、`RELEASE_SUMMARY_STATE_FILE`、`RELEASE_SUMMARY_RETRIES`（默认 3）。
完整参数见 `--help` 和 `config.example.env`。

## 平台接入

### GitHub Actions

1. 仓库里已有 `.github/workflows/release-summary.yml` 和 `scripts/release-summary/`。
2. Settings → Secrets and variables → Actions：
   - Secrets：`WECOM_WEBHOOK`、`LLM_API_KEY`（或 `ANTHROPIC_API_KEY`）
   - Variables：`LLM_BASE_URL`、`LLM_MODEL`、`RELEASE_SUMMARY_PROVIDER`（可选 `WECOM_MENTIONS`）
3. 测试：Actions → **Release Summary** → **Run workflow**（`dry_run` 勾着只打印，取消勾选真推送）。

### GitLab CI

1. `.gitlab-ci.yml` 放仓库根目录（已有则把 `release-summary` job 复制进去，`stage: .post`）。
2. Settings → CI/CD → Variables 配同一组变量（`WECOM_WEBHOOK`、`LLM_API_KEY` 设为 Masked）。
3. 测试：Run pipeline 选 `main`，加变量 `RELEASE_SUMMARY_DRY_RUN=1` 手动运行。
4. 默认 `image: golang:1.22`；shell runner 需 Go 1.22+。cache 依赖 runner，必要时把 `RELEASE_SUMMARY_STATE_FILE` 指到共享存储。

### Gitea / 裸仓库

1. 装钩子：
   - 裸仓库：`cp hooks/post-receive <repo>.git/hooks/post-receive && chmod +x <repo>.git/hooks/post-receive`
   - Gitea：放到 `gitea-repositories/<owner>/<repo>.git/hooks/post-receive.d/release-summary`
2. 在裸仓库根目录建 `release-summary.env`（`chmod 600`，模板见 `config.example.env`）。
3. 服务器需要 `git`、`tar`、Go 1.22+（或 `RELEASE_SUMMARY_BIN` 指定预编译二进制）。钩子从推送的 commit 取源码编译运行；状态 `release-summary-state.json`、日志 `release-summary.log` 都在裸仓库根目录。

## 行为说明

- **区间**：`last_pushed_commit..本次 commit`；无记录时依次用 `--from` → before → 最近 tag → 最近 20 个提交。
- **噪音过滤**：默认过滤 merge commit 和 `chore:` / `docs:` / `ci:` / `build:` / `style:` / `test:` 开头的提交；全被过滤时不推送。自定义用 `--noise-pattern` 或 `RELEASE_SUMMARY_NOISE_PATTERNS`。
- **去重**：状态文件记录上次成功推送的 commit，同一 commit 只推一次；推送成功才写状态，失败自动重试（默认 3 次）且不写状态，下次补发；文件锁 + 入口串行配置避免并发重复。
- **消息**：企业微信 markdown，固定结构：版本 / 时间 / 分支 / 区间 + ✨ 新功能 / ⚡ 优化 / 🐛 修复 / 📦 涉及模块；默认 ≤ 4000 字节（上限 4096），超长按行截断；`@` 用 `<@userid>` 追加在末尾。
- **模型失败**：自动降级为规则分类（按 `feat:` / `fix:` / `perf:` 前缀），`--no-fallback` 可改为直接报错。
- **版本号**：有 tag 用 tag，否则 `vYYYY.MM.DD-shortsha`。

## 测试

```bash
(cd scripts/release-summary && go test ./... -v)     # 离线测试，不需要密钥
(cd scripts/release-summary && go vet ./... && gofmt -l .)
bash -n hooks/post-receive
ruby -ryaml -e 'YAML.load_file(".github/workflows/release-summary.yml"); YAML.load_file(".gitlab-ci.yml")'
```

## 常见问题

- **没收到消息**：看日志 `[skip]`（已推送过 / 全是噪音提交）或 `[error]`。
- **手动 Run workflow 会绕过噪音过滤吗**：不会，过滤发生在总结之前，自动和手动触发都一样。
- **想重推一次**：加 `--force` / `RELEASE_SUMMARY_FORCE=1`。
- **想换模型**：改 `RELEASE_SUMMARY_PROVIDER` 和对应 Key / 模型名。
- **`@` 没生效**：`WECOM_MENTIONS` 填企业微信通讯录 userid（不是姓名/手机号）。
