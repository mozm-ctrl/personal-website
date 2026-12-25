package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const systemPrompt = `你是一名资深的研发发版经理，擅长把技术提交记录整理成面向业务和研发团队的发版说明。
你只输出一个 JSON 对象，不要输出 markdown 代码块、注释或任何多余解释。`

const userPromptTemplate = `请根据下面的 Git 提交记录、改动文件、diff 摘要和 PR/MR 信息，生成一份中文发版总结。

输出要求：
1. 只输出 JSON，结构固定为：
{
  "summary": "一句话概括本次发版（可选，没有就给空字符串）",
  "features": ["新功能点"],
  "improvements": ["优化点"],
  "fixes": ["修复的问题"],
  "scope": ["涉及的模块 / 影响范围"]
}
2. 按功能点合并同类提交，不要逐条照抄 commit 标题；每条尽量说明「做了什么、影响谁」，面向用户/业务描述。
3. 没有内容的分类给空数组 []，不要编造输入中没有的功能；不确定归类的放到 improvements。
4. scope 写清楚模块路径或功能模块以及影响范围（例如：search-chat/widget：搜索计费逻辑）。
5. 每条不超过 60 个字，中文输出。

======== 发版信息 ========
{{meta}}

======== 提交列表（已过滤噪音提交）========
{{commits}}

======== 改动统计 ========
{{stat}}

======== 改动文件 ========
{{files}}

======== diff 摘要（已截断）========
{{diff}}

======== PR / MR 信息 ========
{{prs}}
`

// Summary 是发版总结的固定结构。
type Summary struct {
	Summary      string   `json:"summary"`
	Features     []string `json:"features"`
	Improvements []string `json:"improvements"`
	Fixes        []string `json:"fixes"`
	Scope        []string `json:"scope"`
}

type llmError struct{ msg string }

func (e *llmError) Error() string { return e.msg }

var (
	conventionalRe = regexp.MustCompile(`^([A-Za-z]+)(?:\(([^)]*)\))?!?:\s*(.+)$`)
	spacesRe       = regexp.MustCompile(`\s+`)
	fenceRe        = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")
)

func cleanSubject(subject string) string {
	return strings.TrimSpace(spacesRe.ReplaceAllString(subject, " "))
}

func stripConventional(subject string) (ctype, scope, desc string, ok bool) {
	m := conventionalRe.FindStringSubmatch(subject)
	if m == nil {
		return "", "", strings.TrimSpace(subject), false
	}
	return strings.ToLower(m[1]), strings.TrimSpace(m[2]), strings.TrimSpace(m[3]), true
}

func classifyCommit(subject string) string {
	ctype, _, desc, ok := stripConventional(subject)
	if ok {
		switch ctype {
		case "feat", "feature", "add":
			return "features"
		case "fix", "bugfix", "hotfix", "revert":
			return "fixes"
		case "perf", "refactor", "improve", "enhance", "update", "opt", "optimize", "release":
			return "improvements"
		default:
			// docs / chore / ci / build / style / test 默认已被噪音规则过滤；
			// 用户关闭过滤时仍归类到「优化」，避免静默丢弃提交
			return "improvements"
		}
	}
	low := strings.ToLower(desc)
	switch {
	case containsAny(low, "新增", "添加", "支持", "新功能", "上线", "feature", "add "):
		return "features"
	case containsAny(low, "修复", "修正", "解决", "fix", "bug", "hotfix"):
		return "fixes"
	default:
		return "improvements"
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func heuristicScope(st Stats, limit int) []string {
	names := sortedModuleNames(st)
	out := make([]string, 0)
	for i, name := range names {
		if i >= limit {
			break
		}
		m := st.ByModule[name]
		out = append(out, fmt.Sprintf("%s（%d 个文件，+%d / -%d）", name, m.Files, m.Added, m.Deleted))
	}
	if len(names) > limit {
		out = append(out, fmt.Sprintf("等共 %d 个模块", len(names)))
	}
	return out
}

func heuristicSummary(commits []Commit, stats Stats) Summary {
	buckets := map[string][]string{"features": {}, "improvements": {}, "fixes": {}}
	seen := map[string]map[string]bool{"features": {}, "improvements": {}, "fixes": {}}
	for _, c := range commits {
		subject := cleanSubject(c.Subject)
		cat := classifyCommit(subject)
		_, scope, desc, _ := stripConventional(subject)
		text := desc
		if scope != "" {
			text = scope + "：" + desc
		}
		if seen[cat][text] {
			continue
		}
		seen[cat][text] = true
		buckets[cat] = append(buckets[cat], text)
	}
	return Summary{
		Features:     buckets["features"],
		Improvements: buckets["improvements"],
		Fixes:        buckets["fixes"],
		Scope:        heuristicScope(stats, 8),
	}
}

func buildPrompt(metaText string, commits []Commit, stats Stats, diffText string, prs []PR) string {
	commitLines := make([]string, 0, len(commits))
	for i, c := range commits {
		line := fmt.Sprintf("%d. [%s] %s | %s", i+1, short(c.Sha), c.Author, c.Subject)
		if c.Body != "" {
			body := strings.TrimSpace(spacesRe.ReplaceAllString(c.Body, " "))
			if body != "" {
				line += " — " + truncateRunes(body, 300)
			}
		}
		commitLines = append(commitLines, line)
	}

	filesLines := make([]string, 0)
	for i, ns := range stats.Numstat {
		if i >= 80 {
			break
		}
		filesLines = append(filesLines, fmt.Sprintf("- %s (+%d / -%d)", ns.Path, ns.Added, ns.Deleted))
	}
	if len(stats.Numstat) > 80 {
		filesLines = append(filesLines, fmt.Sprintf("… 共 %d 个文件", len(stats.Numstat)))
	}

	prLines := make([]string, 0, len(prs))
	for _, pr := range prs {
		line := fmt.Sprintf("- %s %s %s", pr.Platform, pr.ID, pr.Title)
		if pr.Author != "" {
			line += fmt.Sprintf("（作者：%s）", pr.Author)
		}
		if pr.Body != "" {
			line += "\n  描述：" + truncateRunes(pr.Body, 500)
		}
		prLines = append(prLines, line)
	}

	replacer := strings.NewReplacer(
		"{{meta}}", metaText,
		"{{commits}}", joinOr(commitLines, "（无）"),
		"{{stat}}", orDefault(gitStatText(stats), "（无改动）"),
		"{{files}}", joinOr(filesLines, "（无）"),
		"{{diff}}", orDefault(diffText, "（无）"),
		"{{prs}}", joinOr(prLines, "（无 PR/MR 信息）"),
	)
	return replacer.Replace(userPromptTemplate)
}

func joinOr(items []string, empty string) string {
	if len(items) == 0 {
		return empty
	}
	return strings.Join(items, "\n")
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func callAnthropic(cfg *Config, prompt string) (string, error) {
	apiKey, _ := envStr("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return "", &llmError{"缺少 ANTHROPIC_API_KEY"}
	}
	base := strings.TrimRight(envOr("ANTHROPIC_BASE_URL", "https://api.anthropic.com"), "/")
	model := cfg.Model
	if model == "" {
		model = envOr("ANTHROPIC_MODEL", defaultAnthropicModel)
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": cfg.MaxTokens,
		"system":     systemPrompt,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
	}
	data, _ := json.Marshal(payload)
	client := &http.Client{Timeout: time.Duration(cfg.LLMTimeout * float64(time.Second))}
	req, err := http.NewRequest(http.MethodPost, base+"/v1/messages", bytes.NewReader(data))
	if err != nil {
		return "", &llmError{fmt.Sprintf("Anthropic API 请求错误: %v", err)}
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("content-type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", &llmError{fmt.Sprintf("Anthropic API 网络错误: %v", err)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return "", &llmError{fmt.Sprintf("Anthropic API HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 300))}
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", &llmError{fmt.Sprintf("Anthropic API 返回无法解析: %v", err)}
	}
	texts := make([]string, 0, len(res.Content))
	for _, b := range res.Content {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	text := strings.TrimSpace(strings.Join(texts, "\n"))
	if text == "" {
		return "", &llmError{"Anthropic API 返回为空"}
	}
	return text, nil
}

func callOpenAI(cfg *Config, prompt string) (string, error) {
	apiKey, _ := envStr("LLM_API_KEY")
	if apiKey == "" {
		apiKey, _ = envStr("OPENAI_API_KEY")
	}
	if apiKey == "" {
		return "", &llmError{"缺少 LLM_API_KEY / OPENAI_API_KEY"}
	}
	base := envOr("LLM_BASE_URL", envOr("OPENAI_BASE_URL", "https://api.openai.com/v1"))
	base = strings.TrimRight(base, "/")
	model := cfg.Model
	if model == "" {
		model = envOr("LLM_MODEL", envOr("OPENAI_MODEL", ""))
	}
	if model == "" {
		return "", &llmError{"使用 OpenAI 兼容接口时请设置 LLM_MODEL"}
	}
	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": prompt},
		},
		"temperature": 0.2,
		"max_tokens":  cfg.MaxTokens,
	}
	data, _ := json.Marshal(payload)
	client := &http.Client{Timeout: time.Duration(cfg.LLMTimeout * float64(time.Second))}
	req, err := http.NewRequest(http.MethodPost, base+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return "", &llmError{fmt.Sprintf("LLM API 请求错误: %v", err)}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", &llmError{fmt.Sprintf("LLM API 网络错误: %v", err)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return "", &llmError{fmt.Sprintf("LLM API HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 300))}
	}
	var res struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", &llmError{fmt.Sprintf("LLM API 返回格式异常: %v", err)}
	}
	if len(res.Choices) == 0 {
		return "", &llmError{fmt.Sprintf("LLM API 返回格式异常: %s", truncateRunes(string(raw), 200))}
	}
	text := strings.TrimSpace(res.Choices[0].Message.Content)
	if text == "" {
		return "", &llmError{"LLM API 返回为空"}
	}
	return text, nil
}

func generateWithLLM(cfg *Config, provider, prompt string) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		var text string
		var err error
		if provider == "anthropic" {
			text, err = callAnthropic(cfg, prompt)
		} else {
			text, err = callOpenAI(cfg, prompt)
		}
		if err == nil {
			return text, nil
		}
		lastErr = err
		logf("[warn] 模型调用失败（第 %d/2 次）：%s", attempt, err.Error())
		if attempt < 2 {
			delay := cfg.RetryDelay
			if delay > 2 {
				delay = 2
			}
			if delay > 0 {
				time.Sleep(time.Duration(delay * float64(time.Second)))
			}
		}
	}
	if lastErr == nil {
		lastErr = &llmError{"模型调用失败"}
	}
	return "", lastErr
}

func parseSummaryJSON(text string) (Summary, error) {
	candidate := strings.TrimSpace(text)
	if m := fenceRe.FindStringSubmatch(candidate); m != nil {
		candidate = strings.TrimSpace(m[1])
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(candidate), &raw); err != nil {
		start := strings.Index(candidate, "{")
		end := strings.LastIndex(candidate, "}")
		if start < 0 || end <= start {
			return Summary{}, &llmError{fmt.Sprintf("模型返回不是合法 JSON：%q", truncateRunes(text, 200))}
		}
		if err2 := json.Unmarshal([]byte(candidate[start:end+1]), &raw); err2 != nil || raw == nil {
			return Summary{}, &llmError{fmt.Sprintf("模型返回不是合法 JSON：%q", truncateRunes(text, 200))}
		}
	}
	if raw == nil {
		return Summary{}, &llmError{fmt.Sprintf("模型返回不是合法 JSON：%q", truncateRunes(text, 200))}
	}
	return Summary{
		Summary:      firstString(raw["summary"], raw["title"]),
		Features:     strList(raw["features"]),
		Improvements: strList(raw["improvements"]),
		Fixes:        strList(raw["fixes"]),
		Scope:        strList(raw["scope"]),
	}, nil
}

func firstString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func strList(v any) []string {
	out := make([]string, 0)
	switch t := v.(type) {
	case string:
		if s := strings.TrimSpace(t); s != "" {
			out = append(out, s)
		}
	case []any:
		for _, item := range t {
			switch it := item.(type) {
			case string:
				if s := strings.TrimSpace(it); s != "" {
					out = append(out, s)
				}
			case map[string]any:
				for _, key := range []string{"title", "text", "description"} {
					if s, ok := it[key].(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, strings.TrimSpace(s))
						break
					}
				}
			}
		}
	}
	return out
}
