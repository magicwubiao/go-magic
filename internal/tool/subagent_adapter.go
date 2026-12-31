package tool

import (
	"context"

	"github.com/magicwubiao/go-magic/internal/subagent"
)

// subagentRegistryAdapter 把 *Registry 适配为 subagent.ToolRegistry。
//
// internal/tool 已经依赖 internal/subagent（委托工具本身就在包里），所以这个
// 适配器放这里最合适：此前 server 与 cmd/magic 各写了一份逐行相同的实现。
type subagentRegistryAdapter struct {
	registry *Registry
}

func (a *subagentRegistryAdapter) List() []string {
	return a.registry.List()
}

func (a *subagentRegistryAdapter) Get(name string) (subagent.Tool, error) {
	t, err := a.registry.Get(name)
	if err != nil {
		return nil, err
	}
	return &subagentToolAdapter{tool: t}, nil
}

// subagentToolAdapter 把 Tool 适配为 subagent.Tool。
// subagent.Tool 只声明元信息（Name/Description/Schema），但子代理的工具循环
// 必须真的能执行工具，所以额外暴露 Execute 供 subagent.Runner 按方法集取用。
type subagentToolAdapter struct {
	tool Tool
}

func (a *subagentToolAdapter) Name() string { return a.tool.Name() }

func (a *subagentToolAdapter) Description() string { return a.tool.Description() }

func (a *subagentToolAdapter) Schema() map[string]interface{} { return a.tool.Schema() }

func (a *subagentToolAdapter) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	return a.tool.Execute(ctx, params)
}

// SubagentAdapter 返回可直接注入 subagent.Manager 的注册表适配器。
func (r *Registry) SubagentAdapter() subagent.ToolRegistry {
	return &subagentRegistryAdapter{registry: r}
}
