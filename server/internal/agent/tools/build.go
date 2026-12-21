// Package tools 提供 Agent 内置工具集。
//
// 工具实现 agent.SyncTool 接口。
// build.go 装配门户对话使用的工具。
package tools

import (
	"time"

	"cognik/internal/agent"
	"cognik/internal/infra/adapter"
)

// Deps 工具装配依赖（构造时注入，构造后不可变）。
type Deps struct {
	Timeout     time.Duration
	MaxBytes    int64
	SearchChain *adapter.SearchChain // 可选：nil 则不注册 web_search
	FetchChain  *adapter.FetchChain  // 可选：nil 则不注册 web_fetch
	KBStore     KBStore              // 可选：nil 则不注册 kb（知识库 CRUD+检索）
	MemoryStore MemoryStore          // 可选：nil 则不注册 memory
}

// Build 只向门户注册网络检索、知识库和记忆工具。HTTP 服务进程没有隔离的代码执行权限。
func Build(deps Deps) []agent.Tool {
	var tools []agent.Tool
	if deps.SearchChain != nil {
		tools = append(tools, NewWebSearchTool(deps.SearchChain, deps.Timeout))
	}
	if deps.FetchChain != nil {
		tools = append(tools, NewWebFetchTool(deps.FetchChain, deps.MaxBytes, deps.Timeout))
	}
	if deps.KBStore != nil {
		tools = append(tools, NewKBTool(deps.KBStore))
	}
	if deps.MemoryStore != nil {
		tools = append(tools, NewMemoryTool(deps.MemoryStore))
	}
	return tools
}
