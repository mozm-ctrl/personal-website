#!/usr/bin/env python3
"""release_summary.py 的测试（仅用标准库 unittest，不依赖网络/真实密钥）。

运行：
    python3 -m unittest discover -s scripts/release-summary/tests -v
"""

from __future__ import annotations

import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "release_summary.py"

_spec = importlib.util.spec_from_file_location("release_summary", SCRIPT)
rs = importlib.util.module_from_spec(_spec)
sys.modules[_spec.name] = rs  # dataclasses 需要能查到模块
_spec.loader.exec_module(rs)  # type: ignore[union-attr]

CLEAN_ENV_KEYS = {
    "ANTHROPIC_API_KEY",
    "ANTHROPIC_BASE_URL",
    "ANTHROPIC_MODEL",
    "LLM_API_KEY",
    "LLM_BASE_URL",
    "LLM_MODEL",
    "OPENAI_API_KEY",
    "OPENAI_BASE_URL",
    "OPENAI_MODEL",
    "GITHUB_REPOSITORY",
    "GITHUB_TOKEN",
    "GH_TOKEN",
    "GITHUB_API_URL",
    "CI_PROJECT_ID",
    "GITLAB_TOKEN",
    "CI_JOB_TOKEN",
    "CI_API_V4_URL",
    "GITEA_URL",
    "GITEA_SERVER_URL",
    "GITEA_TOKEN",
    "GITEA_REPO",
}


def clean_env(extra=None):
    env = dict(os.environ)
    for key in list(env):
        if key.startswith("RELEASE_SUMMARY_") or key.startswith("WECOM_") or key in CLEAN_ENV_KEYS:
            env.pop(key)
    env["no_proxy"] = env["NO_PROXY"] = "127.0.0.1,localhost"
    if extra:
        for k, v in extra.items():
            if v is None:
                env.pop(k, None)
            else:
                env[k] = str(v)
    return env


def run_cli(args, extra_env=None, cwd=None, timeout=90):
    proc = subprocess.run(
        [sys.executable, str(SCRIPT), *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=clean_env(extra_env),
        cwd=cwd,
        timeout=timeout,
    )
    return proc.returncode, proc.stdout.decode("utf-8"), proc.stderr.decode("utf-8")


def git(repo, *args, env=None):
    e = dict(os.environ)
    e.update({"GIT_AUTHOR_NAME": "Tester", "GIT_AUTHOR_EMAIL": "t@example.com",
              "GIT_COMMITTER_NAME": "Tester", "GIT_COMMITTER_EMAIL": "t@example.com"})
    if env:
        e.update(env)
    out = subprocess.run(["git", "-C", str(repo), *args], check=True,
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=e)
    return out.stdout.decode("utf-8", "replace").strip()


class GitRepoMixin:
    def make_repo(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        repo = Path(tmp.name) / "repo"
        repo.mkdir()
        git(repo, "init", "-q", "-b", "main")
        git(repo, "config", "user.email", "t@example.com")
        git(repo, "config", "user.name", "Tester")
        return repo

    def commit(self, repo, filename, content, message):
        path = Path(repo) / filename
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        git(repo, "add", "-A")
        git(repo, "commit", "-q", "-m", message)
        return git(repo, "rev-parse", "HEAD")

    def sample_repo(self):
        repo = self.make_repo()
        shas = []
        shas.append(self.commit(repo, "search-chat/go/search.go", "package main\n", "feat(search): 新增关键词高亮"))
        shas.append(self.commit(repo, "search-chat/go/search.go", "package main\n// fix\n", "fix(search): 修复分页越界"))
        shas.append(self.commit(repo, "search-chat/go/search.go", "package main\n// perf\n", "perf(search): 优化索引加载速度"))
        shas.append(self.commit(repo, "search-chat/widget/go.mod", "module x\n", "chore: 更新依赖"))
        shas.append(self.commit(repo, "search-chat/README.md", "# readme\n", "docs: 补充使用说明"))
        return repo, shas


class MockServer:
    """本地 HTTP 服务，记录所有请求，可自定义响应。"""

    def __init__(self, responder=None, delay=0.0):
        self.requests = []
        self.delay = delay
        self.responder = responder or (
            lambda method, path, body, headers: (200, {"errcode": 0, "errmsg": "ok"})
        )
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def _handle(self, method):
                length = int(self.headers.get("Content-Length", "0") or 0)
                raw = self.rfile.read(length) if length else b""
                text = raw.decode("utf-8", "replace")
                try:
                    parsed = json.loads(text) if text else None
                except ValueError:
                    parsed = text
                outer.requests.append({
                    "method": method,
                    "path": self.path,
                    "json": parsed,
                    "raw": text,
                    "headers": {k.lower(): v for k, v in self.headers.items()},
                })
                if outer.delay:
                    time.sleep(outer.delay)
                status, body = outer.responder(method, self.path, parsed, self.headers)
                data = body if isinstance(body, bytes) else json.dumps(body, ensure_ascii=False).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_POST(self):
                self._handle("POST")

            def do_GET(self):
                self._handle("GET")

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    @property
    def url(self):
        return f"http://127.0.0.1:{self.server.server_address[1]}"

    def close(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=3)


class Base(unittest.TestCase, GitRepoMixin):
    def setUp(self):
        self._servers = []

    def tearDown(self):
        for s in self._servers:
            s.close()

    def server(self, responder=None, delay=0.0):
        s = MockServer(responder=responder, delay=delay)
        self._servers.append(s)
        return s


# --------------------------------------------------------------------------- #
# 1. 干跑 + 规则分类：结构化中文发版总结
# --------------------------------------------------------------------------- #


class DryRunHeuristicTests(Base):
    def test_dry_run_renders_fixed_structure(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--to", "HEAD",
            "--state-file", str(state), "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("## 🚀 发版总结 v", out)
        self.assertIn("> 版本：", out)
        self.assertIn("> 时间：", out)
        self.assertRegex(out, r"> 时间：\d{4}-\d{2}-\d{2} \d{2}:\d{2} \(UTC\+08:00\)")
        self.assertIn("> 分支：main", out)
        self.assertIn("> 区间：初始 → ", out)
        # 新功能 / 优化 / 修复 三段结构固定
        self.assertIn("**✨ 新功能**", out)
        self.assertIn("**⚡ 优化**", out)
        self.assertIn("**🐛 修复**", out)
        self.assertIn("- search：新增关键词高亮", out)
        self.assertIn("- search：修复分页越界", out)
        self.assertIn("- search：优化索引加载速度", out)
        # 噪音提交被过滤
        self.assertNotIn("更新依赖", out)
        self.assertNotIn("补充使用说明", out)
        # 涉及模块/影响范围
        self.assertIn("**📦 涉及模块 / 影响范围**", out)
        self.assertIn("- search-chat（", out)
        # 干跑不写状态、不写锁
        self.assertFalse(state.exists())
        self.assertFalse(Path(str(state) + ".lock").exists())
        self.assertIn("[dry-run]", err)

    def test_empty_sections_show_none(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 新增导出功能")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("**✨ 新功能**\n- 新增导出功能", out)
        self.assertIn("**⚡ 优化**\n- 无", out)
        self.assertIn("**🐛 修复**\n- 无", out)
        # 没有 scope 时不渲染影响范围段（无文件改动不可能出现，这里文件为 a.txt 根目录）
        self.assertIn("- (根目录)（", out)

    def test_merge_commit_filtered_by_default(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 基础功能")
        git(repo, "checkout", "-q", "-b", "feature/deploy")
        self.commit(repo, "b.txt", "1", "feat: 分支上的新功能")
        git(repo, "checkout", "-q", "main")
        git(repo, "merge", "--no-ff", "-q", "-m", "Merge branch 'feature/deploy' into main", "feature/deploy")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("分支上的新功能", out)
        self.assertNotIn("Merge branch", out)
        self.assertNotIn("feature/deploy", out)

    def test_version_from_exact_tag(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 第一个功能")
        git(repo, "tag", "v1.2.0")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("> 版本：v1.2.0", out)
        self.assertIn("## 🚀 发版总结 v1.2.0", out)

    def test_version_override(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--version", "2026.12 正式版",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("> 版本：2026.12 正式版", out)


# --------------------------------------------------------------------------- #
# 2. 噪音过滤可配置
# --------------------------------------------------------------------------- #


class NoiseFilterTests(Base):
    def test_custom_noise_pattern_replaces_defaults(self):
        repo, _ = self.sample_repo()
        # 只过滤 feat，不再过滤 chore/docs
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--noise-pattern", "^feat",
        ])
        self.assertEqual(code, 0, err)
        self.assertNotIn("新增关键词高亮", out)
        self.assertIn("修复分页越界", out)

    def test_no_noise_filter_includes_everything(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--no-noise-filter",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("更新依赖", out)
        self.assertIn("补充使用说明", out)
        self.assertIn("新增关键词高亮", out)

    def test_env_noise_patterns_none_disables(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli(
            ["dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic"],
            extra_env={"RELEASE_SUMMARY_NOISE_PATTERNS": "none"},
        )
        self.assertEqual(code, 0, err)
        self.assertIn("更新依赖", out)

    def test_env_noise_patterns_multiline(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli(
            ["dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic"],
            extra_env={"RELEASE_SUMMARY_NOISE_PATTERNS": "^chore\n^docs"},
        )
        self.assertEqual(code, 0, err)
        self.assertNotIn("更新依赖", out)
        self.assertNotIn("补充使用说明", out)
        self.assertIn("新增关键词高亮", out)

    def test_non_ascii_paths_not_quoted_in_scope(self):
        repo = self.make_repo()
        self.commit(repo, "docs/搜索接口使用说明.md", "说明", "feat(docs): 新增中文文档")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("- docs（1 个文件，+1 / -0）", out)
        self.assertNotIn('"docs', out)

    def test_only_noise_commits_skips_push(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "docs: 只改文档")
        self.commit(repo, "b.txt", "1", "chore: 升级依赖")
        state = Path(repo).parent / "state.json"
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--state-file", str(state),
        ])
        self.assertEqual(code, 0, err)
        self.assertEqual(out.strip(), "")
        self.assertIn("全部被噪音规则过滤", err)


# --------------------------------------------------------------------------- #
# 3. 区间计算
# --------------------------------------------------------------------------- #


class RangeTests(Base):
    def test_explicit_from_and_to(self):
        repo, shas = self.sample_repo()
        # shas[1]..shas[2] 只包含 shas[2] 一个提交
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", shas[1], "--to", shas[2],
            "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("优化索引加载速度", out)
        self.assertNotIn("新增关键词高亮", out)
        self.assertNotIn("修复分页越界", out)

    def test_from_equals_to_is_empty(self):
        repo, shas = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", shas[-1], "--to", shas[-1],
        ])
        self.assertEqual(code, 0, err)
        self.assertEqual(out.strip(), "")
        self.assertIn("区间为空", err)

    def test_invalid_from_errors(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "deadbeefdeadbeef", "--to", "HEAD",
        ])
        self.assertEqual(code, 2)
        self.assertIn("无法解析", err)

    def test_from_not_ancestor_errors(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 主干提交")
        git(repo, "checkout", "-q", "-b", "side")
        side_sha = self.commit(repo, "b.txt", "1", "feat: 侧分支提交")
        git(repo, "checkout", "-q", "main")
        self.commit(repo, "c.txt", "1", "feat: 主干后续提交")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", side_sha, "--to", "main",
        ])
        self.assertEqual(code, 2)
        self.assertIn("祖先", err)

    def test_window_start_when_no_state_no_tag(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 很早的功能一")
        self.commit(repo, "b.txt", "1", "feat: 很早的功能二")
        self.commit(repo, "c.txt", "1", "feat: 最近的功能三")
        self.commit(repo, "d.txt", "1", "feat: 最近的功能四")
        self.commit(repo, "e.txt", "1", "feat: 最近的功能五")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--provider", "heuristic", "--max-commits", "3",
        ])
        self.assertEqual(code, 0, err)
        self.assertNotIn("很早的功能一", out)
        self.assertNotIn("很早的功能二", out)
        self.assertIn("最近的功能三", out)
        self.assertIn("最近的功能五", out)

    def test_previous_tag_used_when_no_state(self):
        repo = self.make_repo()
        self.commit(repo, "a.txt", "1", "feat: 上个版本的功能")
        git(repo, "tag", "v1.0.0")
        self.commit(repo, "b.txt", "1", "feat: 本版本的新功能")
        self.commit(repo, "c.txt", "1", "fix: 本版本的修复")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertNotIn("上个版本的功能", out)
        self.assertIn("本版本的新功能", out)
        self.assertIn("本版本的修复", out)

    def test_fallback_from_used_when_no_state(self):
        repo, shas = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--fallback-from", shas[0], "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertNotIn("新增关键词高亮", out)
        self.assertIn("优化索引加载速度", out)
        self.assertIn("修复分页越界", out)
        self.assertNotIn("更新依赖", out)  # 噪音，被过滤

    def test_zero_fallback_from_is_ignored(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--fallback-from", "0" * 40, "--provider", "heuristic",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("新增关键词高亮", out)

    def test_state_drives_range_after_first_push(self):
        repo, shas = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        env = {"WECOM_WEBHOOK": srv.url, "RELEASE_SUMMARY_STATE_FILE": str(state)}
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--to", shas[2],
        ], extra_env=env)
        self.assertEqual(code, 0, err)
        st = json.loads(state.read_text(encoding="utf-8"))
        self.assertEqual(st["last_pushed_commit"], shas[2])

        new_sha = self.commit(repo, "search-chat/go/new.go", "package main\n", "feat(search): 新增导出接口")
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--to", new_sha,
        ], extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 2)
        content = srv.requests[1]["json"]["markdown"]["content"]
        self.assertIn("新增导出接口", content)
        self.assertNotIn("新增关键词高亮", content)
        self.assertIn(f"> 区间：{shas[2][:7]} → {new_sha[:7]}", content)

    def test_collect_command_outputs_json(self):
        repo, shas = self.sample_repo()
        code, out, err = run_cli(["collect", "--repo", str(repo), "--from", "EMPTY", "--to", "HEAD"])
        self.assertEqual(code, 0, err)
        data = json.loads(out)
        self.assertEqual(len(data["all_commits"]), 5)
        self.assertEqual(len(data["filtered_commits"]), 3)
        self.assertEqual(data["noise_count"], 2)


# --------------------------------------------------------------------------- #
# 4. 企业微信推送 + 去重 + 失败重试
# --------------------------------------------------------------------------- #


class PushAndDedupeTests(Base):
    def test_wecom_markdown_payload_and_state_update(self):
        repo, shas = self.sample_repo()
        state = Path(repo).parent / "state.json"
        out_file = Path(repo).parent / "message.md"
        srv = self.server()
        code, out, err = run_cli([
            "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--state-file", str(state), "--output-file", str(out_file),
        ], extra_env={"WECOM_WEBHOOK": srv.url})
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)
        req = srv.requests[0]
        self.assertEqual(req["method"], "POST")
        self.assertEqual(req["json"]["msgtype"], "markdown")
        content = req["json"]["markdown"]["content"]
        self.assertEqual(content, out_file.read_text(encoding="utf-8"))
        self.assertIn("新增关键词高亮", content)
        self.assertLessEqual(len(content.encode("utf-8")), 4096)
        self.assertIn("[ok]", err)
        st = json.loads(state.read_text(encoding="utf-8"))
        self.assertEqual(st["last_pushed_commit"], shas[-1])
        self.assertEqual(st["last_range"]["from"], rs.EMPTY_TREE)
        self.assertEqual(st["last_range"]["commits"], 3)
        self.assertEqual(len(st["history"]), 1)

    def test_same_commit_not_pushed_twice(self):
        repo, shas = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        env = {"WECOM_WEBHOOK": srv.url}
        args = ["--repo", str(repo), "--provider", "heuristic", "--state-file", str(state)]
        code, out, err = run_cli(args, extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)

        code, out, err = run_cli(args, extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1, "同一 commit 不应重复推送")
        self.assertIn("已经推送过", err)

    def test_explicit_from_still_deduped(self):
        repo, shas = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        env = {"WECOM_WEBHOOK": srv.url}
        args = ["--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
                "--from", "EMPTY", "--to", shas[-1]]
        code, _, err = run_cli(args, extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)
        code, _, err = run_cli(args, extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)
        self.assertIn("已经推送过", err)

    def test_force_repushes(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        env = {"WECOM_WEBHOOK": srv.url}
        args = ["--repo", str(repo), "--provider", "heuristic", "--state-file", str(state), "--from", "EMPTY"]
        self.assertEqual(run_cli(args, extra_env=env)[0], 0)
        self.assertEqual(len(srv.requests), 1)
        code, _, err = run_cli(args + ["--force"], extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 2)

    def test_failure_does_not_update_state_then_retry_succeeds(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        calls = {"n": 0}

        def responder(method, path, body, headers):
            calls["n"] += 1
            if calls["n"] <= 2:
                return 200, {"errcode": 93000, "errmsg": "invalid webhook url"}
            return 200, {"errcode": 0, "errmsg": "ok"}

        srv = self.server(responder)
        env = {"WECOM_WEBHOOK": srv.url}
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY", "--retries", "3", "--retry-delay", "0",
        ], extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 3)
        self.assertIn("第 1/3 次", err)
        self.assertIn("第 2/3 次", err)
        self.assertTrue(state.exists())

    def test_all_retries_fail_keeps_state_unchanged_and_next_run_retries(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        fail = self.server(lambda m, p, b, h: (200, {"errcode": 93000, "errmsg": "invalid"}))
        env = {"WECOM_WEBHOOK": fail.url}
        args = ["--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
                "--from", "EMPTY", "--retries", "2", "--retry-delay", "0"]
        code, out, err = run_cli(args, extra_env=env)
        self.assertEqual(code, 1)
        self.assertFalse(state.exists(), "推送失败不应更新状态")
        self.assertIn("企业微信推送失败", err)

        ok = self.server()
        code, out, err = run_cli(args, extra_env={"WECOM_WEBHOOK": ok.url})
        self.assertEqual(code, 0, err)
        self.assertEqual(len(ok.requests), 1)
        self.assertTrue(state.exists())

    def test_http_error_is_failure(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server(lambda m, p, b, h: (500, {"errcode": 500, "errmsg": "server error"}))
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY", "--retries", "1",
        ], extra_env={"WECOM_WEBHOOK": srv.url})
        self.assertEqual(code, 1)
        self.assertFalse(state.exists())

    def test_push_read_timeout_is_failure_not_crash(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server(delay=1.0)
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY", "--retries", "2", "--retry-delay", "0", "--timeout", "0.2",
        ], extra_env={"WECOM_WEBHOOK": srv.url})
        self.assertEqual(code, 1)
        self.assertIn("企业微信推送失败", err)
        self.assertNotIn("Traceback", err)
        self.assertFalse(state.exists())

    def test_missing_webhook_is_config_error(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY",
        ])
        self.assertEqual(code, 2)
        self.assertIn("WECOM_WEBHOOK", err)
        self.assertFalse(state.exists())

    def test_concurrent_processes_push_only_once(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server(delay=0.6)
        env = clean_env({"WECOM_WEBHOOK": srv.url})
        cmd = [sys.executable, str(SCRIPT), "--repo", str(repo), "--provider", "heuristic",
               "--state-file", str(state), "--from", "EMPTY"]
        procs = [subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env) for _ in range(2)]
        outs = [p.communicate(timeout=60) for p in procs]
        codes = [p.returncode for p in procs]
        self.assertEqual(codes, [0, 0], [o[1].decode() for o in outs])
        self.assertEqual(len(srv.requests), 1, "并发触发应只推送一次")
        errs = "\n".join(o[1].decode("utf-8") for o in outs)
        self.assertIn("跳过", errs)

    def test_older_commit_than_last_pushed_is_skipped(self):
        repo, shas = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        env = {"WECOM_WEBHOOK": srv.url}
        code, _, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY", "--to", shas[-1],
        ], extra_env=env)
        self.assertEqual(code, 0, err)
        code, _, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--to", shas[2],
        ], extra_env=env)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)
        self.assertIn("已经推送过", err)

    def test_webhook_key_masked_in_logs(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        # 一个不存在的端口，触发网络错误
        code, out, err = run_cli([
            "--repo", str(repo), "--provider", "heuristic", "--state-file", str(state),
            "--from", "EMPTY", "--retries", "1", "--retry-delay", "0",
        ], extra_env={"WECOM_WEBHOOK": "http://127.0.0.1:1/cgi-bin/webhook/send?key=SECRET123"})
        self.assertEqual(code, 1)
        self.assertNotIn("SECRET123", err)


# --------------------------------------------------------------------------- #
# 5. @ 人 & 4096 字节截断
# --------------------------------------------------------------------------- #


class MentionsAndTruncationTests(Base):
    def test_mentions_from_cli_and_env(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        srv = self.server()
        code, out, err = run_cli([
            "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--state-file", str(state), "--mentions", "alice,bob", "--mentions", "carol",
        ], extra_env={"WECOM_WEBHOOK": srv.url, "WECOM_MENTIONS": "bob,dave"})
        self.assertEqual(code, 0, err)
        content = srv.requests[0]["json"]["markdown"]["content"]
        self.assertTrue(content.endswith("<@alice> <@bob> <@carol> <@dave>"), content[-120:])

    def test_dry_run_includes_mentions(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--mentions", "alice",
        ])
        self.assertEqual(code, 0, err)
        self.assertTrue(out.rstrip("\n").endswith("<@alice>"))

    def test_message_truncated_within_max_bytes_and_mentions_kept(self):
        repo = self.make_repo()
        for i in range(40):
            self.commit(repo, f"pkg/file{i}.txt", str(i), f"feat(mod): 这是一个比较长的功能描述用于测试截断逻辑第{i}项")
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--max-bytes", "600", "--mentions", "alice,bob",
        ])
        self.assertEqual(code, 0, err)
        msg = out.rstrip("\n")
        self.assertLessEqual(len(msg.encode("utf-8")), 600)
        self.assertIn("已截断", msg)
        self.assertTrue(msg.endswith("<@alice> <@bob>"))
        self.assertIn("**✨ 新功能**", msg)

    def test_max_bytes_clamped_to_wecom_hard_limit(self):
        repo, _ = self.sample_repo()
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--provider", "heuristic",
            "--max-bytes", "99999",
        ])
        self.assertEqual(code, 0, err)
        self.assertIn("4096", err)
        self.assertLessEqual(len(out.rstrip("\n").encode("utf-8")), 4096)

    def test_fit_message_unit(self):
        body = "## 标题\n" + "\n".join(f"- 功能点 {i}：中文内容" for i in range(500))
        msg = rs.fit_message(body, ["u1", "u2"], 4096)
        self.assertLessEqual(len(msg.encode("utf-8")), 4096)
        self.assertTrue(msg.endswith("\n\n<@u1> <@u2>"))
        self.assertIn("已截断", msg)
        # 未超长时不改动
        small = "## 标题\n- 一条\n"
        self.assertEqual(rs.fit_message(small, ["u1"], 4096), small + "\n\n<@u1>")
        # 无 mention 时
        self.assertEqual(rs.fit_message(small, [], 4096), small)


# --------------------------------------------------------------------------- #
# 6. 大模型调用（本地 mock）
# --------------------------------------------------------------------------- #


class LLMTests(Base):
    def _anthropic_responder(self, text):
        def responder(method, path, body, headers):
            return 200, {
                "id": "msg_test",
                "type": "message",
                "role": "assistant",
                "content": [{"type": "text", "text": text}],
                "stop_reason": "end_turn",
            }
        return responder

    def test_anthropic_call_and_json_render(self):
        repo, _ = self.sample_repo()
        ai_json = {
            "summary": "本次发版上线搜索高亮与稳定性修复。",
            "features": ["搜索关键词高亮显示"],
            "improvements": ["索引加载速度提升"],
            "fixes": ["修复搜索结果分页越界"],
            "scope": ["search-chat/go：搜索核心逻辑"],
        }
        srv = self.server(self._anthropic_responder("```json\n" + json.dumps(ai_json, ensure_ascii=False) + "\n```"))
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY",
        ], extra_env={
            "ANTHROPIC_API_KEY": "test-key",
            "ANTHROPIC_BASE_URL": srv.url,
            "ANTHROPIC_MODEL": "claude-test-model",
        })
        self.assertEqual(code, 0, err)
        self.assertEqual(len(srv.requests), 1)
        req = srv.requests[0]
        self.assertEqual(req["path"], "/v1/messages")
        self.assertEqual(req["json"]["model"], "claude-test-model")
        self.assertEqual(req["headers"].get("x-api-key"), "test-key")
        self.assertIn("anthropic-version", req["headers"])
        prompt = req["json"]["messages"][0]["content"]
        self.assertIn("新增关键词高亮", prompt)
        self.assertIn("修复分页越界", prompt)
        self.assertNotIn("更新依赖", prompt)  # 噪音提交不传给模型
        self.assertIn("search-chat/go/search.go", prompt)
        self.assertIn("diff 摘要", prompt)

        self.assertIn("摘要：本次发版上线搜索高亮与稳定性修复。", out)
        self.assertIn("- 搜索关键词高亮显示", out)
        self.assertIn("- 索引加载速度提升", out)
        self.assertIn("- 修复搜索结果分页越界", out)
        self.assertIn("- search-chat/go：搜索核心逻辑", out)
        self.assertNotIn("新增关键词高亮", out)  # 不再直接使用 commit 标题

    def test_anthropic_failure_falls_back_to_heuristic(self):
        repo, _ = self.sample_repo()
        srv = self.server(lambda m, p, b, h: (500, {"error": {"message": "boom"}}))
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY",
        ], extra_env={"ANTHROPIC_API_KEY": "test-key", "ANTHROPIC_BASE_URL": srv.url,
                      "RELEASE_SUMMARY_RETRY_DELAY": "0"})
        self.assertEqual(code, 0, err)
        self.assertIn("降级为规则分类", err)
        self.assertIn("新增关键词高亮", out)
        self.assertEqual(len(srv.requests), 2)  # 模型调用重试 2 次

    def test_anthropic_failure_no_fallback_fails(self):
        repo, _ = self.sample_repo()
        srv = self.server(lambda m, p, b, h: (500, {"error": "boom"}))
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--no-fallback",
        ], extra_env={"ANTHROPIC_API_KEY": "test-key", "ANTHROPIC_BASE_URL": srv.url,
                      "RELEASE_SUMMARY_RETRY_DELAY": "0"})
        self.assertEqual(code, 1)
        self.assertEqual(out.strip(), "")

    def test_anthropic_read_timeout_falls_back(self):
        repo, _ = self.sample_repo()
        srv = self.server(lambda m, p, b, h: (200, {"content": []}), delay=1.0)
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY", "--llm-timeout", "0.2",
        ], extra_env={"ANTHROPIC_API_KEY": "test-key", "ANTHROPIC_BASE_URL": srv.url,
                      "RELEASE_SUMMARY_RETRY_DELAY": "0"})
        self.assertEqual(code, 0, err)
        self.assertIn("降级为规则分类", err)
        self.assertNotIn("Traceback", err)
        self.assertIn("新增关键词高亮", out)

    def test_openai_compatible_provider(self):
        repo, _ = self.sample_repo()
        ai_json = {"summary": "", "features": ["OpenAI 风格的新功能"], "improvements": [],
                   "fixes": ["OpenAI 风格修复"], "scope": []}

        def responder(method, path, body, headers):
            return 200, {"choices": [{"message": {"role": "assistant",
                                                  "content": json.dumps(ai_json, ensure_ascii=False)}}]}

        srv = self.server(responder)
        code, out, err = run_cli([
            "dry-run", "--repo", str(repo), "--from", "EMPTY",
        ], extra_env={
            "RELEASE_SUMMARY_PROVIDER": "openai",
            "LLM_API_KEY": "sk-test",
            "LLM_BASE_URL": srv.url + "/v1",
            "LLM_MODEL": "my-model",
        })
        self.assertEqual(code, 0, err)
        req = srv.requests[0]
        self.assertEqual(req["path"], "/v1/chat/completions")
        self.assertEqual(req["json"]["model"], "my-model")
        self.assertEqual(req["headers"].get("authorization"), "Bearer sk-test")
        self.assertIn("- OpenAI 风格的新功能", out)
        self.assertIn("- OpenAI 风格修复", out)
        # scope 为空时自动用规则补上模块信息
        self.assertIn("- search-chat（", out)

    def test_no_api_key_non_dry_run_is_config_error(self):
        repo, _ = self.sample_repo()
        state = Path(repo).parent / "state.json"
        code, out, err = run_cli([
            "--repo", str(repo), "--from", "EMPTY", "--state-file", str(state),
        ], extra_env={"WECOM_WEBHOOK": "http://127.0.0.1:1/hook"})
        self.assertEqual(code, 2)
        self.assertIn("API Key", err)

    def test_parse_summary_json_variants(self):
        data = rs.parse_summary_json('{"features": ["a", " ", {"title": "b"}], "fixes": "c", "scope": null}')
        self.assertEqual(data["features"], ["a", "b"])
        self.assertEqual(data["fixes"], ["c"])
        self.assertEqual(data["scope"], [])
        data2 = rs.parse_summary_json('前面有废话 {"summary": "s", "features": ["x"]} 后面也有')
        self.assertEqual(data2["summary"], "s")
        with self.assertRaises(rs.LLMError):
            rs.parse_summary_json("not json at all")


# --------------------------------------------------------------------------- #
# 7. PR/MR 信息
# --------------------------------------------------------------------------- #


class PRTests(Base):
    def test_github_pr_fetch(self):
        repo, shas = self.sample_repo()
        seen_paths = []

        def responder(method, path, body, headers):
            seen_paths.append((path, headers.get("authorization")))
            if "/pulls" in path:
                return 200, [{
                    "number": 42,
                    "title": "搜索高亮与分页修复",
                    "body": "新增关键词高亮，修复分页越界问题",
                    "user": {"login": "alice"},
                    "html_url": "https://github.com/o/r/pull/42",
                }]
            return 404, {}

        srv = self.server(responder)
        commits = [
            rs.Commit(sha=s, author="T", email="t@e", date="", parents=["p"], subject="feat: x", body="")
            for s in shas[:2]
        ]
        old_env = dict(os.environ)
        try:
            os.environ.update({
                "GITHUB_REPOSITORY": "o/r",
                "GITHUB_TOKEN": "ghp_test",
                "GITHUB_API_URL": srv.url,
            })
            for k in ("GITEA_URL", "GITEA_SERVER_URL", "CI_PROJECT_ID"):
                os.environ.pop(k, None)
            prs = rs.fetch_prs(commits, 5)
        finally:
            os.environ.clear()
            os.environ.update(old_env)
        self.assertEqual(len(prs), 1)
        self.assertEqual(prs[0]["id"], "#42")
        self.assertEqual(prs[0]["title"], "搜索高亮与分页修复")
        self.assertTrue(all(p[1] == "Bearer ghp_test" for p in seen_paths))

    def test_merge_message_fallback_pr_extraction(self):
        commits = [
            rs.Commit("a" * 40, "T", "t@e", "", ["p1", "p2"], "Merge pull request #7 from o/feat-x", "feat: 新功能 X\n\n详细说明", ),
            rs.Commit("b" * 40, "T", "t@e", "", ["p1", "p2"], "Merge pull request '新功能 Y' (#8) from o/feat-y into main", ""),
        ]
        prs = rs._pr_from_merge_messages(commits)
        self.assertEqual([p["id"] for p in prs], ["#7", "#8"])
        self.assertEqual(prs[0]["title"], "feat: 新功能 X")
        self.assertEqual(prs[1]["title"], "新功能 Y")


# --------------------------------------------------------------------------- #
# 8. 单元测试：时间 / 分类
# --------------------------------------------------------------------------- #


class UnitTests(unittest.TestCase):
    def test_format_time_shanghai(self):
        import datetime as dt
        tz = rs.resolve_tz("Asia/Shanghai")
        t = dt.datetime(2026, 12, 25, 14, 30, tzinfo=tz)
        self.assertEqual(rs.format_time(t), "2026-12-25 14:30 (UTC+08:00)")

    def test_classify_commit(self):
        self.assertEqual(rs._classify_commit("feat(search): 新增"), "features")
        self.assertEqual(rs._classify_commit("fix: 修复"), "fixes")
        self.assertEqual(rs._classify_commit("perf: 优化"), "improvements")
        self.assertEqual(rs._classify_commit("修复登录问题"), "fixes")
        self.assertEqual(rs._classify_commit("新增导出功能"), "features")
        self.assertEqual(rs._classify_commit("优化列表加载"), "improvements")

    def test_mask_webhook(self):
        masked = rs.mask_webhook("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc123&debug=1")
        self.assertNotIn("abc123", masked)
        self.assertIn("key=***", masked)

    def test_parse_list(self):
        self.assertEqual(rs._split_list("alice, bob，carol\n dave "), ["alice", "bob", "carol", "dave"])
        self.assertEqual(rs._split_list(""), [])
        self.assertEqual(rs._split_list(None), [])


if __name__ == "__main__":
    unittest.main(verbosity=2)
