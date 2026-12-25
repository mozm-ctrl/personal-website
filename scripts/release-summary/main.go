package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	emptyTree             = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	wecomHardLimit        = 4096
	defaultMaxBytes       = 4000
	defaultAnthropicModel = "claude-sonnet-5-6"
	defaultProvider       = "auto"
)

var defaultNoisePatterns = []string{
	`^Merge\b`,
	`^chore(\([^)]*\))?!?:`,
	`^docs(\([^)]*\))?!?:`,
	`^ci(\([^)]*\))?!?:`,
	`^build(\([^)]*\))?!?:`,
	`^style(\([^)]*\))?!?:`,
	`^test(\([^)]*\))?!?:`,
}

type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

func cfgErr(format string, a ...any) error { return &configError{fmt.Sprintf(format, a...)} }

func exitCode(err error) int {
	var ce *configError
	if errors.As(err, &ce) {
		return 2
	}
	return 1
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

func envStr(name string) (string, bool) {
	v, ok := os.LookupEnv(name)
	v = strings.TrimSpace(v)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

func envOr(name, def string) string {
	if v, ok := envStr(name); ok {
		return v
	}
	return def
}

func envBool(name string) bool {
	v, ok := envStr(name)
	if !ok {
		return false
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "y", "on":
		return true
	}
	return false
}

func envInt(name string, def int) (int, error) {
	v, ok := envStr(name)
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, cfgErr("环境变量 %s 必须是整数，当前值：%q", name, v)
	}
	return n, nil
}

func envFloat(name string, def float64) (float64, error) {
	v, ok := envStr(name)
	if !ok {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, cfgErr("环境变量 %s 必须是数字，当前值：%q", name, v)
	}
	return f, nil
}

func short(sha string) string {
	if sha == "" {
		return "?"
	}
	if sha == emptyTree {
		return "初始"
	}
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

var zeroShaRe = regexp.MustCompile(`^0+$`)

func isZeroSha(s string) bool { return s != "" && zeroShaRe.MatchString(s) }

// Config 汇总命令行参数与环境变量。
type Config struct {
	Command       string
	Repo          string
	FromRef       string
	ToRef         string
	Branch        string
	FallbackFrom  string
	DryRun        bool
	Force         bool
	Provider      string
	Model         string
	StateFile     string
	NoisePatterns []string
	NoNoiseFilter bool
	IncludeMerges bool
	MaxBytes      int
	Mentions      []string
	Version       string
	Timezone      string
	Retries       int
	RetryDelay    float64
	PushTimeout   float64
	LLMTimeout    float64
	MaxCommits    int
	DiffLimit     int
	OutputFile    string
	NoFallback    bool
	MaxTokens     int
	PRTimeout     float64
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type patternFlags struct {
	patterns []string
	set      bool
}

func (p *patternFlags) String() string { return strings.Join(p.patterns, " | ") }
func (p *patternFlags) Set(v string) error {
	p.patterns = append(p.patterns, v)
	p.set = true
	return nil
}

func splitList(value string) []string {
	if value == "" {
		return nil
	}
	parts := regexp.MustCompile(`[,，\n]`).Split(value, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func loadConfig(args []string) (*Config, error) {
	command := "run"
	if len(args) > 0 {
		switch args[0] {
		case "run", "dry-run", "collect":
			command = args[0]
			args = args[1:]
		}
	}

	fs := flag.NewFlagSet("release-summary", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "用法: release-summary [run|dry-run|collect] [选项]\n\n")
		fmt.Fprintf(os.Stderr, "发版内容 AI 自动总结推送核心脚本（GitHub / GitLab / Gitea 共用）。\n")
		fmt.Fprintf(os.Stderr, "环境变量：WECOM_WEBHOOK、WECOM_MENTIONS、ANTHROPIC_API_KEY、ANTHROPIC_MODEL、\n")
		fmt.Fprintf(os.Stderr, "LLM_API_KEY / LLM_BASE_URL / LLM_MODEL、RELEASE_SUMMARY_* 等，详见 README.md。\n\n")
		fs.PrintDefaults()
	}

	defaultRepo := envOr("RELEASE_SUMMARY_REPO", ".")
	defaultFrom := envOr("RELEASE_SUMMARY_FROM", "")
	defaultTo := envOr("RELEASE_SUMMARY_TO", "HEAD")
	defaultBranch := envOr("RELEASE_SUMMARY_BRANCH", "main")
	defaultFallback := envOr("RELEASE_SUMMARY_FALLBACK_FROM", "")
	defaultDryRun := envBool("RELEASE_SUMMARY_DRY_RUN") || command == "dry-run"
	defaultForce := envBool("RELEASE_SUMMARY_FORCE")
	defaultProvider := envOr("RELEASE_SUMMARY_PROVIDER", defaultProvider)
	defaultModel := envOr("RELEASE_SUMMARY_MODEL", "")
	defaultState := envOr("RELEASE_SUMMARY_STATE_FILE", "")
	defaultNoNoise := envBool("RELEASE_SUMMARY_NO_NOISE_FILTER")
	defaultIncludeMerges := envBool("RELEASE_SUMMARY_INCLUDE_MERGES")
	defaultMaxBytes, err := envInt("RELEASE_SUMMARY_MAX_BYTES", defaultMaxBytes)
	if err != nil {
		return nil, err
	}
	defaultVersion := envOr("RELEASE_SUMMARY_VERSION", "")
	defaultTZ := envOr("RELEASE_SUMMARY_TZ", "Asia/Shanghai")
	defaultRetries, err := envInt("RELEASE_SUMMARY_RETRIES", 3)
	if err != nil {
		return nil, err
	}
	defaultRetryDelay, err := envFloat("RELEASE_SUMMARY_RETRY_DELAY", 1.0)
	if err != nil {
		return nil, err
	}
	defaultPushTimeout, err := envFloat("RELEASE_SUMMARY_PUSH_TIMEOUT", 15.0)
	if err != nil {
		return nil, err
	}
	defaultLLMTimeout, err := envFloat("RELEASE_SUMMARY_LLM_TIMEOUT", 90.0)
	if err != nil {
		return nil, err
	}
	defaultMaxCommits, err := envInt("RELEASE_SUMMARY_MAX_COMMITS", 20)
	if err != nil {
		return nil, err
	}
	defaultDiffLimit, err := envInt("RELEASE_SUMMARY_DIFF_LIMIT", 8000)
	if err != nil {
		return nil, err
	}
	defaultOutputFile := envOr("RELEASE_SUMMARY_OUTPUT_FILE", "")
	defaultNoFallback := envBool("RELEASE_SUMMARY_NO_FALLBACK")
	defaultMaxTokens, err := envInt("RELEASE_SUMMARY_MAX_TOKENS", 1600)
	if err != nil {
		return nil, err
	}
	defaultPRTimeout, err := envFloat("RELEASE_SUMMARY_PR_TIMEOUT", 10.0)
	if err != nil {
		return nil, err
	}

	repo := fs.String("repo", defaultRepo, "Git 仓库路径，默认当前目录")
	fromRef := fs.String("from", defaultFrom, "区间起点（commit / tag），不填则用上次已推送的 commit")
	toRef := fs.String("to", defaultTo, "区间终点，默认 HEAD")
	branch := fs.String("branch", defaultBranch, "分支名（消息展示用），默认 main")
	fallbackFrom := fs.String("fallback-from", defaultFallback, "没有状态记录时的起点（如入口传入的 before sha）")
	dryRun := fs.Bool("dry-run", defaultDryRun, "干跑：打印消息，不推送、不更新记录")
	force := fs.Bool("force", defaultForce, "忽略去重强制重推（干跑时用于预览已推送的提交）")
	provider := fs.String("provider", defaultProvider, "模型提供方：auto | anthropic | openai | heuristic")
	model := fs.String("model", defaultModel, "模型名")
	stateFile := fs.String("state-file", defaultState, "状态文件路径，默认 <repo>/.release-summary-state.json")
	noiseFlags := &patternFlags{}
	fs.Var(noiseFlags, "noise-pattern", "噪音过滤正则（可重复；设置后替换默认列表）")
	noNoiseFilter := fs.Bool("no-noise-filter", defaultNoNoise, "关闭噪音过滤")
	includeMerges := fs.Bool("include-merges", defaultIncludeMerges, "不把 merge commit 当噪音")
	maxBytes := fs.Int("max-bytes", defaultMaxBytes, "消息字节上限，默认 4000，最大 4096")
	mentionsFlag := &stringList{}
	fs.Var(mentionsFlag, "mentions", "@ 的 userid，逗号分隔，可重复")
	version := fs.String("version", defaultVersion, "版本号，默认取 tag 或 v日期-shortsha")
	timezone := fs.String("timezone", defaultTZ, "时区，默认 Asia/Shanghai")
	retries := fs.Int("retries", defaultRetries, "推送重试次数，默认 3")
	retryDelay := fs.Float64("retry-delay", defaultRetryDelay, "重试基础间隔秒数，默认 1")
	pushTimeout := fs.Float64("timeout", defaultPushTimeout, "单次推送超时秒数，默认 15")
	llmTimeout := fs.Float64("llm-timeout", defaultLLMTimeout, "模型调用超时秒数，默认 90")
	maxCommits := fs.Int("max-commits", defaultMaxCommits, "无记录、无 tag 时回溯的提交数，默认 20")
	diffLimit := fs.Int("diff-limit", defaultDiffLimit, "传给模型的 diff 字符上限，默认 8000")
	outputFile := fs.String("output-file", defaultOutputFile, "把渲染后的消息额外写入该文件")
	noFallback := fs.Bool("no-fallback", defaultNoFallback, "模型调用失败时直接报错，不降级为规则分类")
	maxTokens := fs.Int("max-tokens", defaultMaxTokens, "模型最大输出 token 数，默认 1600")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}
		return nil, cfgErr("参数解析失败：%v", err)
	}

	cfg := &Config{
		Command:       command,
		Repo:          "",
		FromRef:       strings.TrimSpace(*fromRef),
		ToRef:         strings.TrimSpace(*toRef),
		Branch:        strings.TrimSpace(*branch),
		FallbackFrom:  strings.TrimSpace(*fallbackFrom),
		DryRun:        *dryRun || command == "dry-run",
		Force:         *force,
		Provider:      strings.TrimSpace(*provider),
		Model:         strings.TrimSpace(*model),
		NoNoiseFilter: *noNoiseFilter,
		IncludeMerges: *includeMerges,
		MaxBytes:      *maxBytes,
		Version:       strings.TrimSpace(*version),
		Timezone:      strings.TrimSpace(*timezone),
		Retries:       *retries,
		RetryDelay:    *retryDelay,
		PushTimeout:   *pushTimeout,
		LLMTimeout:    *llmTimeout,
		MaxCommits:    *maxCommits,
		DiffLimit:     *diffLimit,
		OutputFile:    strings.TrimSpace(*outputFile),
		NoFallback:    *noFallback,
		MaxTokens:     *maxTokens,
		PRTimeout:     defaultPRTimeout,
	}

	repoAbs, err := filepath.Abs(*repo)
	if err != nil {
		return nil, cfgErr("解析 --repo 失败：%v", err)
	}
	cfg.Repo = repoAbs

	if *stateFile != "" {
		abs, err := filepath.Abs(*stateFile)
		if err != nil {
			return nil, cfgErr("解析 --state-file 失败：%v", err)
		}
		cfg.StateFile = abs
	} else {
		cfg.StateFile = filepath.Join(cfg.Repo, ".release-summary-state.json")
	}

	// 噪音过滤规则：--noise-pattern > RELEASE_SUMMARY_NOISE_PATTERNS > 默认
	if noiseFlags.set {
		cfg.NoisePatterns = noiseFlags.patterns
	} else if raw, ok := envStr("RELEASE_SUMMARY_NOISE_PATTERNS"); ok {
		switch strings.ToLower(raw) {
		case "none", "off", "false", "0":
			cfg.NoNoiseFilter = true
		default:
			for _, line := range strings.Split(raw, "\n") {
				if s := strings.TrimSpace(line); s != "" {
					cfg.NoisePatterns = append(cfg.NoisePatterns, s)
				}
			}
		}
	}
	if cfg.NoisePatterns == nil {
		cfg.NoisePatterns = append([]string(nil), defaultNoisePatterns...)
	}

	// @ 人：命令行在前，环境变量 WECOM_MENTIONS 在后，去重保序
	mentions := make([]string, 0)
	for _, item := range *mentionsFlag {
		mentions = append(mentions, splitList(item)...)
	}
	if envMentions, ok := envStr("WECOM_MENTIONS"); ok {
		mentions = append(mentions, splitList(envMentions)...)
	}
	seen := map[string]bool{}
	for _, m := range mentions {
		if !seen[m] {
			seen[m] = true
			cfg.Mentions = append(cfg.Mentions, m)
		}
	}
	if _, ok := envStr("WECOM_MENTION_MOBILES"); ok {
		logf("[warn] 企业微信 markdown 消息不支持按手机号 @（mentioned_mobile_list 仅 text 类型有效），已忽略 WECOM_MENTION_MOBILES。")
	}

	if cfg.MaxBytes <= 0 {
		return nil, cfgErr("--max-bytes 必须为正整数")
	}
	if cfg.MaxBytes > wecomHardLimit {
		logf("[warn] --max-bytes=%d 超过企业微信 4096 字节上限，已调整为 %d", cfg.MaxBytes, wecomHardLimit)
		cfg.MaxBytes = wecomHardLimit
	}
	if cfg.Retries < 1 {
		return nil, cfgErr("--retries 必须 >= 1")
	}
	if cfg.MaxCommits < 1 {
		return nil, cfgErr("--max-commits 必须 >= 1")
	}
	return cfg, nil
}

func resolveProvider(cfg *Config) (string, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" || provider == defaultProvider {
		if _, ok := envStr("ANTHROPIC_API_KEY"); ok {
			return "anthropic", nil
		}
		if _, ok := envStr("LLM_API_KEY"); ok {
			return "openai", nil
		}
		if _, ok := envStr("OPENAI_API_KEY"); ok {
			return "openai", nil
		}
		if cfg.DryRun || cfg.Command == "collect" {
			logf("[warn] 未配置模型 API Key，干跑模式使用规则分类（heuristic）生成总结。")
			return "heuristic", nil
		}
		return "", cfgErr("未配置模型 API Key：请设置 ANTHROPIC_API_KEY（或 RELEASE_SUMMARY_PROVIDER=openai + LLM_API_KEY/LLM_MODEL），干跑可加 --dry-run 使用规则分类。")
	}
	switch provider {
	case "heuristic":
		return provider, nil
	case "anthropic":
		if _, ok := envStr("ANTHROPIC_API_KEY"); !ok {
			return "", cfgErr("LLM_PROVIDER=anthropic 需要设置 ANTHROPIC_API_KEY")
		}
		return provider, nil
	case "openai":
		if _, ok := envStr("LLM_API_KEY"); !ok {
			if _, ok := envStr("OPENAI_API_KEY"); !ok {
				return "", cfgErr("LLM_PROVIDER=openai 需要设置 LLM_API_KEY 或 OPENAI_API_KEY")
			}
		}
		return provider, nil
	}
	return "", cfgErr("不支持的 LLM_PROVIDER：%s", cfg.Provider)
}

func run(cfg *Config) error {
	repo := cfg.Repo
	if err := ensureGitRepo(repo); err != nil {
		return err
	}

	state := loadState(cfg.StateFile)
	fromSha, toSha, reason, err := resolveRange(cfg, state)
	if err != nil {
		return err
	}
	if reason == "explicit" && cfg.Command == "run" && !cfg.DryRun && !cfg.Force {
		// 显式区间也要去重，且在调用模型之前判断；干跑 / collect 允许查看历史区间
		if isAlreadyPushed(repo, state, toSha) {
			reason = "already"
		}
	}
	switch reason {
	case "already":
		logf("[skip] commit %s 已经推送过（上次已推送：%s），跳过。如需强制重推请加 --force。", short(toSha), short(state.LastPushedCommit))
		return nil
	case "empty":
		logf("[skip] 区间为空（%s == %s），没有新提交。", short(fromSha), short(toSha))
		return nil
	}
	if fromSha == "" {
		logf("[skip] 区间为空，没有新提交。")
		return nil
	}

	allCommits, err := collectCommits(repo, fromSha, toSha)
	if err != nil {
		return err
	}
	patterns, err := compileNoise(cfg)
	if err != nil {
		return err
	}
	commits := make([]Commit, 0, len(allCommits))
	for _, c := range allCommits {
		if !isNoise(c, patterns, cfg.IncludeMerges) {
			commits = append(commits, c)
		}
	}
	noiseCount := len(allCommits) - len(commits)

	if cfg.Command == "collect" {
		stats, err := collectStats(repo, fromSha, toSha)
		if err != nil {
			return err
		}
		payload := map[string]any{
			"from":             fromSha,
			"to":               toSha,
			"reason":           reason,
			"all_commits":      allCommits,
			"filtered_commits": commits,
			"noise_count":      noiseCount,
			"stats": map[string]any{
				"files":      stats.Files,
				"insertions": stats.Insertions,
				"deletions":  stats.Deletions,
				"by_module":  stats.ByModule,
			},
		}
		out, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(out))
		return nil
	}

	if len(commits) == 0 {
		logf("[skip] 区间 %s..%s 内共 %d 个提交，全部被噪音规则过滤，没有需要总结的内容，不推送。", short(fromSha), short(toSha), len(allCommits))
		return nil
	}

	stats, err := collectStats(repo, fromSha, toSha)
	if err != nil {
		return err
	}
	prs := fetchPRs(allCommits, time.Duration(cfg.PRTimeout*float64(time.Second)))

	loc := resolveTZ(cfg.Timezone)
	now := time.Now().In(loc)
	version := resolveVersion(cfg, toSha, now)
	timeText := formatTime(now)

	provider, err := resolveProvider(cfg)
	if err != nil {
		return err
	}

	var summary Summary
	if provider == "heuristic" {
		summary = heuristicSummary(commits, stats)
	} else {
		metaText := fmt.Sprintf(
			"版本：%s\n分支：%s\n时间：%s\n区间：%s → %s，共 %d 个有效提交（另有 %d 个噪音提交已过滤）",
			version, cfg.Branch, timeText, short(fromSha), short(toSha), len(commits), noiseCount,
		)
		diffText := collectDiff(repo, fromSha, toSha, cfg.DiffLimit)
		prompt := buildPrompt(metaText, commits, stats, diffText, prs)
		raw, llmErr := generateWithLLM(cfg, provider, prompt)
		if llmErr == nil {
			var parseErr error
			summary, parseErr = parseSummaryJSON(raw)
			if parseErr != nil {
				llmErr = parseErr
			}
		}
		if llmErr != nil {
			if cfg.NoFallback {
				return llmErr
			}
			logf("[warn] 模型生成总结失败（%s），降级为规则分类（heuristic）。", llmErr.Error())
			summary = heuristicSummary(commits, stats)
		}
	}

	if len(summary.Scope) == 0 {
		summary.Scope = heuristicScope(stats, 8)
	}
	if len(summary.Features) == 0 && len(summary.Improvements) == 0 && len(summary.Fixes) == 0 {
		summary.Improvements = heuristicSummary(commits, stats).Improvements
	}

	body := renderMessage(summary, version, timeText, cfg.Branch, fromSha, toSha, len(commits), summary.Scope)
	message := fitMessage(body, cfg.Mentions, cfg.MaxBytes)

	if cfg.OutputFile != "" {
		if err := os.WriteFile(cfg.OutputFile, []byte(message), 0o644); err != nil {
			return cfgErr("写入 --output-file 失败：%v", err)
		}
	}

	if cfg.DryRun {
		fmt.Print(message)
		logf("[dry-run] 未推送、未更新记录。版本 %s，区间 %s..%s，%d 个有效提交（过滤噪音 %d 个），消息 %d 字节。",
			version, short(fromSha), short(toSha), len(commits), noiseCount, len(message))
		return nil
	}

	webhook, _ := envStr("WECOM_WEBHOOK")
	if webhook == "" {
		return cfgErr("未设置 WECOM_WEBHOOK（企业微信群机器人 webhook 地址）")
	}

	lock, err := lockState(cfg.StateFile)
	if err != nil {
		return &pushError{fmt.Sprintf("获取状态文件锁失败：%v", err)}
	}
	defer lock.Unlock()

	// 拿到锁后重新读取状态：并发触发时，后到的进程会发现已推送而跳过
	state = loadState(cfg.StateFile)
	if !cfg.Force && isAlreadyPushed(repo, state, toSha) {
		logf("[skip] commit %s 已被其他进程推送，跳过。", short(toSha))
		return nil
	}
	if err := pushWithRetry(cfg, webhook, message); err != nil {
		return err
	}
	pushedAt := time.Now().In(loc).Format(time.RFC3339)
	newState := updateState(state, toSha, fromSha, version, pushedAt, len(commits))
	if err := atomicWriteJSON(cfg.StateFile, newState); err != nil {
		return &pushError{fmt.Sprintf("写入状态文件失败：%v", err)}
	}
	logf("[ok] 已推送发版总结 %s（%s..%s，%d 个有效提交，消息 %d 字节）",
		version, short(fromSha), short(toSha), len(commits), len(message))
	return nil
}

func main() {
	cfg, err := loadConfig(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		logf("[error] %s", err.Error())
		os.Exit(exitCode(err))
	}
	if err := run(cfg); err != nil {
		logf("[error] %s", err.Error())
		os.Exit(exitCode(err))
	}
}
