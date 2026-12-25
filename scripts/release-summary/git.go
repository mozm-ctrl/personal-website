package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type gitError struct{ msg string }

func (e *gitError) Error() string { return e.msg }

// cleanGitEnv 去掉会把 git 子进程指向别的仓库的环境变量，统一用 -C 指定仓库。
func cleanGitEnv() []string {
	drop := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_INDEX_FILE":                   true,
		"GIT_PREFIX":                       true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_COMMON_DIR":                   true,
	}
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[name] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func runGit(repo string, args ...string) (string, string, error) {
	// core.quotepath=false：中文/非 ASCII 路径原样输出，不转义加引号
	full := append([]string{"-C", repo, "-c", "core.quotepath=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = cleanGitEnv()
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func git(repo string, args ...string) (string, error) {
	out, errOut, err := runGit(repo, args...)
	if err != nil {
		return "", &gitError{fmt.Sprintf("git %s 失败：%s", strings.Join(args, " "), strings.TrimSpace(errOut))}
	}
	return out, nil
}

func gitNoCheck(repo string, args ...string) string {
	out, _, err := runGit(repo, args...)
	if err != nil {
		return ""
	}
	return out
}

func ensureGitRepo(repo string) error {
	info, err := os.Stat(repo)
	if err != nil || !info.IsDir() {
		return cfgErr("仓库目录不存在：%s", repo)
	}
	if _, _, err := runGit(repo, "rev-parse", "--git-dir"); err != nil {
		return cfgErr("%s 不是有效的 Git 仓库", repo)
	}
	return nil
}

func resolveCommit(repo, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false
	}
	u := strings.ToUpper(ref)
	if u == "EMPTY" || u == "EMPTY_TREE" {
		return emptyTree, true
	}
	out, _, err := runGit(repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(out)
	return s, s != ""
}

func isAncestor(repo, ancestor, descendant string) bool {
	if ancestor == emptyTree {
		return true
	}
	_, _, err := runGit(repo, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// Commit 是一次提交。
type Commit struct {
	Sha     string   `json:"sha"`
	Author  string   `json:"author"`
	Email   string   `json:"email"`
	Date    string   `json:"date"`
	Parents []string `json:"parents"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
}

func (c Commit) isMerge() bool { return len(c.Parents) > 1 }

func collectCommits(repo, fromSha, toSha string) ([]Commit, error) {
	format := "--format=%H%x1f%an%x1f%ae%x1f%aI%x1f%P%x1f%s%x1f%b%x1e"
	out, err := git(repo, "log", "--reverse", format, fromSha+".."+toSha)
	if err != nil {
		return nil, err
	}
	commits := make([]Commit, 0)
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.Trim(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 7)
		if len(parts) < 7 {
			continue
		}
		var parents []string
		if p := strings.TrimSpace(parts[4]); p != "" {
			parents = strings.Fields(p)
		}
		commits = append(commits, Commit{
			Sha:     strings.TrimSpace(parts[0]),
			Author:  strings.TrimSpace(parts[1]),
			Email:   strings.TrimSpace(parts[2]),
			Date:    strings.TrimSpace(parts[3]),
			Parents: parents,
			Subject: strings.TrimSpace(parts[5]),
			Body:    strings.TrimSpace(parts[6]),
		})
	}
	return commits, nil
}

// compileNoise 返回 nil 表示关闭噪音过滤。
func compileNoise(cfg *Config) ([]*regexp.Regexp, error) {
	if cfg.NoNoiseFilter {
		return nil, nil
	}
	compiled := make([]*regexp.Regexp, 0, len(cfg.NoisePatterns))
	for _, pattern := range cfg.NoisePatterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, cfgErr("噪音过滤正则无效 %q：%v", pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

func isNoise(c Commit, patterns []*regexp.Regexp, includeMerges bool) bool {
	if patterns == nil {
		return false
	}
	if c.isMerge() && !includeMerges {
		return true
	}
	for _, p := range patterns {
		if p.MatchString(c.Subject) {
			return true
		}
	}
	return false
}

// NumStat 是单个文件的改动行数。
type NumStat struct {
	Path    string
	Added   int
	Deleted int
}

// ModuleStat 是按顶层目录汇总的改动。
type ModuleStat struct {
	Files   int `json:"files"`
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
}

// Stats 是区间内的改动统计。
type Stats struct {
	Files      int
	Insertions int
	Deletions  int
	ByModule   map[string]*ModuleStat
	Numstat    []NumStat
	FileList   []string
}

func collectStats(repo, fromSha, toSha string) (Stats, error) {
	st := Stats{ByModule: map[string]*ModuleStat{}}
	out, err := git(repo, "diff", "--numstat", "--no-renames", fromSha, toSha)
	if err != nil {
		return st, err
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		added := atoiOrZero(parts[0])
		deleted := atoiOrZero(parts[1])
		path := parts[2]
		st.Files++
		st.Insertions += added
		st.Deletions += deleted
		st.Numstat = append(st.Numstat, NumStat{Path: path, Added: added, Deleted: deleted})
		if len(st.FileList) < 200 {
			st.FileList = append(st.FileList, path)
		}
		module := "(根目录)"
		if i := strings.Index(path, "/"); i >= 0 {
			module = path[:i]
		}
		m := st.ByModule[module]
		if m == nil {
			m = &ModuleStat{}
			st.ByModule[module] = m
		}
		m.Files++
		m.Added += added
		m.Deleted += deleted
	}
	return st, nil
}

func collectDiff(repo, fromSha, toSha string, limit int) string {
	diff, err := git(repo, "diff", "--unified=1", "--no-color", fromSha, toSha)
	if err != nil {
		return ""
	}
	runes := []rune(diff)
	if len(runes) <= limit {
		return diff
	}
	cut := string(runes[:limit])
	if i := strings.LastIndex(cut, "\n"); i > 0 {
		cut = cut[:i]
	}
	return cut + "\n…（diff 已截断）"
}

func sortedModuleNames(st Stats) []string {
	names := make([]string, 0, len(st.ByModule))
	for n := range st.ByModule {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		mi, mj := st.ByModule[names[i]], st.ByModule[names[j]]
		if mi.Files != mj.Files {
			return mi.Files > mj.Files
		}
		return names[i] < names[j]
	})
	return names
}

func atoiOrZero(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// gitStatText 生成给模型看的改动统计（按模块名排序，保证输出稳定）。
func gitStatText(st Stats) string {
	if st.Files == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d 个文件改动，+%d / -%d；按模块：{", st.Files, st.Insertions, st.Deletions)
	for i, name := range sortedModuleNames(st) {
		if i > 0 {
			b.WriteString(", ")
		}
		m := st.ByModule[name]
		key, _ := jsonMarshalString(name)
		fmt.Fprintf(&b, "%s: {\"files\": %d, \"added\": %d, \"deleted\": %d}", key, m.Files, m.Added, m.Deleted)
	}
	b.WriteString("}")
	return b.String()
}

func previousTag(repo, toSha string) string {
	tag := strings.TrimSpace(gitNoCheck(repo, "describe", "--tags", "--abbrev=0", toSha))
	if tag == "" {
		return ""
	}
	if tagSha, ok := resolveCommit(repo, tag); ok && tagSha == toSha {
		parent, ok := resolveCommit(repo, toSha+"^")
		if !ok {
			return ""
		}
		tag = strings.TrimSpace(gitNoCheck(repo, "describe", "--tags", "--abbrev=0", parent))
		if tag == "" {
			return ""
		}
		if tagSha, ok := resolveCommit(repo, tag); ok && tagSha != toSha {
			return tagSha
		}
		return ""
	}
	if tagSha, ok := resolveCommit(repo, tag); ok && tagSha != toSha {
		return tagSha
	}
	return ""
}

func windowStart(repo, toSha string, maxCommits int) string {
	out := gitNoCheck(repo, "rev-list", fmt.Sprintf("--max-count=%d", maxCommits), toSha)
	shas := make([]string, 0)
	for _, l := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(l); s != "" {
			shas = append(shas, s)
		}
	}
	if len(shas) == 0 || len(shas) < maxCommits {
		return emptyTree
	}
	if parent, ok := resolveCommit(repo, shas[len(shas)-1]+"^"); ok {
		return parent
	}
	return emptyTree
}

// resolveRange 返回 (fromSha, toSha, reason)。reason ∈ explicit/state/fallback/tag/window/empty/already。
func resolveRange(cfg *Config, st State) (string, string, string, error) {
	repo := cfg.Repo
	toSha, ok := resolveCommit(repo, cfg.ToRef)
	if !ok {
		return "", "", "", cfgErr("无法解析 --to / RELEASE_SUMMARY_TO：%q", cfg.ToRef)
	}

	if cfg.FromRef != "" {
		fromSha, ok := resolveCommit(repo, cfg.FromRef)
		if !ok {
			return "", "", "", cfgErr("无法解析 --from / RELEASE_SUMMARY_FROM：%q", cfg.FromRef)
		}
		if fromSha == toSha {
			return fromSha, toSha, "empty", nil
		}
		if !isAncestor(repo, fromSha, toSha) {
			return "", "", "", cfgErr("--from %s 不是 --to %s 的祖先提交，无法计算区间", cfg.FromRef, cfg.ToRef)
		}
		return fromSha, toSha, "explicit", nil
	}

	last := st.LastPushedCommit
	if !cfg.Force && last != "" {
		// 先做纯字符串比较：即使 git 解析偶发失败也不会误判为未推送
		if last == toSha {
			return "", toSha, "already", nil
		}
		if _, ok := resolveCommit(repo, last); ok && isAncestor(repo, toSha, last) {
			return "", toSha, "already", nil
		}
	}

	lastValid := false
	if last != "" {
		_, lastValid = resolveCommit(repo, last)
	}
	if lastValid && last != toSha && isAncestor(repo, last, toSha) {
		return last, toSha, "state", nil
	}

	if fb := cfg.FallbackFrom; fb != "" && !isZeroSha(fb) {
		if fbSha, ok := resolveCommit(repo, fb); ok && fbSha != toSha && isAncestor(repo, fbSha, toSha) {
			return fbSha, toSha, "fallback", nil
		}
	}

	if tagSha := previousTag(repo, toSha); tagSha != "" && isAncestor(repo, tagSha, toSha) {
		return tagSha, toSha, "tag", nil
	}

	return windowStart(repo, toSha, cfg.MaxCommits), toSha, "window", nil
}
