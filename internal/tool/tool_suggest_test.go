package tool

import (
	"context"
	"strings"
	"testing"
)

func TestSuggestToolNamesAlias(t *testing.T) {
	registered := []string{"file_edit", "read_file", "write_file", "process"}
	got := suggestToolNames("edit_file", registered)
	if len(got) != 1 || got[0] != "file_edit" {
		t.Fatalf("edit_file should suggest file_edit, got %v", got)
	}
}

func TestSuggestToolNamesFuzzy(t *testing.T) {
	registered := []string{"file_edit", "read_file", "write_file", "process"}
	got := suggestToolNames("read_fle", registered)
	if len(got) == 0 || got[0] != "read_file" {
		t.Fatalf("read_fle should suggest read_file first, got %v", got)
	}
}

func TestSuggestToolNamesNormalizeCase(t *testing.T) {
	registered := []string{"file_edit", "read_file"}
	got := suggestToolNames("File-Edit", registered)
	if len(got) == 0 || got[0] != "file_edit" {
		t.Fatalf("File-Edit should normalize to file_edit, got %v", got)
	}
}

func TestSuggestToolNamesNoRelated(t *testing.T) {
	registered := []string{"file_edit", "read_file"}
	if got := suggestToolNames("zzzqqq_unrelated_tool", registered); len(got) != 0 {
		t.Fatalf("unrelated name should give no suggestion, got %v", got)
	}
}

func TestToolNotFoundErrorContainsHint(t *testing.T) {
	err := toolNotFoundError("edit_file", []string{"file_edit", "read_file"})
	if err == nil || !strings.Contains(err.Error(), "Did you mean file_edit") {
		t.Fatalf("expected 'Did you mean file_edit' hint, got %v", err)
	}
}

func TestToolNotFoundErrorPlainWhenNoSuggestion(t *testing.T) {
	err := toolNotFoundError("zzzqqq_unrelated_tool", []string{"file_edit"})
	if err == nil || strings.Contains(err.Error(), "Did you mean") {
		t.Fatalf("expected plain not-found without hint, got %v", err)
	}
}

func TestLevenshtein(t *testing.T) {
	cases := map[[2]string]int{
		{"", ""}:              0,
		{"abc", "abc"}:        0,
		{"kitten", "sitting"}: 3,
	}
	for in, want := range cases {
		if got := levenshtein(in[0], in[1]); got != want {
			t.Errorf("levenshtein(%q,%q)=%d want %d", in[0], in[1], got, want)
		}
	}
}

// TestSuggestToolNamesRunShellCommand 回归：模型反复把 shell 工具叫成
// run_shell_command，它和 execute_command 编辑距离 8 超出模糊匹配阈值，
// 必须有别名表兜住，否则报错里连 "Did you mean" 都没有。
func TestSuggestToolNamesRunShellCommand(t *testing.T) {
	registered := []string{"execute_command", "read_file"}
	got := suggestToolNames("run_shell_command", registered)
	if len(got) != 1 || got[0] != "execute_command" {
		t.Fatalf("run_shell_command should suggest execute_command, got %v", got)
	}
}

func TestResolveToolName(t *testing.T) {
	registered := map[string]bool{"execute_command": true, "file_edit": true}
	isReg := func(n string) bool { return registered[n] }

	if got := resolveToolName("execute_command", isReg); got != "execute_command" {
		t.Fatalf("registered name should stay unchanged, got %q", got)
	}
	if got := resolveToolName("run_shell_command", isReg); got != "execute_command" {
		t.Fatalf("run_shell_command should resolve to execute_command, got %q", got)
	}
	if got := resolveToolName("Run-Shell-Command", isReg); got != "execute_command" {
		t.Fatalf("normalized alias should resolve, got %q", got)
	}
	if got := resolveToolName("str_replace_editor", isReg); got != "" {
		t.Fatalf("alias with incompatible args must not auto-dispatch, got %q", got)
	}
	if got := resolveToolName("zzz_unknown", isReg); got != "" {
		t.Fatalf("unknown name should resolve to empty, got %q", got)
	}
}

type aliasStubTool struct{ *BaseTool }

func (aliasStubTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	return "ok", nil
}

func TestRegistryResolveAndExecuteAlias(t *testing.T) {
	r := NewRegistry()
	r.Register(aliasStubTool{NewBaseTool("execute_command", "stub shell tool for alias test", nil)})

	if got := r.ResolveToolName("run_shell_command"); got != "execute_command" {
		t.Fatalf("ResolveToolName(run_shell_command) = %q, want execute_command", got)
	}
	// 直接走 Registry.Execute 也要能纠正别名
	res, err := r.Execute(context.Background(), "run_shell_command", map[string]interface{}{"command": "echo hi"})
	if err != nil {
		t.Fatalf("Execute with alias should succeed, got %v", err)
	}
	if res != "ok" {
		t.Fatalf("unexpected result: %v", res)
	}
}
