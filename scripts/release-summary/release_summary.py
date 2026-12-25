#!/usr/bin/env python3
"""发版内容 AI 自动总结推送 —— 核心脚本（仅依赖 Python 3 标准库 + git）。

三个入口（GitHub Actions / GitLab CI / Gitea post-receive 钩子）只负责把
「本次提交区间」和运行环境传进来，所有逻辑都在这里：

  1. 根据状态文件里「上次已推送的 commit」与本次 commit 计算增量区间
  2. 收集提交列表、改动文件统计、diff 摘要、PR/MR 信息
  3. 过滤噪音提交（chore: / docs: / merge commit 等，可配置）
  4. 调用大模型生成固定结构的中文发版总结（也可用 heuristic 规则分类）
  5. 渲染企业微信群机器人 markdown 消息（≤ 4096 字节，超长截断，支持 @ 人）
  6. 加锁去重：同一 commit 只推送一次；推送成功后才更新状态，失败重试

用法示例：
    python3 release_summary.py run                 # 正式运行（读环境变量）
    python3 release_summary.py dry-run --from v1.0.0 --to HEAD
    python3 release_summary.py collect --from HEAD~5 --to HEAD

环境变量见 --help 或 README.md。
"""

from __future__ import annotations

import argparse
import datetime as _dt
import json
import os
import re
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Any, Dict, Iterable, List, Optional, Sequence, Tuple

try:  # POSIX 文件锁；Windows 上退化为不加锁
    import fcntl
except ImportError:  # pragma: no cover
    fcntl = None  # type: ignore[assignment]


EMPTY_TREE = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
ZERO_RE = re.compile(r"^0+$")
WECOM_HARD_LIMIT = 4096
DEFAULT_MAX_BYTES = 4000
DEFAULT_ANTHROPIC_MODEL = "claude-sonnet-5-6"
DEFAULT_PROVIDER = "auto"

# 默认过滤的噪音提交（正则匹配 commit 标题；merge commit 另行按父提交数判断）
DEFAULT_NOISE_PATTERNS = [
    r"^Merge\b",
    r"^chore(\([^)]*\))?!?:",
    r"^docs(\([^)]*\))?!?:",
    r"^ci(\([^)]*\))?!?:",
    r"^build(\([^)]*\))?!?:",
    r"^style(\([^)]*\))?!?:",
    r"^test(\([^)]*\))?!?:",
]

CONVENTIONAL_RE = re.compile(
    r"^(?P<type>[A-Za-z]+)(?:\((?P<scope>[^)]*)\))?(?P<breaking>!)?:\s*(?P<desc>.+)$"
)

SYSTEM_PROMPT = """你是一名资深的研发发版经理，擅长把技术提交记录整理成面向业务和研发团队的发版说明。
你只输出一个 JSON 对象，不要输出 markdown 代码块、注释或任何多余解释。"""

USER_PROMPT_TEMPLATE = """请根据下面的 Git 提交记录、改动文件、diff 摘要和 PR/MR 信息，生成一份中文发版总结。

输出要求：
1. 只输出 JSON，结构固定为：
{{
  "summary": "一句话概括本次发版（可选，没有就给空字符串）",
  "features": ["新功能点"],
  "improvements": ["优化点"],
  "fixes": ["修复的问题"],
  "scope": ["涉及的模块 / 影响范围"]
}}
2. 按功能点合并同类提交，不要逐条照抄 commit 标题；每条尽量说明「做了什么、影响谁」，面向用户/业务描述。
3. 没有内容的分类给空数组 []，不要编造输入中没有的功能；不确定归类的放到 improvements。
4. scope 写清楚模块路径或功能模块以及影响范围（例如：search-chat/widget：搜索计费逻辑）。
5. 每条不超过 60 个字，中文输出。

======== 发版信息 ========
{meta}

======== 提交列表（已过滤噪音提交）========
{commits}

======== 改动统计 ========
{stat}

======== 改动文件 ========
{files}

======== diff 摘要（已截断）========
{diff}

======== PR / MR 信息 ========
{prs}
"""


class ConfigError(RuntimeError):
    """配置 / 参数错误（退出码 2）。"""


class PushError(RuntimeError):
    """企业微信推送失败。"""


class LLMError(RuntimeError):
    """大模型调用失败或返回无法解析。"""


class GitError(RuntimeError):
    """git 命令失败。"""


# --------------------------------------------------------------------------- #
# 基础工具
# --------------------------------------------------------------------------- #


def log(msg: str) -> None:
    print(msg, file=sys.stderr)


def env(name: str) -> Optional[str]:
    value = os.environ.get(name)
    if value is None:
        return None
    value = value.strip()
    return value or None


def env_bool(name: str, default: bool = False) -> bool:
    value = env(name)
    if value is None:
        return default
    return value.lower() in ("1", "true", "yes", "y", "on")


def env_int(name: str, default: Optional[int] = None) -> Optional[int]:
    value = env(name)
    if value is None:
        return default
    try:
        return int(value)
    except ValueError:
        raise ConfigError(f"环境变量 {name} 必须是整数，当前值：{value!r}")


def env_float(name: str, default: Optional[float] = None) -> Optional[float]:
    value = env(name)
    if value is None:
        return default
    try:
        return float(value)
    except ValueError:
        raise ConfigError(f"环境变量 {name} 必须是数字，当前值：{value!r}")


def short(sha: Optional[str]) -> str:
    if not sha:
        return "?"
    if sha == EMPTY_TREE:
        return "初始"
    return sha[:7]


def is_zero_sha(value: Optional[str]) -> bool:
    return bool(value) and bool(ZERO_RE.match(value))


def mask_webhook(webhook: str) -> str:
    """日志里隐藏 webhook 的 key。"""
    return re.sub(r"(key=)[^&\s]+", r"\1***", webhook)


def _clean_git_env() -> Dict[str, str]:
    """去掉会把 git 子进程指向别的仓库的环境变量，统一用 -C 指定仓库。"""
    env_copy = dict(os.environ)
    for name in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_PREFIX",
        "GIT_OBJECT_DIRECTORY",
        "GIT_ALTERNATE_OBJECT_DIRECTORIES",
        "GIT_COMMON_DIR",
    ):
        env_copy.pop(name, None)
    return env_copy


def git(repo: str, *args: str, check: bool = True) -> str:
    # core.quotepath=false：中文/非 ASCII 路径原样输出，不转义加引号
    cmd = ["git", "-C", repo, "-c", "core.quotepath=false", *args]
    proc = subprocess.run(
        cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_clean_git_env(),
    )
    out = proc.stdout.decode("utf-8", "replace")
    err = proc.stderr.decode("utf-8", "replace").strip()
    if check and proc.returncode != 0:
        raise GitError(f"git {' '.join(args)} 失败：{err}")
    return out if proc.returncode == 0 else ""


def ensure_git_repo(repo: str) -> None:
    if not os.path.isdir(repo):
        raise ConfigError(f"仓库目录不存在：{repo}")
    proc = subprocess.run(
        ["git", "-C", repo, "rev-parse", "--git-dir"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_clean_git_env(),
    )
    if proc.returncode != 0:
        raise ConfigError(
            f"{repo} 不是有效的 Git 仓库：{proc.stderr.decode('utf-8', 'replace').strip()}"
        )


def resolve_commit(repo: str, ref: str) -> Optional[str]:
    if not ref:
        return None
    if ref.upper() in ("EMPTY", "EMPTY_TREE"):
        return EMPTY_TREE
    out = git(repo, "rev-parse", "--verify", "--quiet", f"{ref}^{{commit}}", check=False)
    out = out.strip()
    return out or None


def is_ancestor(repo: str, ancestor: str, descendant: str) -> bool:
    if ancestor == EMPTY_TREE:
        return True
    proc = subprocess.run(
        ["git", "-C", repo, "merge-base", "--is-ancestor", ancestor, descendant],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_clean_git_env(),
    )
    return proc.returncode == 0


# --------------------------------------------------------------------------- #
# 配置
# --------------------------------------------------------------------------- #


@dataclass
class Config:
    command: str = "run"
    repo: str = "."
    from_ref: Optional[str] = None
    to_ref: str = "HEAD"
    branch: str = "main"
    fallback_from: Optional[str] = None
    dry_run: bool = False
    force: bool = False
    provider: str = DEFAULT_PROVIDER
    model: Optional[str] = None
    state_file: str = ".release-summary-state.json"
    noise_patterns: Optional[List[str]] = None
    no_noise_filter: bool = False
    include_merges: bool = False
    max_bytes: int = DEFAULT_MAX_BYTES
    mentions: List[str] = field(default_factory=list)
    version: Optional[str] = None
    timezone: str = "Asia/Shanghai"
    retries: int = 3
    retry_delay: float = 1.0
    push_timeout: float = 15.0
    llm_timeout: float = 90.0
    max_commits: int = 20
    diff_limit: int = 8000
    output_file: Optional[str] = None
    no_fallback: bool = False
    max_tokens: int = 1600
    pr_timeout: float = 10.0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="release_summary.py",
        description="发版内容 AI 自动总结推送核心脚本（GitHub / GitLab / Gitea 共用）",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "环境变量：\n"
            "  WECOM_WEBHOOK                 企业微信群机器人 webhook（必填，除干跑外）\n"
            "  WECOM_MENTIONS                要 @ 的成员 userid，逗号分隔（markdown 用 <@userid>）\n"
            "  ANTHROPIC_API_KEY             Anthropic API Key（默认模型提供方）\n"
            "  ANTHROPIC_MODEL               模型名，默认 claude-sonnet-5-6\n"
            "  ANTHROPIC_BASE_URL            Anthropic API 地址（可选，默认官方地址）\n"
            "  LLM_API_KEY / OPENAI_API_KEY  OpenAI 兼容接口的 Key（LLM_PROVIDER=openai）\n"
            "  LLM_BASE_URL / LLM_MODEL      OpenAI 兼容接口的地址与模型名\n"
            "  RELEASE_SUMMARY_PROVIDER      auto | anthropic | openai | heuristic\n"
            "  RELEASE_SUMMARY_FROM / _TO    区间起止（也可用 --from / --to）\n"
            "  RELEASE_SUMMARY_FALLBACK_FROM 没有上次推送记录时使用的起点（入口传 before sha）\n"
            "  RELEASE_SUMMARY_BRANCH        分支名，默认 main（仅用于消息展示）\n"
            "  RELEASE_SUMMARY_STATE_FILE    状态文件路径，默认 ./.release-summary-state.json\n"
            "  RELEASE_SUMMARY_NOISE_PATTERNS 噪音过滤正则，换行分隔；设为 none 关闭\n"
            "  RELEASE_SUMMARY_DRY_RUN=1     干跑：只打印消息，不推送、不更新记录\n"
            "  RELEASE_SUMMARY_MAX_BYTES     消息字节上限，默认 4000（企业微信硬上限 4096）\n"
            "  RELEASE_SUMMARY_TZ            时区，默认 Asia/Shanghai\n"
            "  RELEASE_SUMMARY_RETRIES       推送重试次数，默认 3\n"
            "  GITHUB_REPOSITORY / GITHUB_TOKEN  GitHub PR 信息（可选，自动读取）\n"
            "  CI_PROJECT_ID / GITLAB_TOKEN      GitLab MR 信息（可选，自动读取）\n"
            "  GITEA_URL / GITEA_REPO / GITEA_TOKEN  Gitea PR 信息（可选）\n"
        ),
    )
    parser.add_argument(
        "command",
        nargs="?",
        choices=["run", "dry-run", "collect"],
        default="run",
        help="run=正常运行（默认）；dry-run=干跑；collect=只输出收集到的上下文 JSON",
    )
    parser.add_argument("--repo", help="Git 仓库路径，默认当前目录")
    parser.add_argument("--from", dest="from_ref", help="区间起点（commit / tag），不填则用上次已推送的 commit")
    parser.add_argument("--to", dest="to_ref", help="区间终点，默认 HEAD")
    parser.add_argument("--branch", help="分支名（消息展示用），默认 main")
    parser.add_argument("--fallback-from", help="没有状态记录时的起点（如入口传入的 before sha）")
    parser.add_argument("--dry-run", action="store_true", help="干跑：打印消息，不推送、不更新记录")
    parser.add_argument("--force", action="store_true", help="忽略去重强制重推（干跑时用于预览已推送的提交）")
    parser.add_argument("--provider", choices=["auto", "anthropic", "openai", "heuristic"], help="模型提供方")
    parser.add_argument("--model", help="模型名")
    parser.add_argument("--state-file", help="状态文件路径")
    parser.add_argument("--noise-pattern", action="append", dest="noise_patterns", help="噪音过滤正则（可重复）")
    parser.add_argument("--no-noise-filter", action="store_true", help="关闭噪音过滤")
    parser.add_argument("--include-merges", action="store_true", help="不把 merge commit 当噪音")
    parser.add_argument("--max-bytes", type=int, help="消息字节上限，默认 4000，最大 4096")
    parser.add_argument("--mentions", action="append", help="@ 的 userid，逗号分隔，可重复")
    parser.add_argument("--version", dest="version_override", help="版本号，默认取 tag 或 v日期-shortsha")
    parser.add_argument("--timezone", help="时区，默认 Asia/Shanghai")
    parser.add_argument("--retries", type=int, help="推送重试次数，默认 3")
    parser.add_argument("--retry-delay", type=float, help="重试基础间隔秒数，默认 1")
    parser.add_argument("--timeout", type=float, dest="push_timeout", help="单次推送超时秒数，默认 15")
    parser.add_argument("--llm-timeout", type=float, help="模型调用超时秒数，默认 90")
    parser.add_argument("--max-commits", type=int, help="无记录、无 tag 时回溯的提交数，默认 20")
    parser.add_argument("--diff-limit", type=int, help="传给模型的 diff 字符上限，默认 8000")
    parser.add_argument("--output-file", help="把渲染后的消息额外写入该文件")
    parser.add_argument("--no-fallback", action="store_true", help="模型调用失败时直接报错，不降级为规则分类")
    return parser


def _split_list(value: Optional[str]) -> List[str]:
    if not value:
        return []
    parts = re.split(r"[,，\n]", value)
    return [p.strip() for p in parts if p.strip()]


def load_config(argv: Optional[Sequence[str]] = None) -> Config:
    parser = build_parser()
    args = parser.parse_args(argv)
    cfg = Config()
    cfg.command = args.command

    cfg.repo = os.path.abspath(args.repo or env("RELEASE_SUMMARY_REPO") or ".")
    cfg.from_ref = args.from_ref or env("RELEASE_SUMMARY_FROM")
    cfg.to_ref = args.to_ref or env("RELEASE_SUMMARY_TO") or "HEAD"
    cfg.branch = args.branch or env("RELEASE_SUMMARY_BRANCH") or "main"
    cfg.fallback_from = args.fallback_from or env("RELEASE_SUMMARY_FALLBACK_FROM")
    cfg.dry_run = bool(args.dry_run) or cfg.command == "dry-run" or env_bool("RELEASE_SUMMARY_DRY_RUN")
    cfg.force = bool(args.force) or env_bool("RELEASE_SUMMARY_FORCE")
    cfg.provider = args.provider or env("RELEASE_SUMMARY_PROVIDER") or DEFAULT_PROVIDER
    cfg.model = args.model or env("RELEASE_SUMMARY_MODEL")
    state_arg = args.state_file or env("RELEASE_SUMMARY_STATE_FILE")
    cfg.state_file = (
        os.path.abspath(state_arg) if state_arg else os.path.join(cfg.repo, ".release-summary-state.json")
    )
    cfg.no_noise_filter = bool(args.no_noise_filter) or env_bool("RELEASE_SUMMARY_NO_NOISE_FILTER")

    patterns: Optional[List[str]] = None
    if args.noise_patterns:
        patterns = list(args.noise_patterns)
    else:
        raw = env("RELEASE_SUMMARY_NOISE_PATTERNS")
        if raw is not None:
            if raw.lower() in ("none", "off", "false", "0"):
                cfg.no_noise_filter = True
            else:
                patterns = [p.strip() for p in raw.splitlines() if p.strip()]
    cfg.noise_patterns = patterns if patterns else list(DEFAULT_NOISE_PATTERNS)

    cfg.include_merges = bool(args.include_merges) or env_bool("RELEASE_SUMMARY_INCLUDE_MERGES")

    max_bytes = args.max_bytes if args.max_bytes is not None else env_int("RELEASE_SUMMARY_MAX_BYTES", DEFAULT_MAX_BYTES)
    if max_bytes is None or max_bytes <= 0:
        raise ConfigError("--max-bytes 必须为正整数")
    if max_bytes > WECOM_HARD_LIMIT:
        log(f"[warn] --max-bytes={max_bytes} 超过企业微信 4096 字节上限，已调整为 {WECOM_HARD_LIMIT}")
        max_bytes = WECOM_HARD_LIMIT
    cfg.max_bytes = int(max_bytes)

    mentions: List[str] = []
    for item in args.mentions or []:
        mentions.extend(_split_list(item))
    mentions.extend(_split_list(env("WECOM_MENTIONS")))
    # 去重保序
    seen = set()
    cfg.mentions = [m for m in mentions if not (m in seen or seen.add(m))]

    if env("WECOM_MENTION_MOBILES"):
        log("[warn] 企业微信 markdown 消息不支持按手机号 @（mentioned_mobile_list 仅 text 类型有效），已忽略 WECOM_MENTION_MOBILES。")

    cfg.version = args.version_override or env("RELEASE_SUMMARY_VERSION")
    cfg.timezone = args.timezone or env("RELEASE_SUMMARY_TZ") or "Asia/Shanghai"
    cfg.retries = args.retries if args.retries is not None else int(env_int("RELEASE_SUMMARY_RETRIES", 3) or 3)
    if cfg.retries < 1:
        raise ConfigError("--retries 必须 >= 1")
    cfg.retry_delay = (
        args.retry_delay
        if args.retry_delay is not None
        else float(env_float("RELEASE_SUMMARY_RETRY_DELAY", 1.0) or 0.0)
    )
    cfg.push_timeout = args.push_timeout if args.push_timeout is not None else float(env_float("RELEASE_SUMMARY_PUSH_TIMEOUT", 15.0) or 15.0)
    cfg.llm_timeout = args.llm_timeout if args.llm_timeout is not None else float(env_float("RELEASE_SUMMARY_LLM_TIMEOUT", 90.0) or 90.0)
    cfg.max_commits = args.max_commits if args.max_commits is not None else int(env_int("RELEASE_SUMMARY_MAX_COMMITS", 20) or 20)
    if cfg.max_commits < 1:
        raise ConfigError("--max-commits 必须 >= 1")
    cfg.diff_limit = args.diff_limit if args.diff_limit is not None else int(env_int("RELEASE_SUMMARY_DIFF_LIMIT", 8000) or 8000)
    cfg.output_file = args.output_file or env("RELEASE_SUMMARY_OUTPUT_FILE")
    cfg.no_fallback = bool(args.no_fallback) or env_bool("RELEASE_SUMMARY_NO_FALLBACK")
    cfg.pr_timeout = float(env_float("RELEASE_SUMMARY_PR_TIMEOUT", 10.0) or 10.0)
    return cfg


# --------------------------------------------------------------------------- #
# 状态文件与锁
# --------------------------------------------------------------------------- #


def load_state(path: str) -> Dict[str, Any]:
    if not os.path.exists(path):
        return {}
    try:
        with open(path, "r", encoding="utf-8") as fh:
            data = json.load(fh)
        if isinstance(data, dict):
            return data
    except (OSError, ValueError) as exc:
        log(f"[warn] 读取状态文件 {path} 失败（忽略，按无状态处理）：{exc}")
    return {}


def atomic_write_json(path: str, data: Dict[str, Any]) -> None:
    directory = os.path.dirname(os.path.abspath(path)) or "."
    os.makedirs(directory, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(prefix=".release-summary-", suffix=".tmp", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, ensure_ascii=False, indent=2)
            fh.write("\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_path, path)
    finally:
        if os.path.exists(tmp_path):
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


@contextmanager
def state_lock(state_path: str):
    """对状态文件加排他锁，保证同一台机器上多个进程并发触发时只推一次。"""
    lock_path = state_path + ".lock"
    os.makedirs(os.path.dirname(os.path.abspath(lock_path)) or ".", exist_ok=True)
    fh = open(lock_path, "a+", encoding="utf-8")
    try:
        if fcntl is not None:
            fcntl.flock(fh.fileno(), fcntl.LOCK_EX)
        yield
    finally:
        try:
            if fcntl is not None:
                fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
        finally:
            fh.close()


def is_already_pushed(repo: str, state: Dict[str, Any], to_sha: str) -> bool:
    last = state.get("last_pushed_commit")
    if not last:
        return False
    if last == to_sha:
        return True
    if resolve_commit(repo, last) and resolve_commit(repo, to_sha) and is_ancestor(repo, to_sha, last):
        # to 是上次已推送 commit 的祖先 → 已经包含在已推送内容里
        return True
    return False


def update_state(
    state: Dict[str, Any],
    to_sha: str,
    from_sha: str,
    version: str,
    pushed_at: str,
    commit_count: int,
) -> Dict[str, Any]:
    new_state: Dict[str, Any] = dict(state) if state else {}
    new_state["last_pushed_commit"] = to_sha
    new_state["last_pushed_at"] = pushed_at
    new_state["last_version"] = version
    new_state["last_range"] = {"from": from_sha, "to": to_sha, "commits": commit_count}
    history = new_state.get("history")
    if not isinstance(history, list):
        history = []
    history.append(
        {
            "commit": to_sha,
            "from": from_sha,
            "version": version,
            "pushed_at": pushed_at,
            "commits": commit_count,
        }
    )
    new_state["history"] = history[-50:]
    return new_state


# --------------------------------------------------------------------------- #
# 区间计算
# --------------------------------------------------------------------------- #


def previous_tag(repo: str, to_sha: str) -> Optional[str]:
    """返回 to_sha 可达的最近 tag（如果 to 本身是 tag，则取它之前的那个）。"""
    tag = git(repo, "describe", "--tags", "--abbrev=0", to_sha, check=False).strip()
    if not tag:
        return None
    tag_sha = resolve_commit(repo, tag)
    if tag_sha and tag_sha == to_sha:
        parent = resolve_commit(repo, f"{to_sha}^")
        if not parent:
            return None
        tag = git(repo, "describe", "--tags", "--abbrev=0", parent, check=False).strip()
        if not tag:
            return None
        tag_sha = resolve_commit(repo, tag)
    if tag_sha and tag_sha != to_sha:
        return tag_sha
    return None


def window_start(repo: str, to_sha: str, max_commits: int) -> str:
    """无记录、无 tag 时，回溯最近 max_commits 个提交的起点。"""
    shas = [s for s in git(repo, "rev-list", f"--max-count={max_commits}", to_sha).splitlines() if s.strip()]
    if not shas:
        return EMPTY_TREE
    if len(shas) < max_commits:
        return EMPTY_TREE
    parent = resolve_commit(repo, f"{shas[-1]}^")
    return parent or EMPTY_TREE


def resolve_range(cfg: Config, state: Dict[str, Any]) -> Tuple[Optional[str], str, str]:
    """返回 (from_sha, to_sha, reason)。reason ∈ explicit/state/fallback/tag/window/empty/already。"""
    repo = cfg.repo
    to_sha = resolve_commit(repo, cfg.to_ref)
    if not to_sha:
        raise ConfigError(f"无法解析 --to / RELEASE_SUMMARY_TO：{cfg.to_ref!r}")

    if cfg.from_ref:
        from_sha = resolve_commit(repo, cfg.from_ref)
        if not from_sha:
            raise ConfigError(f"无法解析 --from / RELEASE_SUMMARY_FROM：{cfg.from_ref!r}")
        if from_sha == to_sha:
            return from_sha, to_sha, "empty"
        if not is_ancestor(repo, from_sha, to_sha):
            raise ConfigError(f"--from {cfg.from_ref} 不是 --to {cfg.to_ref} 的祖先提交，无法计算区间")
        return from_sha, to_sha, "explicit"

    last = state.get("last_pushed_commit") if state else None
    if not cfg.force and last:
        # 先做纯字符串比较：即使 git 解析偶发失败也不会误判为未推送
        if last == to_sha:
            return None, to_sha, "already"
        if resolve_commit(repo, last) is not None and is_ancestor(repo, to_sha, last):
            return None, to_sha, "already"
    last_valid = bool(last) and resolve_commit(repo, last) is not None

    if last_valid and last != to_sha and is_ancestor(repo, last, to_sha):
        return last, to_sha, "state"

    fb = cfg.fallback_from
    if fb and not is_zero_sha(fb):
        fb_sha = resolve_commit(repo, fb)
        if fb_sha and fb_sha != to_sha and is_ancestor(repo, fb_sha, to_sha):
            return fb_sha, to_sha, "fallback"

    tag_sha = previous_tag(repo, to_sha)
    if tag_sha and is_ancestor(repo, tag_sha, to_sha):
        return tag_sha, to_sha, "tag"

    return window_start(repo, to_sha, cfg.max_commits), to_sha, "window"


# --------------------------------------------------------------------------- #
# 收集增量内容
# --------------------------------------------------------------------------- #


@dataclass
class Commit:
    sha: str
    author: str
    email: str
    date: str
    parents: List[str]
    subject: str
    body: str

    @property
    def is_merge(self) -> bool:
        return len(self.parents) > 1


@dataclass
class Stats:
    files: int = 0
    insertions: int = 0
    deletions: int = 0
    by_module: Dict[str, Dict[str, int]] = field(default_factory=dict)
    file_list: List[str] = field(default_factory=list)
    numstat: List[Tuple[str, int, int]] = field(default_factory=list)


def collect_commits(repo: str, from_sha: str, to_sha: str) -> List[Commit]:
    fmt = "%H%x1f%an%x1f%ae%x1f%aI%x1f%P%x1f%s%x1f%b%x1e"
    raw = git(repo, "log", "--reverse", f"--format={fmt}", f"{from_sha}..{to_sha}")
    commits: List[Commit] = []
    for record in raw.split("\x1e"):
        record = record.strip("\n")
        if not record.strip():
            continue
        parts = record.split("\x1f")
        if len(parts) < 7:
            continue
        sha, author, email, date, parents, subject = parts[:6]
        body = "\x1f".join(parts[6:]).strip()
        commits.append(
            Commit(
                sha=sha.strip(),
                author=author.strip(),
                email=email.strip(),
                date=date.strip(),
                parents=parents.split(),
                subject=subject.strip(),
                body=body,
            )
        )
    return commits


def compile_noise(cfg: Config) -> Optional[List[re.Pattern]]:
    if cfg.no_noise_filter:
        return None
    compiled = []
    for pattern in cfg.noise_patterns or []:
        try:
            compiled.append(re.compile(pattern))
        except re.error as exc:
            raise ConfigError(f"噪音过滤正则无效 {pattern!r}：{exc}")
    return compiled


def is_noise(commit: Commit, patterns: Optional[List[re.Pattern]], include_merges: bool) -> bool:
    if patterns is None:
        return False
    if commit.is_merge and not include_merges:
        return True
    return any(p.search(commit.subject) for p in patterns)


def collect_stats(repo: str, from_sha: str, to_sha: str) -> Stats:
    stats = Stats()
    raw = git(repo, "diff", "--numstat", "--no-renames", from_sha, to_sha)
    for line in raw.splitlines():
        if not line.strip():
            continue
        parts = line.split("\t")
        if len(parts) < 3:
            continue
        added_s, deleted_s, path = parts[0], parts[1], "\t".join(parts[2:])
        added = int(added_s) if added_s.isdigit() else 0
        deleted = int(deleted_s) if deleted_s.isdigit() else 0
        stats.files += 1
        stats.insertions += added
        stats.deletions += deleted
        stats.numstat.append((path, added, deleted))
        if len(stats.file_list) < 200:
            stats.file_list.append(path)
        module = path.split("/", 1)[0] if "/" in path else "(根目录)"
        bucket = stats.by_module.setdefault(module, {"files": 0, "added": 0, "deleted": 0})
        bucket["files"] += 1
        bucket["added"] += added
        bucket["deleted"] += deleted
    return stats


def collect_diff(repo: str, from_sha: str, to_sha: str, limit: int) -> str:
    diff = git(repo, "diff", "--unified=1", "--no-color", from_sha, to_sha)
    if len(diff) <= limit:
        return diff
    cut = diff[:limit]
    nl = cut.rfind("\n")
    if nl > 0:
        cut = cut[:nl]
    return cut + "\n…（diff 已截断）"


def _http_json(url: str, headers: Dict[str, str], timeout: float) -> Any:
    req = urllib.request.Request(url, headers=headers, method="GET")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8", "replace"))


def _pr_from_merge_messages(commits: List[Commit]) -> List[Dict[str, str]]:
    """没有平台 API 时，从 merge commit 消息里尽力提取 PR/MR 标题。"""
    prs: List[Dict[str, str]] = []
    seen = set()
    for c in commits:
        if not c.is_merge:
            continue
        subject = c.subject
        m = re.match(r"^Merge pull request #(\d+)\s+from\s+(.+)$", subject)
        if m:
            key = m.group(1)
            if key in seen:
                continue
            seen.add(key)
            title = c.body.splitlines()[0].strip() if c.body else m.group(2).strip()
            prs.append({"platform": "GitHub", "id": f"#{key}", "title": title, "body": "", "author": "", "url": ""})
            continue
        m = re.match(r"^Merge pull request '(.+?)'\s*\(#(\d+)\)", subject)
        if m:
            key = m.group(2)
            if key in seen:
                continue
            seen.add(key)
            prs.append({"platform": "Gitea", "id": f"#{key}", "title": m.group(1), "body": "", "author": "", "url": ""})
            continue
        m = re.search(r"See merge request .*?!(\d+)", c.body or "")
        if m:
            key = m.group(1)
            if key in seen:
                continue
            seen.add(key)
            title = subject if not subject.lower().startswith("merge") else f"MR !{key}"
            prs.append({"platform": "GitLab", "id": f"!{key}", "title": title, "body": "", "author": "", "url": ""})
    return prs


def fetch_prs(commits: List[Commit], timeout: float) -> List[Dict[str, str]]:
    """尽量通过平台 API 拿到 PR/MR 的标题与描述；失败不阻塞主流程。"""
    if not commits:
        return []
    sample = list(reversed(commits))[:15]

    gitea_base = env("GITEA_URL") or env("GITEA_SERVER_URL")
    gitea_token = env("GITEA_TOKEN")
    if gitea_base and gitea_token:
        repo = env("GITEA_REPO") or env("GITHUB_REPOSITORY") or ""
        if repo:
            headers = {"Authorization": f"token {gitea_token}", "Accept": "application/json"}
            seen: Dict[str, Dict[str, str]] = {}
            for c in sample:
                try:
                    item = _http_json(
                        f"{gitea_base.rstrip('/')}/api/v1/repos/{repo}/commits/{c.sha}/pull", headers, timeout
                    )
                except Exception as exc:  # noqa: BLE001 - 网络信息尽力而为
                    log(f"[warn] 获取 Gitea PR 信息失败（忽略）：{exc}")
                    break
                if isinstance(item, dict) and item.get("number") is not None:
                    num = str(item["number"])
                    if num not in seen:
                        seen[num] = {
                            "platform": "Gitea",
                            "id": f"#{num}",
                            "title": item.get("title") or "",
                            "body": (item.get("body") or "")[:800],
                            "author": ((item.get("user") or {}).get("login") or ""),
                            "url": item.get("html_url") or "",
                        }
            if seen:
                return list(seen.values())

    gh_repo = env("GITHUB_REPOSITORY")
    gh_token = env("GITHUB_TOKEN") or env("GH_TOKEN")
    if gh_repo and gh_token and not gitea_base:
        api = (env("GITHUB_API_URL") or "https://api.github.com").rstrip("/")
        headers = {
            "Authorization": f"Bearer {gh_token}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "release-summary",
        }
        seen = {}
        for c in sample:
            try:
                items = _http_json(f"{api}/repos/{gh_repo}/commits/{c.sha}/pulls", headers, timeout)
            except Exception as exc:  # noqa: BLE001
                log(f"[warn] 获取 GitHub PR 信息失败（忽略）：{exc}")
                break
            for it in items or []:
                num = it.get("number")
                if num is None or str(num) in seen:
                    continue
                seen[str(num)] = {
                    "platform": "GitHub",
                    "id": f"#{num}",
                    "title": it.get("title") or "",
                    "body": (it.get("body") or "")[:800],
                    "author": ((it.get("user") or {}).get("login") or ""),
                    "url": it.get("html_url") or "",
                }
        if seen:
            return list(seen.values())

    gl_project = env("CI_PROJECT_ID")
    gl_token = env("GITLAB_TOKEN")
    gl_job_token = env("CI_JOB_TOKEN")
    if gl_project and (gl_token or gl_job_token):
        api = (env("CI_API_V4_URL") or "https://gitlab.com/api/v4").rstrip("/")
        headers = {"Accept": "application/json"}
        if gl_token:
            headers["PRIVATE-TOKEN"] = gl_token
        else:
            headers["JOB-TOKEN"] = gl_job_token  # type: ignore[assignment]
        seen = {}
        for c in sample:
            try:
                items = _http_json(
                    f"{api}/projects/{gl_project}/repository/commits/{c.sha}/merge_requests", headers, timeout
                )
            except Exception as exc:  # noqa: BLE001
                log(f"[warn] 获取 GitLab MR 信息失败（忽略）：{exc}")
                break
            for it in items or []:
                iid = it.get("iid")
                if iid is None or str(iid) in seen:
                    continue
                seen[str(iid)] = {
                    "platform": "GitLab",
                    "id": f"!{iid}",
                    "title": it.get("title") or "",
                    "body": (it.get("description") or "")[:800],
                    "author": ((it.get("author") or {}).get("name") or ""),
                    "url": it.get("web_url") or "",
                }
        if seen:
            return list(seen.values())

    return _pr_from_merge_messages(commits)


# --------------------------------------------------------------------------- #
# 总结生成
# --------------------------------------------------------------------------- #


def _clean_subject(subject: str) -> str:
    return re.sub(r"\s+", " ", subject).strip()


def _strip_conventional(subject: str) -> Tuple[Optional[str], Optional[str], str]:
    m = CONVENTIONAL_RE.match(subject)
    if not m:
        return None, None, subject.strip()
    return m.group("type").lower(), (m.group("scope") or "").strip() or None, m.group("desc").strip()


def _classify_commit(subject: str) -> Optional[str]:
    ctype, _scope, desc = _strip_conventional(subject)
    if ctype is not None:
        if ctype in ("feat", "feature", "add"):
            return "features"
        if ctype in ("fix", "bugfix", "hotfix", "revert"):
            return "fixes"
        if ctype in ("perf", "refactor", "improve", "enhance", "update", "opt", "optimize", "release"):
            return "improvements"
        # docs / chore / ci / build / style / test 默认已被噪音规则过滤；
        # 用户关闭过滤时仍归类到「优化」，避免静默丢弃提交
        return "improvements"
    low = desc.lower()
    if any(k in low for k in ("新增", "添加", "支持", "新功能", "上线", "feature", "add ")):
        return "features"
    if any(k in low for k in ("修复", "修正", "解决", "fix", "bug", "hotfix")):
        return "fixes"
    if any(k in low for k in ("优化", "改进", "提升", "调整", "重构", "性能", "perf", "improve", "update", "refactor")):
        return "improvements"
    return "improvements"


def heuristic_scope(stats: Stats, limit: int = 8) -> List[str]:
    modules = sorted(stats.by_module.items(), key=lambda kv: (-kv[1]["files"], kv[0]))
    out: List[str] = []
    for name, info in modules[:limit]:
        out.append(
            f"{name}（{info['files']} 个文件，+{info['added']} / -{info['deleted']}）"
        )
    if len(modules) > limit:
        out.append(f"等共 {len(modules)} 个模块")
    return out


def heuristic_summary(commits: List[Commit], stats: Stats) -> Dict[str, Any]:
    buckets: Dict[str, List[str]] = {"features": [], "improvements": [], "fixes": []}
    seen = {k: set() for k in buckets}
    for c in commits:
        subject = _clean_subject(c.subject)
        cat = _classify_commit(subject)
        if cat is None:
            continue
        _ctype, scope, desc = _strip_conventional(subject)
        text = f"{scope}：{desc}" if scope else desc
        if text in seen[cat]:
            continue
        seen[cat].add(text)
        buckets[cat].append(text)
    return {
        "summary": "",
        "features": buckets["features"],
        "improvements": buckets["improvements"],
        "fixes": buckets["fixes"],
        "scope": heuristic_scope(stats),
    }


def resolve_provider(cfg: Config) -> str:
    provider = (cfg.provider or DEFAULT_PROVIDER).lower()
    if provider == "auto":
        if env("ANTHROPIC_API_KEY"):
            return "anthropic"
        if env("LLM_API_KEY") or env("OPENAI_API_KEY"):
            return "openai"
        if cfg.dry_run or cfg.command == "collect":
            log("[warn] 未配置模型 API Key，干跑模式使用规则分类（heuristic）生成总结。")
            return "heuristic"
        raise ConfigError(
            "未配置模型 API Key：请设置 ANTHROPIC_API_KEY（或 LLM_PROVIDER=openai + LLM_API_KEY/LLM_MODEL），"
            "干跑可加 --dry-run 使用规则分类。"
        )
    if provider == "heuristic":
        return provider
    if provider == "anthropic" and not env("ANTHROPIC_API_KEY"):
        raise ConfigError("LLM_PROVIDER=anthropic 需要设置 ANTHROPIC_API_KEY")
    if provider == "openai" and not (env("LLM_API_KEY") or env("OPENAI_API_KEY")):
        raise ConfigError("LLM_PROVIDER=openai 需要设置 LLM_API_KEY 或 OPENAI_API_KEY")
    if provider not in ("anthropic", "openai", "heuristic"):
        raise ConfigError(f"不支持的 LLM_PROVIDER：{cfg.provider}")
    return provider


def _build_prompt(meta_text: str, commits: List[Commit], stats: Stats, diff_text: str, prs: List[Dict[str, str]]) -> str:
    commit_lines = []
    for idx, c in enumerate(commits, 1):
        line = f"{idx}. [{c.sha[:7]}] {c.author} | {c.subject}"
        if c.body:
            body = re.sub(r"\s+", " ", c.body).strip()
            if body:
                line += f" — {body[:300]}"
        commit_lines.append(line)

    stat_text = git_stat_text(stats)

    files_lines = []
    for path, added, deleted in stats.numstat[:80]:
        files_lines.append(f"- {path} (+{added} / -{deleted})")
    if len(stats.numstat) > 80:
        files_lines.append(f"… 共 {len(stats.numstat)} 个文件")

    pr_lines = []
    for pr in prs:
        line = f"- {pr.get('platform', '')} {pr.get('id', '')} {pr.get('title', '')}"
        if pr.get("author"):
            line += f"（作者：{pr['author']}）"
        if pr.get("body"):
            line += f"\n  描述：{pr['body'][:500]}"
        pr_lines.append(line)

    return USER_PROMPT_TEMPLATE.format(
        meta=meta_text,
        commits="\n".join(commit_lines) or "（无）",
        stat=stat_text or "（无改动）",
        files="\n".join(files_lines) or "（无）",
        diff=diff_text or "（无）",
        prs="\n".join(pr_lines) or "（无 PR/MR 信息）",
    )


def git_stat_text(stats: Stats) -> str:
    if stats.files == 0:
        return ""
    return (
        f"{stats.files} 个文件改动，+{stats.insertions} / -{stats.deletions}；"
        f"按模块：{json.dumps(stats.by_module, ensure_ascii=False)}"
    )


def call_anthropic(prompt: str, system: str, cfg: Config) -> str:
    api_key = env("ANTHROPIC_API_KEY")
    if not api_key:
        raise LLMError("缺少 ANTHROPIC_API_KEY")
    base = (env("ANTHROPIC_BASE_URL") or "https://api.anthropic.com").rstrip("/")
    model = cfg.model or env("ANTHROPIC_MODEL") or DEFAULT_ANTHROPIC_MODEL
    payload = {
        "model": model,
        "max_tokens": cfg.max_tokens,
        "system": system,
        "messages": [{"role": "user", "content": prompt}],
    }
    req = urllib.request.Request(
        f"{base}/v1/messages",
        data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
        headers={
            "x-api-key": api_key,
            "anthropic-version": "2023-06-01",
            "content-type": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=cfg.llm_timeout) as resp:
            data = json.loads(resp.read().decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", "replace")[:300] if exc.fp else ""
        raise LLMError(f"Anthropic API HTTP {exc.code}: {detail}") from exc
    except urllib.error.URLError as exc:
        raise LLMError(f"Anthropic API 网络错误: {exc.reason}") from exc
    except OSError as exc:  # 读响应体时超时等（socket.timeout / TimeoutError）
        raise LLMError(f"Anthropic API 网络错误: {exc}") from exc
    texts = [b.get("text", "") for b in data.get("content", []) if isinstance(b, dict) and b.get("type") == "text"]
    text = "\n".join(t for t in texts if t).strip()
    if not text:
        raise LLMError("Anthropic API 返回为空")
    return text


def call_openai(prompt: str, system: str, cfg: Config) -> str:
    api_key = env("LLM_API_KEY") or env("OPENAI_API_KEY")
    if not api_key:
        raise LLMError("缺少 LLM_API_KEY / OPENAI_API_KEY")
    base = (env("LLM_BASE_URL") or env("OPENAI_BASE_URL") or "https://api.openai.com/v1").rstrip("/")
    model = cfg.model or env("LLM_MODEL") or env("OPENAI_MODEL")
    if not model:
        raise LLMError("使用 OpenAI 兼容接口时请设置 LLM_MODEL")
    payload = {
        "model": model,
        "messages": [
            {"role": "system", "content": system},
            {"role": "user", "content": prompt},
        ],
        "temperature": 0.2,
        "max_tokens": cfg.max_tokens,
    }
    req = urllib.request.Request(
        f"{base}/chat/completions",
        data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
        headers={"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=cfg.llm_timeout) as resp:
            data = json.loads(resp.read().decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", "replace")[:300] if exc.fp else ""
        raise LLMError(f"LLM API HTTP {exc.code}: {detail}") from exc
    except urllib.error.URLError as exc:
        raise LLMError(f"LLM API 网络错误: {exc.reason}") from exc
    except OSError as exc:  # 读响应体时超时等（socket.timeout / TimeoutError）
        raise LLMError(f"LLM API 网络错误: {exc}") from exc
    try:
        text = (data["choices"][0]["message"]["content"] or "").strip()
    except (KeyError, IndexError, TypeError) as exc:
        raise LLMError(f"LLM API 返回格式异常: {str(data)[:200]}") from exc
    if not text:
        raise LLMError("LLM API 返回为空")
    return text


def generate_with_llm(
    cfg: Config, provider: str, prompt: str
) -> str:
    last_exc: Optional[Exception] = None
    for attempt in range(1, 3):
        try:
            if provider == "anthropic":
                return call_anthropic(prompt, SYSTEM_PROMPT, cfg)
            return call_openai(prompt, SYSTEM_PROMPT, cfg)
        except LLMError as exc:
            last_exc = exc
            log(f"[warn] 模型调用失败（第 {attempt}/2 次）：{exc}")
            if attempt < 2:
                time.sleep(min(cfg.retry_delay, 2.0))
    raise LLMError(str(last_exc) if last_exc else "模型调用失败")


def parse_summary_json(text: str) -> Dict[str, Any]:
    candidate = text.strip()
    fence = re.search(r"```(?:json)?\s*(.*?)```", candidate, re.S)
    if fence:
        candidate = fence.group(1).strip()
    data: Any = None
    try:
        data = json.loads(candidate)
    except ValueError:
        start = candidate.find("{")
        end = candidate.rfind("}")
        if start >= 0 and end > start:
            try:
                data = json.loads(candidate[start : end + 1])
            except ValueError:
                data = None
    if not isinstance(data, dict):
        raise LLMError(f"模型返回不是合法 JSON：{text[:200]!r}")

    def str_list(value: Any) -> List[str]:
        if isinstance(value, str):
            value = [value]
        if not isinstance(value, list):
            return []
        out = []
        for item in value:
            if isinstance(item, str):
                item = item.strip()
                if item:
                    out.append(item)
            elif isinstance(item, dict):
                text_item = item.get("title") or item.get("text") or item.get("description") or ""
                if str(text_item).strip():
                    out.append(str(text_item).strip())
        return out

    summary = data.get("summary") or data.get("title") or ""
    return {
        "summary": summary.strip() if isinstance(summary, str) else "",
        "features": str_list(data.get("features")),
        "improvements": str_list(data.get("improvements")),
        "fixes": str_list(data.get("fixes")),
        "scope": str_list(data.get("scope")),
    }


# --------------------------------------------------------------------------- #
# 消息渲染与截断
# --------------------------------------------------------------------------- #


def resolve_tz(name: str) -> _dt.tzinfo:
    try:
        from zoneinfo import ZoneInfo

        return ZoneInfo(name)
    except Exception:  # noqa: BLE001 - 缺少 tzdata 时退化
        if name in ("Asia/Shanghai", "Asia/Chongqing", "Asia/Harbin", "PRC", "Asia/Hong_Kong"):
            return _dt.timezone(_dt.timedelta(hours=8), "CST")
        return _dt.timezone.utc


def format_time(dt: _dt.datetime) -> str:
    offset = dt.utcoffset() or _dt.timedelta(0)
    total_minutes = int(offset.total_seconds() // 60)
    sign = "+" if total_minutes >= 0 else "-"
    total_minutes = abs(total_minutes)
    return f"{dt:%Y-%m-%d %H:%M} (UTC{sign}{total_minutes // 60:02d}:{total_minutes % 60:02d})"


def resolve_version(cfg: Config, to_sha: str, now: _dt.datetime) -> str:
    if cfg.version:
        return cfg.version
    tag = git(cfg.repo, "describe", "--tags", "--exact-match", to_sha, check=False).strip()
    if tag:
        return tag
    return f"v{now:%Y.%m.%d}-{to_sha[:7]}"


def _render_section(title: str, items: List[str]) -> List[str]:
    lines = [f"**{title}**"]
    if items:
        for item in items:
            lines.append(f"- {item}")
    else:
        lines.append("- 无")
    lines.append("")
    return lines


def render_message(
    summary: Dict[str, Any],
    version: str,
    time_text: str,
    branch: str,
    from_sha: str,
    to_sha: str,
    commit_count: int,
    scope: List[str],
) -> str:
    lines: List[str] = []
    lines.append(f"## 🚀 发版总结 {version}")
    lines.append("")
    if summary.get("summary"):
        lines.append(f"> 摘要：{summary['summary']}")
    lines.append(f"> 版本：{version}")
    lines.append(f"> 时间：{time_text}")
    lines.append(f"> 分支：{branch}")
    lines.append(f"> 区间：{short(from_sha)} → {short(to_sha)}（{commit_count} 个提交）")
    lines.append("")
    lines.extend(_render_section("✨ 新功能", summary.get("features") or []))
    lines.extend(_render_section("⚡ 优化", summary.get("improvements") or []))
    lines.extend(_render_section("🐛 修复", summary.get("fixes") or []))
    if scope:
        lines.extend(_render_section("📦 涉及模块 / 影响范围", scope))
    return "\n".join(lines).rstrip() + "\n"


def fit_message(body: str, mentions: Sequence[str], max_bytes: int) -> str:
    """把消息（含 @ 后缀）控制在 max_bytes 字节以内，超长时按行截断并追加提示。"""
    suffix = ""
    if mentions:
        suffix = "\n\n" + " ".join(f"<@{m}>" for m in mentions)
    suffix_bytes = suffix.encode("utf-8")
    if len(suffix_bytes) + 64 > max_bytes:
        # @ 列表本身过长，为保证正文完整，丢弃 @
        suffix = ""
        suffix_bytes = b""
    budget = max_bytes - len(suffix_bytes)
    body_bytes = body.encode("utf-8")
    if len(body_bytes) > budget:
        note = "\n> …（内容过长，已截断）"
        note_bytes = note.encode("utf-8")
        cut_budget = max(budget - len(note_bytes), 0)
        cut = body_bytes[:cut_budget].decode("utf-8", "ignore")
        nl = cut.rfind("\n")
        if nl > 0:
            cut = cut[:nl]
        body = cut.rstrip() + note
    return body + suffix


# --------------------------------------------------------------------------- #
# 企业微信推送
# --------------------------------------------------------------------------- #


def send_wecom(webhook: str, content: str, timeout: float) -> None:
    payload = {"msgtype": "markdown", "markdown": {"content": content}}
    req = urllib.request.Request(
        webhook,
        data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
        headers={"Content-Type": "application/json; charset=utf-8"},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            status = resp.status
            raw = resp.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as exc:
        raise PushError(f"HTTP {exc.code}") from exc
    except urllib.error.URLError as exc:
        raise PushError(f"网络错误：{exc.reason}") from exc
    except OSError as exc:  # 读响应体时超时等（socket.timeout / TimeoutError）
        raise PushError(f"网络错误：{exc}") from exc
    try:
        data = json.loads(raw) if raw else {}
    except ValueError as exc:
        raise PushError(f"企业微信返回非 JSON：{raw[:200]!r}") from exc
    errcode = data.get("errcode", 0) if isinstance(data, dict) else 0
    if status != 200 or errcode != 0:
        errmsg = data.get("errmsg") if isinstance(data, dict) else ""
        raise PushError(f"企业微信返回错误：HTTP {status}, errcode={errcode}, errmsg={errmsg}")


def push_with_retry(webhook: str, content: str, cfg: Config) -> None:
    last_err: Optional[Exception] = None
    for attempt in range(1, cfg.retries + 1):
        try:
            send_wecom(webhook, content, cfg.push_timeout)
            return
        except PushError as exc:
            last_err = exc
            log(f"[warn] 企业微信推送失败（第 {attempt}/{cfg.retries} 次）：{exc}")
            if attempt < cfg.retries and cfg.retry_delay > 0:
                time.sleep(cfg.retry_delay * (2 ** (attempt - 1)))
    raise PushError(f"企业微信推送失败（已重试 {cfg.retries} 次）：{last_err}")


# --------------------------------------------------------------------------- #
# 主流程
# --------------------------------------------------------------------------- #


def run(cfg: Config) -> int:
    repo = cfg.repo
    ensure_git_repo(repo)

    state = load_state(cfg.state_file)
    from_sha, to_sha, reason = resolve_range(cfg, state)
    if reason == "explicit" and cfg.command == "run" and not cfg.dry_run and not cfg.force:
        # 显式区间也要去重，且在调用模型之前判断；干跑 / collect 允许查看历史区间
        if is_already_pushed(repo, state, to_sha):
            reason = "already"

    if reason == "already":
        last = state.get("last_pushed_commit", "")
        log(
            f"[skip] commit {short(to_sha)} 已经推送过（上次已推送：{short(last)}），跳过。"
            "如需强制重推请加 --force。"
        )
        return 0
    if reason == "empty" or from_sha is None:
        log(f"[skip] 区间为空（{short(from_sha)} == {short(to_sha)}），没有新提交。")
        return 0

    all_commits = collect_commits(repo, from_sha, to_sha)
    patterns = compile_noise(cfg)
    commits = [c for c in all_commits if not is_noise(c, patterns, cfg.include_merges)]

    if cfg.command == "collect":
        stats = collect_stats(repo, from_sha, to_sha)
        print(
            json.dumps(
                {
                    "from": from_sha,
                    "to": to_sha,
                    "reason": reason,
                    "all_commits": [c.__dict__ for c in all_commits],
                    "filtered_commits": [c.__dict__ for c in commits],
                    "noise_count": len(all_commits) - len(commits),
                    "stats": {
                        "files": stats.files,
                        "insertions": stats.insertions,
                        "deletions": stats.deletions,
                        "by_module": stats.by_module,
                    },
                },
                ensure_ascii=False,
                indent=2,
            )
        )
        return 0

    if not commits:
        log(
            f"[skip] 区间 {short(from_sha)}..{short(to_sha)} 内共 {len(all_commits)} 个提交，"
            "全部被噪音规则过滤，没有需要总结的内容，不推送。"
        )
        return 0

    stats = collect_stats(repo, from_sha, to_sha)
    prs = fetch_prs(all_commits, cfg.pr_timeout)  # 含 merge commit，PR/MR 编号在其中

    tz = resolve_tz(cfg.timezone)
    now = _dt.datetime.now(tz)
    version = resolve_version(cfg, to_sha, now)
    time_text = format_time(now)

    provider = resolve_provider(cfg)
    if provider == "heuristic":
        summary = heuristic_summary(commits, stats)
    else:
        meta_text = (
            f"版本：{version}\n分支：{cfg.branch}\n时间：{time_text}\n"
            f"区间：{short(from_sha)} → {short(to_sha)}，共 {len(commits)} 个有效提交"
            f"（另有 {len(all_commits) - len(commits)} 个噪音提交已过滤）"
        )
        diff_text = collect_diff(repo, from_sha, to_sha, cfg.diff_limit)
        prompt = _build_prompt(meta_text, commits, stats, diff_text, prs)
        try:
            raw = generate_with_llm(cfg, provider, prompt)
            summary = parse_summary_json(raw)
        except LLMError as exc:
            if cfg.no_fallback:
                raise
            log(f"[warn] 模型生成总结失败（{exc}），降级为规则分类（heuristic）。")
            summary = heuristic_summary(commits, stats)

    if not summary.get("scope"):
        summary["scope"] = heuristic_scope(stats)
    if not any(summary.get(k) for k in ("features", "improvements", "fixes")):
        summary["improvements"] = heuristic_summary(commits, stats)["improvements"]

    body = render_message(
        summary=summary,
        version=version,
        time_text=time_text,
        branch=cfg.branch,
        from_sha=from_sha,
        to_sha=to_sha,
        commit_count=len(commits),
        scope=summary.get("scope") or [],
    )
    message = fit_message(body, cfg.mentions, cfg.max_bytes)

    if cfg.output_file:
        with open(cfg.output_file, "w", encoding="utf-8") as fh:
            fh.write(message)

    if cfg.dry_run:
        print(message)
        log(
            f"[dry-run] 未推送、未更新记录。版本 {version}，区间 {short(from_sha)}..{short(to_sha)}，"
            f"{len(commits)} 个有效提交（过滤噪音 {len(all_commits) - len(commits)} 个），"
            f"消息 {len(message.encode('utf-8'))} 字节。"
        )
        return 0

    webhook = env("WECOM_WEBHOOK")
    if not webhook:
        raise ConfigError("未设置 WECOM_WEBHOOK（企业微信群机器人 webhook 地址）")

    with state_lock(cfg.state_file):
        # 拿到锁后重新读取状态：并发触发时，后到的进程会发现已推送而跳过
        state = load_state(cfg.state_file)
        if not cfg.force and is_already_pushed(repo, state, to_sha):
            log(f"[skip] commit {short(to_sha)} 已被其他进程推送，跳过。")
            return 0
        push_with_retry(webhook, message, cfg)
        pushed_at = _dt.datetime.now(tz).isoformat(timespec="seconds")
        new_state = update_state(state, to_sha, from_sha, version, pushed_at, len(commits))
        atomic_write_json(cfg.state_file, new_state)

    log(
        f"[ok] 已推送发版总结 {version}（{short(from_sha)}..{short(to_sha)}，"
        f"{len(commits)} 个有效提交，消息 {len(message.encode('utf-8'))} 字节）"
    )
    return 0


def main(argv: Optional[Sequence[str]] = None) -> int:
    try:
        cfg = load_config(argv)
    except ConfigError as exc:
        log(f"[error] {exc}")
        return 2
    try:
        return run(cfg)
    except ConfigError as exc:
        log(f"[error] {exc}")
        return 2
    except (PushError, LLMError, GitError) as exc:
        log(f"[error] {exc}")
        return 1


if __name__ == "__main__":
    sys.exit(main())
