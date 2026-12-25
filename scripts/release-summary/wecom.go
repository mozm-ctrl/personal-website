package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

type pushError struct{ msg string }

func (e *pushError) Error() string { return e.msg }

var webhookKeyRe = regexp.MustCompile(`(key=)[^&\s"]+`)

// maskWebhook 在日志里隐藏 webhook 的 key。
func maskWebhook(s string) string {
	return webhookKeyRe.ReplaceAllString(s, "${1}***")
}

func sendWecom(webhook, content string, timeout time.Duration) error {
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": content},
	}
	data, _ := json.Marshal(payload)
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodPost, webhook, bytes.NewReader(data))
	if err != nil {
		return &pushError{fmt.Sprintf("webhook 地址无效：%v", maskWebhook(err.Error()))}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return &pushError{fmt.Sprintf("网络错误：%v", maskWebhook(err.Error()))}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return &pushError{fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &res); err != nil {
			return &pushError{fmt.Sprintf("企业微信返回非 JSON：%q", truncateRunes(string(raw), 200))}
		}
	}
	if res.ErrCode != 0 {
		return &pushError{fmt.Sprintf("企业微信返回错误：HTTP %d, errcode=%d, errmsg=%s", resp.StatusCode, res.ErrCode, res.ErrMsg)}
	}
	return nil
}

func pushWithRetry(cfg *Config, webhook, content string) error {
	timeout := time.Duration(cfg.PushTimeout * float64(time.Second))
	var lastErr error
	for attempt := 1; attempt <= cfg.Retries; attempt++ {
		err := sendWecom(webhook, content, timeout)
		if err == nil {
			return nil
		}
		lastErr = err
		logf("[warn] 企业微信推送失败（第 %d/%d 次）：%s", attempt, cfg.Retries, maskWebhook(err.Error()))
		if attempt < cfg.Retries && cfg.RetryDelay > 0 {
			wait := time.Duration(cfg.RetryDelay * float64(time.Second) * float64(uint(1)<<uint(attempt-1)))
			time.Sleep(wait)
		}
	}
	return &pushError{fmt.Sprintf("企业微信推送失败（已重试 %d 次）：%s", cfg.Retries, maskWebhook(lastErr.Error()))}
}
