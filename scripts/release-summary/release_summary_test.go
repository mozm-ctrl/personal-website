package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "release-summary-bin-*")
	if err != nil {
		panic(err)
	}
	binPath = filepath.Join(dir, "release-summary")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build failed:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// --------------------------------------------------------------------------- //
// 测试辅助
// --------------------------------------------------------------------------- //

var cleanEnvKeys = map[string]bool{
	"ANTHROPIC_API_KEY": true, "ANTHROPIC_BASE_URL": true, "ANTHROPIC_MODEL": true,
	"LLM_API_KEY": true, "LLM_BASE_URL": true, "LLM_MODEL": true,
	"OPENAI_API_KEY": true, "OPENAI_BASE_URL": true, "OPENAI_MODEL": true,
	"GITHUB_REPOSITORY": true, "GITHUB_TOKEN": true, "GH_TOKEN": true, "GITHUB_API_URL": true,
	"CI_PROJECT_ID": true, "GITLAB_TOKEN": true, "CI_JOB_TOKEN": true, "CI_API_V4_URL": true,
	"GITEA_URL": true, "GITEA_SERVER_URL": true, "GITEA_TOKEN": true, "GITEA_REPO": true,
}

func cleanEnv(extra map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(extra)+2)
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if strings.HasPrefix(name, "RELEASE_SUMMARY_") || strings.HasPrefix(name, "WECOM_") || cleanEnvKeys[name] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "no_proxy=127.0.0.1,localhost", "NO_PROXY=127.0.0.1,localhost")
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func runCLI(t *testing.T, args []string, extra map[string]string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = cleanEnv(extra)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("运行失败：%v", err)
		}
	}
	return code, stdout.String(), stderr.String()
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "init", "-q", "-b", "main")
	runGitCmd(t, repo, "config", "user.email", "t@example.com")
	runGitCmd(t, repo, "config", "user.name", "Tester")
	return repo
}

func commitFile(t *testing.T, repo, name, content, msg string) string {
	t.Helper()
	path := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "add", "-A")
	runGitCmd(t, repo, "commit", "-q", "-m", msg)
	return runGitCmd(t, repo, "rev-parse", "HEAD")
}

func sampleRepo(t *testing.T) (string, []string) {
	t.Helper()
	repo := initRepo(t)
	shas := []string{
		commitFile(t, repo, "search-chat/go/search.go", "package main\n", "feat(search): 新增关键词高亮"),
		commitFile(t, repo, "search-chat/go/search.go", "package main\n// fix\n", "fix(search): 修复分页越界"),
		commitFile(t, repo, "search-chat/go/search.go", "package main\n// perf\n", "perf(search): 优化索引加载速度"),
		commitFile(t, repo, "search-chat/widget/go.mod", "module x\n", "chore: 更新依赖"),
		commitFile(t, repo, "search-chat/README.md", "# readme\n", "docs: 补充使用说明"),
	}
	return repo, shas
}

// --------------------------------------------------------------------------- //
// Mock HTTP 服务
// --------------------------------------------------------------------------- //

type recordedRequest struct {
	Method string
	Path   string
	Raw    string
	JSON   map[string]any
	Header http.Header
}

type responderFunc func(method, path string, body map[string]any, h http.Header) (int, any)

type mockServer struct {
	URL   string
	srv   *httptest.Server
	mu    sync.Mutex
	reqs  []recordedRequest
	delay time.Duration
	reply responderFunc
}

func newMockServer(t *testing.T, responder responderFunc, delay time.Duration) *mockServer {
	t.Helper()
	ms := &mockServer{delay: delay, reply: responder}
	ms.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		ms.mu.Lock()
		ms.reqs = append(ms.reqs, recordedRequest{
			Method: r.Method, Path: r.URL.Path, Raw: string(raw), JSON: parsed, Header: r.Header.Clone(),
		})
		ms.mu.Unlock()
		if ms.delay > 0 {
			time.Sleep(ms.delay)
		}
		status, body := 200, any(map[string]any{"errcode": 0, "errmsg": "ok"})
		if ms.reply != nil {
			status, body = ms.reply(r.Method, r.URL.Path, parsed, r.Header)
		}
		var data []byte
		if b, ok := body.([]byte); ok {
			data = b
		} else {
			data, _ = json.Marshal(body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(data)
	}))
	ms.URL = ms.srv.URL
	t.Cleanup(ms.srv.Close)
	return ms
}

func okWecomResponder(method, path string, body map[string]any, h http.Header) (int, any) {
	return 200, map[string]any{"errcode": 0, "errmsg": "ok"}
}

func (m *mockServer) requests() []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedRequest(nil), m.reqs...)
}

func wecomContent(t *testing.T, req recordedRequest) string {
	t.Helper()
	if req.JSON == nil {
		t.Fatalf("请求体不是 JSON：%s", req.Raw)
	}
	md, ok := req.JSON["markdown"].(map[string]any)
	if !ok {
		t.Fatalf("请求体缺少 markdown：%s", req.Raw)
	}
	content, _ := md["content"].(string)
	return content
}

// --------------------------------------------------------------------------- //
// 1. 干跑 + 规则分类：结构化中文发版总结
// --------------------------------------------------------------------------- //

func TestDryRunRendersFixedStructure(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--to", "HEAD",
		"--state-file", state, "--provider", "heuristic",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{
		"## 🚀 发版总结 v", "> 版本：", "> 时间：", "> 分支：main", "> 区间：初始 → ",
		"**✨ 新功能**", "**⚡ 优化**", "**🐛 修复**",
		"- search：新增关键词高亮", "- search：修复分页越界", "- search：优化索引加载速度",
		"**📦 涉及模块 / 影响范围**", "- search-chat（",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q\n%s", want, out)
		}
	}
	for _, banned := range []string{"更新依赖", "补充使用说明"} {
		if strings.Contains(out, banned) {
			t.Errorf("噪音提交 %q 不应出现在输出中\n%s", banned, out)
		}
	}
	// 时间格式：YYYY-MM-DD HH:MM (UTC+08:00)
	if !regexp.MustCompile(`> 时间：\d{4}-\d{2}-\d{2} \d{2}:\d{2} \(UTC\+08:00\)`).MatchString(out) {
		t.Errorf("时间格式不符合预期：\n%s", out)
	}
	// 干跑不写状态、不写锁
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("干跑不应写状态文件")
	}
	if _, err := os.Stat(state + ".lock"); !os.IsNotExist(err) {
		t.Errorf("干跑不应写锁文件")
	}
	if !strings.Contains(errOut, "[dry-run]") {
		t.Errorf("stderr 缺少 [dry-run]：%s", errOut)
	}
}

func TestEmptySectionsShowNone(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 新增导出功能")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "**✨ 新功能**\n- 新增导出功能") {
		t.Errorf("新功能段不对：\n%s", out)
	}
	if !strings.Contains(out, "**⚡ 优化**\n- 无") {
		t.Errorf("优化段应显示无：\n%s", out)
	}
	if !strings.Contains(out, "**🐛 修复**\n- 无") {
		t.Errorf("修复段应显示无：\n%s", out)
	}
	if !strings.Contains(out, "- (根目录)（") {
		t.Errorf("根目录文件应归到 (根目录)：\n%s", out)
	}
}

func TestMergeCommitFilteredByDefault(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 基础功能")
	runGitCmd(t, repo, "checkout", "-q", "-b", "feature/deploy")
	commitFile(t, repo, "b.txt", "1", "feat: 分支上的新功能")
	runGitCmd(t, repo, "checkout", "-q", "main")
	runGitCmd(t, repo, "merge", "--no-ff", "-q", "-m", "Merge branch 'feature/deploy' into main", "feature/deploy")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "分支上的新功能") {
		t.Errorf("分支提交应出现：\n%s", out)
	}
	for _, banned := range []string{"Merge branch", "feature/deploy"} {
		if strings.Contains(out, banned) {
			t.Errorf("merge commit 不应出现 %q：\n%s", banned, out)
		}
	}
}

func TestVersionFromExactTag(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 第一个功能")
	runGitCmd(t, repo, "tag", "v1.2.0")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "> 版本：v1.2.0") || !strings.Contains(out, "## 🚀 发版总结 v1.2.0") {
		t.Errorf("tag 版本未生效：\n%s", out)
	}
}

func TestVersionOverride(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--version", "2026.12 正式版",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "> 版本：2026.12 正式版") {
		t.Errorf("版本覆盖未生效：\n%s", out)
	}
}

// --------------------------------------------------------------------------- //
// 2. 噪音过滤可配置
// --------------------------------------------------------------------------- //

func TestCustomNoisePatternReplacesDefaults(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--noise-pattern", "^feat",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.Contains(out, "新增关键词高亮") {
		t.Errorf("feat 应被自定义规则过滤：\n%s", out)
	}
	if !strings.Contains(out, "修复分页越界") {
		t.Errorf("fix 不应被过滤：\n%s", out)
	}
}

func TestNoNoiseFilterIncludesEverything(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--no-noise-filter",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"更新依赖", "补充使用说明", "新增关键词高亮"} {
		if !strings.Contains(out, want) {
			t.Errorf("关闭噪音过滤后应包含 %q：\n%s", want, out)
		}
	}
}

func TestEnvNoisePatternsNoneDisables(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"},
		map[string]string{"RELEASE_SUMMARY_NOISE_PATTERNS": "none"})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "更新依赖") {
		t.Errorf("none 应关闭过滤：\n%s", out)
	}
}

func TestEnvNoisePatternsMultiline(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"},
		map[string]string{"RELEASE_SUMMARY_NOISE_PATTERNS": "^chore\n^docs"})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.Contains(out, "更新依赖") || strings.Contains(out, "补充使用说明") {
		t.Errorf("chore/docs 应被过滤：\n%s", out)
	}
	if !strings.Contains(out, "新增关键词高亮") {
		t.Errorf("feat 应保留：\n%s", out)
	}
}

func TestNonASCIIPathsNotQuotedInScope(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "docs/搜索接口使用说明.md", "说明", "feat(docs): 新增中文文档")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "- docs（1 个文件，+1 / -0）") {
		t.Errorf("中文路径模块名不对：\n%s", out)
	}
	if strings.Contains(out, `"docs`) {
		t.Errorf("路径不应带引号：\n%s", out)
	}
}

func TestOnlyNoiseCommitsSkipsPush(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "docs: 只改文档")
	commitFile(t, repo, "b.txt", "1", "chore: 升级依赖")
	state := filepath.Join(filepath.Dir(repo), "state.json")
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--state-file", state,
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("全是噪音提交时不应输出消息：%q", out)
	}
	if !strings.Contains(errOut, "全部被噪音规则过滤") {
		t.Errorf("stderr 应提示全是噪音：%s", errOut)
	}
}

// --------------------------------------------------------------------------- //
// 3. 区间计算
// --------------------------------------------------------------------------- //

func TestExplicitFromAndTo(t *testing.T) {
	repo, shas := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", shas[1], "--to", shas[2], "--provider", "heuristic",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "优化索引加载速度") {
		t.Errorf("区间内提交缺失：\n%s", out)
	}
	for _, banned := range []string{"新增关键词高亮", "修复分页越界"} {
		if strings.Contains(out, banned) {
			t.Errorf("区间外提交 %q 不应出现：\n%s", banned, out)
		}
	}
}

func TestFromEqualsToIsEmpty(t *testing.T) {
	repo, shas := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", shas[len(shas)-1], "--to", shas[len(shas)-1]}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("区间为空不应输出：%q", out)
	}
	if !strings.Contains(errOut, "区间为空") {
		t.Errorf("stderr 应提示区间为空：%s", errOut)
	}
}

func TestInvalidFromErrors(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, _, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "deadbeefdeadbeef", "--to", "HEAD"}, nil)
	if code != 2 {
		t.Fatalf("exit=%d, want 2; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "无法解析") {
		t.Errorf("stderr 应提示无法解析：%s", errOut)
	}
}

func TestFromNotAncestorErrors(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 主干提交")
	runGitCmd(t, repo, "checkout", "-q", "-b", "side")
	sideSha := commitFile(t, repo, "b.txt", "1", "feat: 侧分支提交")
	runGitCmd(t, repo, "checkout", "-q", "main")
	commitFile(t, repo, "c.txt", "1", "feat: 主干后续提交")
	code, _, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", sideSha, "--to", "main"}, nil)
	if code != 2 {
		t.Fatalf("exit=%d, want 2; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "祖先") {
		t.Errorf("stderr 应提示祖先：%s", errOut)
	}
}

func TestWindowStartWhenNoStateNoTag(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 很早的功能一")
	commitFile(t, repo, "b.txt", "1", "feat: 很早的功能二")
	commitFile(t, repo, "c.txt", "1", "feat: 最近的功能三")
	commitFile(t, repo, "d.txt", "1", "feat: 最近的功能四")
	commitFile(t, repo, "e.txt", "1", "feat: 最近的功能五")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--provider", "heuristic", "--max-commits", "3"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	for _, banned := range []string{"很早的功能一", "很早的功能二"} {
		if strings.Contains(out, banned) {
			t.Errorf("%q 超出回溯窗口，不应出现：\n%s", banned, out)
		}
	}
	for _, want := range []string{"最近的功能三", "最近的功能五"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q 应在窗口内：\n%s", want, out)
		}
	}
}

func TestPreviousTagUsedWhenNoState(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "1", "feat: 上个版本的功能")
	runGitCmd(t, repo, "tag", "v1.0.0")
	commitFile(t, repo, "b.txt", "1", "feat: 本版本的新功能")
	commitFile(t, repo, "c.txt", "1", "fix: 本版本的修复")
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--provider", "heuristic"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.Contains(out, "上个版本的功能") {
		t.Errorf("上个版本的功能不应出现：\n%s", out)
	}
	for _, want := range []string{"本版本的新功能", "本版本的修复"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q 应出现：\n%s", want, out)
		}
	}
}

func TestFallbackFromUsedWhenNoState(t *testing.T) {
	repo, shas := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--fallback-from", shas[0], "--provider", "heuristic",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if strings.Contains(out, "新增关键词高亮") {
		t.Errorf("fallback 之前的提交不应出现：\n%s", out)
	}
	for _, want := range []string{"优化索引加载速度", "修复分页越界"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q 应出现：\n%s", want, out)
		}
	}
	if strings.Contains(out, "更新依赖") {
		t.Errorf("chore 噪音仍应被过滤：\n%s", out)
	}
}

func TestZeroFallbackFromIsIgnored(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--fallback-from", strings.Repeat("0", 40), "--provider", "heuristic",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "新增关键词高亮") {
		t.Errorf("全 0 的 fallback 应被忽略并回溯到初始：\n%s", out)
	}
}

func TestStateDrivesRangeAfterFirstPush(t *testing.T) {
	repo, shas := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL, "RELEASE_SUMMARY_STATE_FILE": state}
	code, _, errOut := runCLI(t, []string{"--repo", repo, "--provider", "heuristic", "--to", shas[2]}, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	var st State
	data, _ := os.ReadFile(state)
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.LastPushedCommit != shas[2] {
		t.Fatalf("状态未记录 last_pushed_commit：%+v", st)
	}

	newSha := commitFile(t, repo, "search-chat/go/new.go", "package main\n", "feat(search): 新增导出接口")
	code, _, errOut = runCLI(t, []string{"--repo", repo, "--provider", "heuristic", "--to", newSha}, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("请求数=%d, want 2", len(reqs))
	}
	content := wecomContent(t, reqs[1])
	if !strings.Contains(content, "新增导出接口") {
		t.Errorf("新提交应出现：\n%s", content)
	}
	if strings.Contains(content, "新增关键词高亮") {
		t.Errorf("已推送过的提交不应重复出现：\n%s", content)
	}
	if !strings.Contains(content, fmt.Sprintf("> 区间：%s → %s", shas[2][:7], newSha[:7])) {
		t.Errorf("区间应从上次已推送 commit 开始：\n%s", content)
	}
}

func TestCollectCommandOutputsJSON(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{"collect", "--repo", repo, "--from", "EMPTY", "--to", "HEAD"}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	var data struct {
		AllCommits      []Commit `json:"all_commits"`
		FilteredCommits []Commit `json:"filtered_commits"`
		NoiseCount      int      `json:"noise_count"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("collect 输出不是 JSON：%v\n%s", err, out)
	}
	if len(data.AllCommits) != 5 || len(data.FilteredCommits) != 3 || data.NoiseCount != 2 {
		t.Errorf("collect 统计不对：all=%d filtered=%d noise=%d", len(data.AllCommits), len(data.FilteredCommits), data.NoiseCount)
	}
}

// --------------------------------------------------------------------------- //
// 4. 企业微信推送 + 去重 + 失败重试
// --------------------------------------------------------------------------- //

func TestWecomMarkdownPayloadAndStateUpdate(t *testing.T) {
	repo, shas := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	outFile := filepath.Join(filepath.Dir(repo), "message.md")
	srv := newMockServer(t, okWecomResponder, 0)
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--from", "EMPTY", "--provider", "heuristic",
		"--state-file", state, "--output-file", outFile,
	}, map[string]string{"WECOM_WEBHOOK": srv.URL})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("请求数=%d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost {
		t.Errorf("method=%s, want POST", req.Method)
	}
	if req.JSON["msgtype"] != "markdown" {
		t.Errorf("msgtype=%v, want markdown", req.JSON["msgtype"])
	}
	content := wecomContent(t, req)
	written, _ := os.ReadFile(outFile)
	if content != string(written) {
		t.Errorf("推送内容与 --output-file 不一致")
	}
	if !strings.Contains(content, "新增关键词高亮") {
		t.Errorf("内容缺少提交：\n%s", content)
	}
	if len(content) > 4096 {
		t.Errorf("内容超过 4096 字节：%d", len(content))
	}
	if !strings.Contains(errOut, "[ok]") {
		t.Errorf("stderr 缺少 [ok]：%s", errOut)
	}
	var st State
	data, _ := os.ReadFile(state)
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.LastPushedCommit != shas[len(shas)-1] {
		t.Errorf("last_pushed_commit=%s", st.LastPushedCommit)
	}
	if st.LastRange == nil || st.LastRange.From != emptyTree || st.LastRange.Commits != 3 {
		t.Errorf("last_range 不对：%+v", st.LastRange)
	}
	if len(st.History) != 1 {
		t.Errorf("history 长度=%d, want 1", len(st.History))
	}
}

func TestSameCommitNotPushedTwice(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL}
	args := []string{"--repo", repo, "--provider", "heuristic", "--state-file", state}
	code, _, errOut := runCLI(t, args, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Fatalf("首次应推送一次")
	}
	code, _, errOut = runCLI(t, args, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Errorf("同一 commit 不应重复推送")
	}
	if !strings.Contains(errOut, "已经推送过") {
		t.Errorf("stderr 应提示已经推送过：%s", errOut)
	}
}

func TestExplicitFromStillDeduped(t *testing.T) {
	repo, shas := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL}
	args := []string{"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--to", shas[len(shas)-1]}
	if code, _, errOut := runCLI(t, args, env); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Fatalf("首次应推送一次")
	}
	code, _, errOut := runCLI(t, args, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Errorf("显式区间同一 commit 也不应重复推送")
	}
	if !strings.Contains(errOut, "已经推送过") {
		t.Errorf("stderr 应提示已经推送过：%s", errOut)
	}
}

func TestForceRepushes(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL}
	args := []string{"--repo", repo, "--provider", "heuristic", "--state-file", state, "--from", "EMPTY"}
	if code, _, errOut := runCLI(t, args, env); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Fatalf("首次应推送一次")
	}
	code, _, errOut := runCLI(t, append(args, "--force"), env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 2 {
		t.Errorf("--force 应重推，请求数=%d", len(srv.requests()))
	}
}

func TestFailureDoesNotUpdateStateThenRetrySucceeds(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	var mu sync.Mutex
	calls := 0
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n <= 2 {
			return 200, map[string]any{"errcode": 93000, "errmsg": "invalid webhook url"}
		}
		return 200, map[string]any{"errcode": 0, "errmsg": "ok"}
	}, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL}
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--retries", "3", "--retry-delay", "0",
	}, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 3 {
		t.Errorf("请求数=%d, want 3", len(srv.requests()))
	}
	if !strings.Contains(errOut, "第 1/3 次") || !strings.Contains(errOut, "第 2/3 次") {
		t.Errorf("stderr 应记录重试：%s", errOut)
	}
	if _, err := os.Stat(state); err != nil {
		t.Errorf("最终成功后应写状态文件：%v", err)
	}
}

func TestAllRetriesFailKeepsStateAndNextRunRetries(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	fail := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 200, map[string]any{"errcode": 93000, "errmsg": "invalid"}
	}, 0)
	args := []string{"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--retries", "2", "--retry-delay", "0"}
	code, _, errOut := runCLI(t, args, map[string]string{"WECOM_WEBHOOK": fail.URL})
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%s", code, errOut)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("推送失败不应更新状态")
	}
	if !strings.Contains(errOut, "企业微信推送失败") {
		t.Errorf("stderr 应提示推送失败：%s", errOut)
	}

	ok := newMockServer(t, okWecomResponder, 0)
	code, _, errOut = runCLI(t, args, map[string]string{"WECOM_WEBHOOK": ok.URL})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(ok.requests()) != 1 {
		t.Errorf("重试应推送一次")
	}
	if _, err := os.Stat(state); err != nil {
		t.Errorf("成功后应写状态文件：%v", err)
	}
}

func TestHTTPErrorIsFailure(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 500, map[string]any{"errcode": 500, "errmsg": "server error"}
	}, 0)
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--retries", "1",
	}, map[string]string{"WECOM_WEBHOOK": srv.URL})
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%s", code, errOut)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("失败不应写状态文件")
	}
}

func TestPushReadTimeoutIsFailureNotCrash(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 800*time.Millisecond)
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--retries", "2", "--retry-delay", "0", "--timeout", "0.2",
	}, map[string]string{"WECOM_WEBHOOK": srv.URL})
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "企业微信推送失败") || strings.Contains(errOut, "panic") {
		t.Errorf("超时应作为普通失败处理：%s", errOut)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("超时失败不应写状态文件")
	}
}

func TestMissingWebhookIsConfigError(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state, "--from", "EMPTY",
	}, nil)
	if code != 2 {
		t.Fatalf("exit=%d, want 2; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "WECOM_WEBHOOK") {
		t.Errorf("stderr 应提示 WECOM_WEBHOOK：%s", errOut)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("缺少 webhook 不应写状态文件")
	}
}

func TestConcurrentProcessesPushOnlyOnce(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 600*time.Millisecond)
	env := cleanEnv(map[string]string{"WECOM_WEBHOOK": srv.URL})
	args := []string{"--repo", repo, "--provider", "heuristic", "--state-file", state, "--from", "EMPTY"}
	procs := make([]*exec.Cmd, 2)
	outs := make([]bytes.Buffer, 2)
	errs := make([]bytes.Buffer, 2)
	for i := range procs {
		procs[i] = exec.Command(binPath, args...)
		procs[i].Env = env
		procs[i].Stdout = &outs[i]
		procs[i].Stderr = &errs[i]
		if err := procs[i].Start(); err != nil {
			t.Fatalf("启动失败：%v", err)
		}
	}
	for i := range procs {
		if err := procs[i].Wait(); err != nil {
			t.Errorf("进程 %d 失败：%v\n%s", i, err, errs[i].String())
		}
	}
	if len(srv.requests()) != 1 {
		t.Errorf("并发触发应只推送一次，实际 %d 次", len(srv.requests()))
	}
	combined := errs[0].String() + errs[1].String()
	if !strings.Contains(combined, "跳过") {
		t.Errorf("后到的进程应提示跳过：%s", combined)
	}
}

func TestOlderCommitThanLastPushedIsSkipped(t *testing.T) {
	repo, shas := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	env := map[string]string{"WECOM_WEBHOOK": srv.URL}
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--to", shas[len(shas)-1],
	}, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state, "--to", shas[2],
	}, env)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if len(srv.requests()) != 1 {
		t.Errorf("早于上次已推送的 commit 不应重推")
	}
	if !strings.Contains(errOut, "已经推送过") {
		t.Errorf("stderr 应提示已经推送过：%s", errOut)
	}
}

func TestWebhookKeyMaskedInLogs(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--provider", "heuristic", "--state-file", state,
		"--from", "EMPTY", "--retries", "1", "--retry-delay", "0",
	}, map[string]string{"WECOM_WEBHOOK": "http://127.0.0.1:1/cgi-bin/webhook/send?key=SECRET123"})
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%s", code, errOut)
	}
	if strings.Contains(errOut, "SECRET123") {
		t.Errorf("日志泄露了 webhook key：%s", errOut)
	}
	if !strings.Contains(errOut, "key=***") {
		t.Errorf("日志应显示 key=***：%s", errOut)
	}
}

// --------------------------------------------------------------------------- //
// 5. @ 人 & 4096 字节截断
// --------------------------------------------------------------------------- //

func TestMentionsFromCLIAndEnv(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	srv := newMockServer(t, okWecomResponder, 0)
	code, _, errOut := runCLI(t, []string{
		"--repo", repo, "--from", "EMPTY", "--provider", "heuristic",
		"--state-file", state, "--mentions", "alice,bob", "--mentions", "carol",
	}, map[string]string{"WECOM_WEBHOOK": srv.URL, "WECOM_MENTIONS": "bob,dave"})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	content := wecomContent(t, srv.requests()[0])
	if !strings.HasSuffix(content, "<@alice> <@bob> <@carol> <@dave>") {
		t.Errorf("mentions 不对：%q", content[len(content)-80:])
	}
}

func TestDryRunIncludesMentions(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--mentions", "alice",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.HasSuffix(strings.TrimRight(out, "\n"), "<@alice>") {
		t.Errorf("干跑输出应以 <@alice> 结尾：%q", out[len(out)-40:])
	}
}

func TestMessageTruncatedWithinMaxBytesAndMentionsKept(t *testing.T) {
	repo := initRepo(t)
	for i := 0; i < 40; i++ {
		commitFile(t, repo, fmt.Sprintf("pkg/file%d.txt", i), fmt.Sprintf("%d", i),
			fmt.Sprintf("feat(mod): 这是一个比较长的功能描述用于测试截断逻辑第%d项", i))
	}
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic",
		"--max-bytes", "600", "--mentions", "alice,bob",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	msg := strings.TrimRight(out, "\n")
	if len(msg) > 600 {
		t.Errorf("消息超过 600 字节：%d", len(msg))
	}
	if !utf8.ValidString(msg) {
		t.Errorf("截断后不是合法 UTF-8")
	}
	if !strings.Contains(msg, "已截断") {
		t.Errorf("应包含截断提示：\n%s", msg)
	}
	if !strings.HasSuffix(msg, "<@alice> <@bob>") {
		t.Errorf("截断后仍应保留 mentions：%q", msg[len(msg)-40:])
	}
	if !strings.Contains(msg, "**✨ 新功能**") {
		t.Errorf("应保留标题段：\n%s", msg)
	}
}

func TestMaxBytesClampedToWecomHardLimit(t *testing.T) {
	repo, _ := sampleRepo(t)
	code, out, errOut := runCLI(t, []string{
		"dry-run", "--repo", repo, "--from", "EMPTY", "--provider", "heuristic", "--max-bytes", "99999",
	}, nil)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "4096") {
		t.Errorf("应提示调整到 4096：%s", errOut)
	}
	if len(strings.TrimRight(out, "\n")) > 4096 {
		t.Errorf("消息超过 4096 字节")
	}
}

func TestFitMessageUnit(t *testing.T) {
	var b strings.Builder
	b.WriteString("## 标题\n")
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&b, "- 功能点 %d：中文内容\n", i)
	}
	msg := fitMessage(b.String(), []string{"u1", "u2"}, 4096)
	if len(msg) > 4096 {
		t.Errorf("超过 4096 字节：%d", len(msg))
	}
	if !strings.HasSuffix(msg, "\n\n<@u1> <@u2>") {
		t.Errorf("应以 mentions 结尾")
	}
	if !strings.Contains(msg, "已截断") {
		t.Errorf("应包含截断提示")
	}
	if !utf8.ValidString(msg) {
		t.Errorf("应为合法 UTF-8")
	}
	small := "## 标题\n- 一条\n"
	if got := fitMessage(small, []string{"u1"}, 4096); got != small+"\n\n<@u1>" {
		t.Errorf("未超长时应原样追加 mentions：%q", got)
	}
	if got := fitMessage(small, nil, 4096); got != small {
		t.Errorf("无 mentions 时不应改动：%q", got)
	}
}

// --------------------------------------------------------------------------- //
// 6. 大模型调用（本地 mock）
// --------------------------------------------------------------------------- //

func anthropicResponder(text string) responderFunc {
	return func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 200, map[string]any{
			"id":          "msg_test",
			"type":        "message",
			"role":        "assistant",
			"content":     []map[string]any{{"type": "text", "text": text}},
			"stop_reason": "end_turn",
		}
	}
}

func TestAnthropicCallAndJSONRender(t *testing.T) {
	repo, _ := sampleRepo(t)
	aiJSON := map[string]any{
		"summary":      "本次发版上线搜索高亮与稳定性修复。",
		"features":     []string{"搜索关键词高亮显示"},
		"improvements": []string{"索引加载速度提升"},
		"fixes":        []string{"修复搜索结果分页越界"},
		"scope":        []string{"search-chat/go：搜索核心逻辑"},
	}
	text, _ := json.Marshal(aiJSON)
	srv := newMockServer(t, anthropicResponder("```json\n"+string(text)+"\n```"), 0)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY"}, map[string]string{
		"ANTHROPIC_API_KEY":  "test-key",
		"ANTHROPIC_BASE_URL": srv.URL,
		"ANTHROPIC_MODEL":    "claude-test-model",
	})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("模型请求数=%d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Path != "/v1/messages" {
		t.Errorf("path=%s", req.Path)
	}
	if req.JSON["model"] != "claude-test-model" {
		t.Errorf("model=%v", req.JSON["model"])
	}
	if req.Header.Get("x-api-key") != "test-key" {
		t.Errorf("x-api-key 不对")
	}
	if req.Header.Get("anthropic-version") == "" {
		t.Errorf("缺少 anthropic-version")
	}
	msgs, _ := req.JSON["messages"].([]any)
	prompt := ""
	if len(msgs) > 0 {
		if m, ok := msgs[0].(map[string]any); ok {
			prompt, _ = m["content"].(string)
		}
	}
	for _, want := range []string{"新增关键词高亮", "修复分页越界", "search-chat/go/search.go", "diff 摘要"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt 缺少 %q", want)
		}
	}
	if strings.Contains(prompt, "更新依赖") {
		t.Errorf("噪音提交不应传给模型")
	}
	for _, want := range []string{
		"摘要：本次发版上线搜索高亮与稳定性修复。",
		"- 搜索关键词高亮显示", "- 索引加载速度提升", "- 修复搜索结果分页越界", "- search-chat/go：搜索核心逻辑",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "新增关键词高亮") {
		t.Errorf("使用模型结果时不应再直接使用 commit 标题：\n%s", out)
	}
}

func TestAnthropicFailureFallsBackToHeuristic(t *testing.T) {
	repo, _ := sampleRepo(t)
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 500, map[string]any{"error": map[string]any{"message": "boom"}}
	}, 0)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY"}, map[string]string{
		"ANTHROPIC_API_KEY":           "test-key",
		"ANTHROPIC_BASE_URL":          srv.URL,
		"RELEASE_SUMMARY_RETRY_DELAY": "0",
	})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "降级为规则分类") {
		t.Errorf("stderr 应提示降级：%s", errOut)
	}
	if !strings.Contains(out, "新增关键词高亮") {
		t.Errorf("降级后应输出规则分类结果：\n%s", out)
	}
	if len(srv.requests()) != 2 {
		t.Errorf("模型调用应重试 2 次，实际 %d", len(srv.requests()))
	}
}

func TestAnthropicFailureNoFallbackFails(t *testing.T) {
	repo, _ := sampleRepo(t)
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 500, map[string]any{"error": "boom"}
	}, 0)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--no-fallback"}, map[string]string{
		"ANTHROPIC_API_KEY":           "test-key",
		"ANTHROPIC_BASE_URL":          srv.URL,
		"RELEASE_SUMMARY_RETRY_DELAY": "0",
	})
	if code != 1 {
		t.Fatalf("exit=%d, want 1; stderr=%s", code, errOut)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("不应输出消息：%q", out)
	}
}

func TestAnthropicReadTimeoutFallsBack(t *testing.T) {
	repo, _ := sampleRepo(t)
	srv := newMockServer(t, anthropicResponder("{}"), 800*time.Millisecond)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY", "--llm-timeout", "0.2"}, map[string]string{
		"ANTHROPIC_API_KEY":           "test-key",
		"ANTHROPIC_BASE_URL":          srv.URL,
		"RELEASE_SUMMARY_RETRY_DELAY": "0",
	})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "降级为规则分类") || strings.Contains(errOut, "panic") {
		t.Errorf("超时应降级为规则分类：%s", errOut)
	}
	if !strings.Contains(out, "新增关键词高亮") {
		t.Errorf("降级后应输出规则分类结果：\n%s", out)
	}
}

func TestOpenAICompatibleProvider(t *testing.T) {
	repo, _ := sampleRepo(t)
	aiJSON := map[string]any{
		"summary": "", "features": []string{"OpenAI 风格的新功能"}, "improvements": []string{},
		"fixes": []string{"OpenAI 风格修复"}, "scope": []string{},
	}
	text, _ := json.Marshal(aiJSON)
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		return 200, map[string]any{"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": string(text)}}}}
	}, 0)
	code, out, errOut := runCLI(t, []string{"dry-run", "--repo", repo, "--from", "EMPTY"}, map[string]string{
		"RELEASE_SUMMARY_PROVIDER": "openai",
		"LLM_API_KEY":              "sk-test",
		"LLM_BASE_URL":             srv.URL + "/v1",
		"LLM_MODEL":                "my-model",
	})
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	req := srv.requests()[0]
	if req.Path != "/v1/chat/completions" {
		t.Errorf("path=%s", req.Path)
	}
	if req.JSON["model"] != "my-model" {
		t.Errorf("model=%v", req.JSON["model"])
	}
	if req.Header.Get("Authorization") != "Bearer sk-test" {
		t.Errorf("Authorization 不对：%s", req.Header.Get("Authorization"))
	}
	if !strings.Contains(out, "- OpenAI 风格的新功能") || !strings.Contains(out, "- OpenAI 风格修复") {
		t.Errorf("应输出 OpenAI 结果：\n%s", out)
	}
	if !strings.Contains(out, "- search-chat（") {
		t.Errorf("scope 为空时应自动用规则补上模块信息：\n%s", out)
	}
}

func TestNoAPIKeyNonDryRunIsConfigError(t *testing.T) {
	repo, _ := sampleRepo(t)
	state := filepath.Join(filepath.Dir(repo), "state.json")
	code, _, errOut := runCLI(t, []string{"--repo", repo, "--from", "EMPTY", "--state-file", state},
		map[string]string{"WECOM_WEBHOOK": "http://127.0.0.1:1/hook"})
	if code != 2 {
		t.Fatalf("exit=%d, want 2; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "API Key") {
		t.Errorf("stderr 应提示 API Key：%s", errOut)
	}
}

func TestParseSummaryJSONVariants(t *testing.T) {
	data, err := parseSummaryJSON(`{"features": ["a", " ", {"title": "b"}], "fixes": "c", "scope": null}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(data.Features, ",") != "a,b" {
		t.Errorf("features=%v", data.Features)
	}
	if strings.Join(data.Fixes, ",") != "c" {
		t.Errorf("fixes=%v", data.Fixes)
	}
	if len(data.Scope) != 0 {
		t.Errorf("scope=%v", data.Scope)
	}
	data2, err := parseSummaryJSON(`前面有废话 {"summary": "s", "features": ["x"]} 后面也有`)
	if err != nil || data2.Summary != "s" || len(data2.Features) != 1 {
		t.Errorf("解析失败：%+v err=%v", data2, err)
	}
	if _, err := parseSummaryJSON("not json at all"); err == nil {
		t.Errorf("非法 JSON 应报错")
	}
}

// --------------------------------------------------------------------------- //
// 7. PR/MR 信息
// --------------------------------------------------------------------------- //

func TestGitHubPRFetch(t *testing.T) {
	repo, shas := sampleRepo(t)
	_ = repo
	var mu sync.Mutex
	authSeen := []string{}
	srv := newMockServer(t, func(method, path string, body map[string]any, h http.Header) (int, any) {
		mu.Lock()
		authSeen = append(authSeen, h.Get("Authorization"))
		mu.Unlock()
		if strings.Contains(path, "/pulls") {
			return 200, []map[string]any{{
				"number":   42,
				"title":    "搜索高亮与分页修复",
				"body":     "新增关键词高亮，修复分页越界问题",
				"html_url": "https://github.com/o/r/pull/42",
				"user":     map[string]any{"login": "alice"},
			}}
		}
		return 404, map[string]any{}
	}, 0)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "ghp_test")
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITEA_URL", "")
	t.Setenv("GITEA_SERVER_URL", "")
	t.Setenv("GITEA_TOKEN", "")
	t.Setenv("CI_PROJECT_ID", "")
	commits := []Commit{
		{Sha: shas[0], Author: "T", Subject: "feat: x"},
		{Sha: shas[1], Author: "T", Subject: "fix: y"},
	}
	prs := fetchPRs(commits, 5*time.Second)
	if len(prs) != 1 {
		t.Fatalf("PR 数=%d, want 1", len(prs))
	}
	if prs[0].ID != "#42" || prs[0].Title != "搜索高亮与分页修复" || prs[0].Author != "alice" {
		t.Errorf("PR 内容不对：%+v", prs[0])
	}
	if len(authSeen) == 0 || authSeen[0] != "Bearer ghp_test" {
		t.Errorf("Authorization 不对：%v", authSeen)
	}
}

func TestMergeMessageFallbackPRExtraction(t *testing.T) {
	commits := []Commit{
		{Sha: strings.Repeat("a", 40), Parents: []string{"p1", "p2"}, Subject: "Merge pull request #7 from o/feat-x", Body: "feat: 新功能 X\n\n详细说明"},
		{Sha: strings.Repeat("b", 40), Parents: []string{"p1", "p2"}, Subject: "Merge pull request '新功能 Y' (#8) from o/feat-y into main"},
	}
	prs := prFromMergeMessages(commits)
	if len(prs) != 2 {
		t.Fatalf("PR 数=%d, want 2", len(prs))
	}
	if prs[0].ID != "#7" || prs[0].Title != "feat: 新功能 X" {
		t.Errorf("GitHub merge 解析不对：%+v", prs[0])
	}
	if prs[1].ID != "#8" || prs[1].Title != "新功能 Y" {
		t.Errorf("Gitea merge 解析不对：%+v", prs[1])
	}
}

// --------------------------------------------------------------------------- //
// 8. 单元测试：时间 / 分类 / 脱敏
// --------------------------------------------------------------------------- //

func TestFormatTimeShanghai(t *testing.T) {
	loc := resolveTZ("Asia/Shanghai")
	ts := time.Date(2026, 12, 25, 14, 30, 0, 0, loc)
	if got := formatTime(ts); got != "2026-12-25 14:30 (UTC+08:00)" {
		t.Errorf("formatTime=%q", got)
	}
}

func TestClassifyCommit(t *testing.T) {
	cases := map[string]string{
		"feat(search): 新增": "features",
		"fix: 修复":          "fixes",
		"perf: 优化":         "improvements",
		"修复登录问题":           "fixes",
		"新增导出功能":           "features",
		"优化列表加载":           "improvements",
	}
	for subject, want := range cases {
		if got := classifyCommit(subject); got != want {
			t.Errorf("classifyCommit(%q)=%q, want %q", subject, got, want)
		}
	}
}

func TestMaskWebhook(t *testing.T) {
	masked := maskWebhook("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc123&debug=1")
	if strings.Contains(masked, "abc123") {
		t.Errorf("未脱敏：%s", masked)
	}
	if !strings.Contains(masked, "key=***") {
		t.Errorf("应显示 key=***：%s", masked)
	}
}

func TestSplitList(t *testing.T) {
	got := splitList("alice, bob，carol\n dave ")
	want := []string{"alice", "bob", "carol", "dave"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("splitList=%v, want %v", got, want)
	}
	if len(splitList("")) != 0 || len(splitList("  ")) != 0 {
		t.Errorf("空输入应返回空列表")
	}
}
