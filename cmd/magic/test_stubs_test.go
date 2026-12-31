package main

import (
	"context"
	"errors"

	"github.com/magicwubiao/go-magic/internal/provider"
)

// stubToolCallProvider 按 calls 序列依次返回响应，用于驱动 agent 的工具循环。
// 原先定义在 agent_runner_test.go；子代理运行器测试迁到 internal/subagent 后，
// 这里保留一份供网关上下文测试使用。
type stubToolCallProvider struct {
	calls []*provider.ChatResponse
	idx   int
}

func (p *stubToolCallProvider) Name() string { return "stub" }

func (p *stubToolCallProvider) Chat(_ context.Context, _ []provider.Message) (*provider.ChatResponse, error) {
	return nil, errors.New("Chat should not be used when tools are available")
}

func (p *stubToolCallProvider) ChatWithTools(_ context.Context, _ []provider.Message, _ []map[string]interface{}) (*provider.ChatResponse, error) {
	if p.idx >= len(p.calls) {
		return nil, errors.New("stub provider ran out of canned responses")
	}
	resp := p.calls[p.idx]
	p.idx++
	return resp, nil
}
