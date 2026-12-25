package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

func resolveTZ(name string) *time.Location {
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	switch name {
	case "Asia/Shanghai", "Asia/Chongqing", "Asia/Harbin", "PRC", "Asia/Hong_Kong":
		return time.FixedZone("CST", 8*3600)
	}
	return time.UTC
}

func formatTime(t time.Time) string {
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	minutes := offset / 60
	return fmt.Sprintf("%s (UTC%s%02d:%02d)", t.Format("2006-01-02 15:04"), sign, minutes/60, minutes%60)
}

func resolveVersion(cfg *Config, toSha string, now time.Time) string {
	if cfg.Version != "" {
		return cfg.Version
	}
	tag := strings.TrimSpace(gitNoCheck(cfg.Repo, "describe", "--tags", "--exact-match", toSha))
	if tag != "" {
		return tag
	}
	return fmt.Sprintf("v%s-%s", now.Format("2006.01.02"), short(toSha))
}

func renderSection(title string, items []string) []string {
	lines := []string{"**" + title + "**"}
	if len(items) == 0 {
		lines = append(lines, "- 无")
	} else {
		for _, item := range items {
			lines = append(lines, "- "+item)
		}
	}
	lines = append(lines, "")
	return lines
}

func renderMessage(summary Summary, version, timeText, branch, fromSha, toSha string, commitCount int, scope []string) string {
	lines := []string{
		"## 🚀 发版总结 " + version,
		"",
	}
	if summary.Summary != "" {
		lines = append(lines, "> 摘要："+summary.Summary)
	}
	lines = append(lines,
		"> 版本："+version,
		"> 时间："+timeText,
		"> 分支："+branch,
		fmt.Sprintf("> 区间：%s → %s（%d 个提交）", short(fromSha), short(toSha), commitCount),
		"",
	)
	lines = append(lines, renderSection("✨ 新功能", summary.Features)...)
	lines = append(lines, renderSection("⚡ 优化", summary.Improvements)...)
	lines = append(lines, renderSection("🐛 修复", summary.Fixes)...)
	if len(scope) > 0 {
		lines = append(lines, renderSection("📦 涉及模块 / 影响范围", scope)...)
	}
	body := strings.Join(lines, "\n")
	return strings.TrimRight(body, "\n") + "\n"
}

// fitMessage 把消息（含 @ 后缀）控制在 maxBytes 字节以内，超长时按行截断并追加提示。
func fitMessage(body string, mentions []string, maxBytes int) string {
	suffix := ""
	if len(mentions) > 0 {
		parts := make([]string, len(mentions))
		for i, m := range mentions {
			parts[i] = "<@" + m + ">"
		}
		suffix = "\n\n" + strings.Join(parts, " ")
	}
	if len(suffix)+64 > maxBytes {
		// @ 列表本身过长，为保证正文完整，丢弃 @
		suffix = ""
	}
	budget := maxBytes - len(suffix)
	if len(body) > budget {
		note := "\n> …（内容过长，已截断）"
		cutBudget := budget - len(note)
		if cutBudget < 0 {
			cutBudget = 0
		}
		cut := body[:cutBudget]
		// 去掉被截断的不完整 UTF-8 尾部
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		if nl := strings.LastIndex(cut, "\n"); nl > 0 {
			cut = cut[:nl]
		}
		body = strings.TrimRight(cut, " \t\r\n") + note
	}
	return body + suffix
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

func jsonMarshalString(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}
