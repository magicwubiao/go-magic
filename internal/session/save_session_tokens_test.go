package session

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/magicwubiao/go-magic/pkg/types"
)

// TestSaveSessionKeepsAccumulatedTokensOnConflict 锁死"全量保存不得覆盖 token 累加值"。
//
// token 有独立的增量记账路径（SaveSessionDataFromMap → UPDATE input_tokens + ?），
// 而 SaveSession 的调用方手里往往是一份较早加载的会话快照。旧实现用
// INSERT OR REPLACE 整行替换，于是快照里的旧 token 值会把并发累加结果盖回去。
func TestSaveSessionKeepsAccumulatedTokensOnConflict(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	base := &Session{
		ID:       "sess-token-1",
		Name:     "n",
		Profile:  "default",
		Platform: "web",
		Messages: []types.Message{{Role: "user", Content: "hi"}},
	}
	if err := store.SaveSession(ctx, base); err != nil {
		t.Fatalf("initial SaveSession: %v", err)
	}
	if err := store.SaveSessionDataFromMap(ctx, base.ID, "web", 100, 50, 7); err != nil {
		t.Fatalf("SaveSessionDataFromMap: %v", err)
	}

	// 模拟并发回合手里那份"旧快照"：token 还是 0，消息多了一条。
	stale := *base
	stale.Messages = append(append([]types.Message{}, base.Messages...), types.Message{Role: "assistant", Content: "hello"})
	stale.InputTokens = 0
	stale.OutputTokens = 0
	stale.CacheReadTokens = 0
	if err := store.SaveSession(ctx, &stale); err != nil {
		t.Fatalf("second SaveSession: %v", err)
	}

	loaded, err := store.LoadSession(ctx, base.ID)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if loaded.InputTokens != 100 || loaded.OutputTokens != 50 || loaded.CacheReadTokens != 7 {
		t.Fatalf("SaveSession 覆盖了 token 累加值：got in=%d out=%d cache=%d, want 100/50/7",
			loaded.InputTokens, loaded.OutputTokens, loaded.CacheReadTokens)
	}
	if len(loaded.Messages) != 2 {
		t.Fatalf("SaveSession 应更新会话内容列，messages 期望 2 条，实际 %d 条", len(loaded.Messages))
	}
}
