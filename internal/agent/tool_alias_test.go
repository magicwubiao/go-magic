package agent

import (
	"context"
	"testing"

	"github.com/magicwubiao/go-magic/pkg/types"
)

// aliasAwareRegistry 模拟带 ResolveToolName 的真实 Registry：把
// run_shell_command 纠正为 execute_command，并记录实际收到的工具名。
type aliasAwareRegistry struct {
	gotName string
}

func (r *aliasAwareRegistry) Execute(ctx context.Context, name string, args map[string]interface{}) (interface{}, error) {
	r.gotName = name
	return "ok", nil
}

func (r *aliasAwareRegistry) ResolveToolName(name string) string {
	if name == "run_shell_command" {
		return "execute_command"
	}
	return name
}

// TestExecuteToolsWithHooksResolvesToolNameAlias 回归：模型误用 run_shell_command
// 时，必须在分组/审批/事件之前纠正为已注册的 execute_command，避免 0ms 失败。
func TestExecuteToolsWithHooksResolvesToolNameAlias(t *testing.T) {
	a := NewAIAgent(nil, nil, nil, "sys")
	reg := &aliasAwareRegistry{}
	a.registry = reg

	calls := []types.ToolCall{{
		ID:       "c1",
		Function: types.Function{Name: "run_shell_command", Arguments: `{"command":"echo hi"}`},
	}}

	results, err := a.executeToolsWithHooks(context.Background(), calls)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if reg.gotName != "execute_command" {
		t.Fatalf("registry should receive resolved name execute_command, got %q", reg.gotName)
	}
	res, ok := results["c1"]
	if !ok {
		t.Fatal("missing result for call c1")
	}
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if res.Name != "execute_command" {
		t.Fatalf("result name should be resolved tool name, got %q", res.Name)
	}
}
