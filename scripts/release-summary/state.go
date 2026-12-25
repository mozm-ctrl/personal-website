package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// RangeInfo 记录上次推送的 commit 区间。
type RangeInfo struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Commits int    `json:"commits"`
}

// HistoryEntry 是状态文件里的一次推送历史。
type HistoryEntry struct {
	Commit   string `json:"commit"`
	From     string `json:"from"`
	Version  string `json:"version"`
	PushedAt string `json:"pushed_at"`
	Commits  int    `json:"commits"`
}

// State 是状态文件的内容：记录「上次已成功推送的 commit」，用于去重。
type State struct {
	LastPushedCommit string         `json:"last_pushed_commit,omitempty"`
	LastPushedAt     string         `json:"last_pushed_at,omitempty"`
	LastVersion      string         `json:"last_version,omitempty"`
	LastRange        *RangeInfo     `json:"last_range,omitempty"`
	History          []HistoryEntry `json:"history,omitempty"`
}

func loadState(path string) State {
	var st State
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	if err := json.Unmarshal(data, &st); err != nil {
		logf("[warn] 读取状态文件 %s 失败（忽略，按无状态处理）：%v", path, err)
		return State{}
	}
	return st
}

// atomicWriteJSON 先写临时文件再 rename，避免写一半被读到。
func atomicWriteJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".release-summary-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后这里是 no-op
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		f.Close()
		return err
	}
	data = append(data, '\n')
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type fileLock struct {
	f *os.File
}

// lockState 对 <状态文件>.lock 加排他锁，保证同一台机器上多个进程并发触发时只推一次。
func lockState(statePath string) (*fileLock, error) {
	lockPath := statePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		f.Close()
		return nil, err
	}
	return &fileLock{f: f}, nil
}

func (l *fileLock) Unlock() {
	if l == nil || l.f == nil {
		return
	}
	flockUnlock(l.f)
	_ = l.f.Close()
	l.f = nil
}

// isAlreadyPushed：本次 commit 与上次已推送的相同，或是其祖先（已包含在已推送内容里）。
func isAlreadyPushed(repo string, st State, toSha string) bool {
	last := st.LastPushedCommit
	if last == "" {
		return false
	}
	if last == toSha {
		return true
	}
	if _, ok := resolveCommit(repo, last); ok {
		if _, ok2 := resolveCommit(repo, toSha); ok2 && isAncestor(repo, toSha, last) {
			return true
		}
	}
	return false
}

func updateState(st State, toSha, fromSha, version, pushedAt string, commitCount int) State {
	newState := st
	newState.LastPushedCommit = toSha
	newState.LastPushedAt = pushedAt
	newState.LastVersion = version
	newState.LastRange = &RangeInfo{From: fromSha, To: toSha, Commits: commitCount}
	history := append([]HistoryEntry(nil), st.History...)
	history = append(history, HistoryEntry{
		Commit:   toSha,
		From:     fromSha,
		Version:  version,
		PushedAt: pushedAt,
		Commits:  commitCount,
	})
	if len(history) > 50 {
		history = history[len(history)-50:]
	}
	newState.History = history
	return newState
}
