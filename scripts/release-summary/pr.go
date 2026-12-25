package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// PR 是尽力获取到的 PR / MR 信息。
type PR struct {
	Platform string
	ID       string
	Title    string
	Body     string
	Author   string
	URL      string
}

func httpGetJSON(url string, headers map[string]string, timeout time.Duration, out any) error {
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// fetchPRs 尽量通过平台 API 拿到 PR/MR 的标题与描述；失败不阻塞主流程。
func fetchPRs(commits []Commit, timeout time.Duration) []PR {
	if len(commits) == 0 {
		return nil
	}
	sample := make([]Commit, 0, 15)
	for i := len(commits) - 1; i >= 0 && len(sample) < 15; i-- {
		sample = append(sample, commits[i])
	}

	giteaBase, _ := envStr("GITEA_URL")
	if giteaBase == "" {
		giteaBase, _ = envStr("GITEA_SERVER_URL")
	}
	giteaToken, _ := envStr("GITEA_TOKEN")
	if giteaBase != "" && giteaToken != "" {
		repo := envOr("GITEA_REPO", envOr("GITHUB_REPOSITORY", ""))
		if repo != "" {
			headers := map[string]string{"Authorization": "token " + giteaToken, "Accept": "application/json"}
			seen := map[string]PR{}
			order := make([]string, 0)
			for _, c := range sample {
				var item struct {
					Number  *int   `json:"number"`
					Title   string `json:"title"`
					Body    string `json:"body"`
					HTMLURL string `json:"html_url"`
					User    struct {
						Login string `json:"login"`
					} `json:"user"`
				}
				url := fmt.Sprintf("%s/api/v1/repos/%s/commits/%s/pull", strings.TrimRight(giteaBase, "/"), repo, c.Sha)
				if err := httpGetJSON(url, headers, timeout, &item); err != nil {
					logf("[warn] 获取 Gitea PR 信息失败（忽略）：%v", err)
					break
				}
				if item.Number != nil {
					num := fmt.Sprintf("%d", *item.Number)
					if _, ok := seen[num]; !ok {
						seen[num] = PR{Platform: "Gitea", ID: "#" + num, Title: item.Title, Body: truncateRunes(item.Body, 800), Author: item.User.Login, URL: item.HTMLURL}
						order = append(order, num)
					}
				}
			}
			if len(order) > 0 {
				out := make([]PR, 0, len(order))
				for _, k := range order {
					out = append(out, seen[k])
				}
				return out
			}
		}
	}

	ghRepo, _ := envStr("GITHUB_REPOSITORY")
	ghToken, _ := envStr("GITHUB_TOKEN")
	if ghToken == "" {
		ghToken, _ = envStr("GH_TOKEN")
	}
	if ghRepo != "" && ghToken != "" && giteaBase == "" {
		api := strings.TrimRight(envOr("GITHUB_API_URL", "https://api.github.com"), "/")
		headers := map[string]string{
			"Authorization":        "Bearer " + ghToken,
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": "2022-11-28",
			"User-Agent":           "release-summary",
		}
		seen := map[string]PR{}
		order := make([]string, 0)
		for _, c := range sample {
			var items []struct {
				Number  *int   `json:"number"`
				Title   string `json:"title"`
				Body    string `json:"body"`
				HTMLURL string `json:"html_url"`
				User    struct {
					Login string `json:"login"`
				} `json:"user"`
			}
			url := fmt.Sprintf("%s/repos/%s/commits/%s/pulls", api, ghRepo, c.Sha)
			if err := httpGetJSON(url, headers, timeout, &items); err != nil {
				logf("[warn] 获取 GitHub PR 信息失败（忽略）：%v", err)
				break
			}
			for _, it := range items {
				if it.Number == nil {
					continue
				}
				num := fmt.Sprintf("%d", *it.Number)
				if _, ok := seen[num]; ok {
					continue
				}
				seen[num] = PR{Platform: "GitHub", ID: "#" + num, Title: it.Title, Body: truncateRunes(it.Body, 800), Author: it.User.Login, URL: it.HTMLURL}
				order = append(order, num)
			}
		}
		if len(order) > 0 {
			out := make([]PR, 0, len(order))
			for _, k := range order {
				out = append(out, seen[k])
			}
			return out
		}
	}

	glProject, _ := envStr("CI_PROJECT_ID")
	glToken, _ := envStr("GITLAB_TOKEN")
	glJobToken, _ := envStr("CI_JOB_TOKEN")
	if glProject != "" && (glToken != "" || glJobToken != "") {
		api := strings.TrimRight(envOr("CI_API_V4_URL", "https://gitlab.com/api/v4"), "/")
		headers := map[string]string{"Accept": "application/json"}
		if glToken != "" {
			headers["PRIVATE-TOKEN"] = glToken
		} else {
			headers["JOB-TOKEN"] = glJobToken
		}
		seen := map[string]PR{}
		order := make([]string, 0)
		for _, c := range sample {
			var items []struct {
				IID         *int   `json:"iid"`
				Title       string `json:"title"`
				Description string `json:"description"`
				WebURL      string `json:"web_url"`
				Author      struct {
					Name string `json:"name"`
				} `json:"author"`
			}
			url := fmt.Sprintf("%s/projects/%s/repository/commits/%s/merge_requests", api, glProject, c.Sha)
			if err := httpGetJSON(url, headers, timeout, &items); err != nil {
				logf("[warn] 获取 GitLab MR 信息失败（忽略）：%v", err)
				break
			}
			for _, it := range items {
				if it.IID == nil {
					continue
				}
				num := fmt.Sprintf("%d", *it.IID)
				if _, ok := seen[num]; ok {
					continue
				}
				seen[num] = PR{Platform: "GitLab", ID: fmt.Sprintf("!%d", *it.IID), Title: it.Title, Body: truncateRunes(it.Description, 800), Author: it.Author.Name, URL: it.WebURL}
				order = append(order, num)
			}
		}
		if len(order) > 0 {
			out := make([]PR, 0, len(order))
			for _, k := range order {
				out = append(out, seen[k])
			}
			return out
		}
	}

	return prFromMergeMessages(commits)
}

var (
	ghMergeRe     = regexp.MustCompile(`^Merge pull request #(\d+)\s+from\s+(.+)$`)
	giteaMergeRe  = regexp.MustCompile(`^Merge pull request '(.+?)'\s*\(#(\d+)\)`)
	gitlabMergeRe = regexp.MustCompile(`See merge request .*?!(\d+)`)
)

// prFromMergeMessages 在没有平台 API 时，从 merge commit 消息里尽力提取 PR/MR 标题。
func prFromMergeMessages(commits []Commit) []PR {
	prs := make([]PR, 0)
	seen := map[string]bool{}
	for _, c := range commits {
		if !c.isMerge() {
			continue
		}
		subject := c.Subject
		if m := ghMergeRe.FindStringSubmatch(subject); m != nil {
			key := m[1]
			if seen[key] {
				continue
			}
			seen[key] = true
			title := m[2]
			if lines := strings.Split(c.Body, "\n"); c.Body != "" && strings.TrimSpace(lines[0]) != "" {
				title = strings.TrimSpace(lines[0])
			}
			prs = append(prs, PR{Platform: "GitHub", ID: "#" + key, Title: title})
			continue
		}
		if m := giteaMergeRe.FindStringSubmatch(subject); m != nil {
			key := m[2]
			if seen[key] {
				continue
			}
			seen[key] = true
			prs = append(prs, PR{Platform: "Gitea", ID: "#" + key, Title: m[1]})
			continue
		}
		if m := gitlabMergeRe.FindStringSubmatch(c.Body); m != nil {
			key := m[1]
			if seen[key] {
				continue
			}
			seen[key] = true
			title := subject
			if strings.HasPrefix(strings.ToLower(subject), "merge") {
				title = fmt.Sprintf("MR !%s", key)
			}
			prs = append(prs, PR{Platform: "GitLab", ID: "!" + key, Title: title})
		}
	}
	return prs
}
