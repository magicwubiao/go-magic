package server

import (
	"github.com/magicwubiao/go-magic/internal/subagent"
	appconfig "github.com/magicwubiao/go-magic/pkg/config"
)

// 本文件把 subagent 能力接入 Web 服务链路。
//
// 背景：delegate_task / poll_task / list_tasks / cancel_task 这四个委托工具原先
// 只在 CLI 的一次性任务路径（cmd/magic/agent.go）里注册过，Web / Bot 入口完全
// 没有接线。结果是超长任务在 Web 端只能在一个主循环里线性消耗回合数——没有
// 切分、没有并行，撞回合上限时也无法把子任务分摊出去。
//
// 子代理的工具循环本体已收拢到 internal/subagent/runner.go（Runner +
// DefaultAgentFactory），*tool.Registry 到 subagent.ToolRegistry 的适配器在
// internal/tool/subagent_adapter.go（server 与 cmd 共用一份）。

// buildSubagentConfig 从应用配置构造 subagent.Config，缺省项回落到默认值。
func buildSubagentConfig(cfg *appconfig.Config) *subagent.Config {
	subCfg := subagent.DefaultConfig()
	if cfg == nil || cfg.SubAgent == nil {
		return subCfg
	}
	if cfg.SubAgent.MaxConcurrent > 0 {
		subCfg.MaxConcurrent = cfg.SubAgent.MaxConcurrent
	}
	if cfg.SubAgent.MaxDepth > 0 {
		subCfg.MaxDepth = cfg.SubAgent.MaxDepth
	}
	if cfg.SubAgent.Timeout > 0 {
		subCfg.Timeout = cfg.SubAgent.Timeout
	}
	return subCfg
}
