//go:build !unix

package main

import "os"

// 非 POSIX 平台退化为不加锁（去重仍依赖状态文件）。
func flockExclusive(f *os.File) error { return nil }

func flockUnlock(f *os.File) {}
