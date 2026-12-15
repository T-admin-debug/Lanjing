package main

import (
	"fmt"
	"sync"
)

// safeGo 启动一个带 panic 防护的 goroutine：单个后台任务 panic 不会导致整个进程崩溃
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("[panic recovered] %s: %v\n", name, r)
				// 尽量写进守护日志（若 watcher 可用）
				func() {
					defer func() { recover() }() // 防止日志本身再 panic
					watcher.logf("[异常] %s 内部错误已恢复: %v", name, r)
				}()
			}
		}()
		fn()
	}()
}

// 运行时状态（内存，不持久化）：记录守护过程中发现 token 失效的账号
var runtimeMu sync.Mutex
var invalidTokens = map[string]string{} // accountID -> message

func markTokenInvalid(id, msg string) {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	invalidTokens[id] = msg
}

func clearTokenInvalid(id string) {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	delete(invalidTokens, id)
}

func getTokenInvalid(id string) (string, bool) {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	m, ok := invalidTokens[id]
	return m, ok
}

func allInvalidTokens() map[string]string {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	out := make(map[string]string, len(invalidTokens))
	for k, v := range invalidTokens {
		out[k] = v
	}
	return out
}
