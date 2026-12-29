package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/magicwubiao/go-magic/internal/session"
	"github.com/magicwubiao/go-magic/pkg/types"
	"github.com/magicwubiao/go-magic/pkg/utils"
)

func (s *Server) handleSessionByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/sessions/")

	// Check for messages endpoint
	if strings.HasSuffix(path, "/messages") {
		sessionID := strings.TrimSuffix(path, "/messages")
		s.handleSessionMessages(w, r, sessionID)
		return
	}

	// Check for stream endpoint
	if strings.HasSuffix(path, "/stream") {
		sessionID := strings.TrimSuffix(path, "/stream")
		s.handleSessionStream(w, r, sessionID)
		return
	}

	// Check for running-state probe (mobile background recovery: the browser
	// kills the SSE connection when backgrounded; the frontend polls this to
	// learn whether the turn is still executing server-side)
	if strings.HasSuffix(path, "/running") {
		sessionID := strings.TrimSuffix(path, "/running")
		s.handleSessionRunning(w, r, sessionID)
		return
	}

	// Check for explicit generation cancel (user taps Stop)
	if strings.HasSuffix(path, "/cancel") {
		sessionID := strings.TrimSuffix(path, "/cancel")
		s.handleSessionCancel(w, r, sessionID)
		return
	}

	// 清空待发队列（POST /queue/clear），但**不打断正在执行的回合**。
	// 必须排在下面带通配 {turnId} 的 /queue/ 分支**之前**：否则 "clear"
	// 会被当作一个 turnId 收走，请求落到 handleSessionQueueItem 上。
	if strings.HasSuffix(path, "/queue/clear") {
		sessionID := strings.TrimSuffix(path, "/queue/clear")
		s.handleSessionQueueClear(w, r, sessionID)
		return
	}

	// 单条排队消息的增删改：/queue/{turnId}（删除、编辑）。
	// 与 /cancel 的区别是只作用于点名的那一条，不动正在执行的回合。
	if idx := strings.Index(path, "/queue/"); idx >= 0 {
		sessionID := path[:idx]
		rest := path[idx+len("/queue/"):]
		// 拖动排序：PUT /queue/{turnId}/position，body 为 {"to": n}。
		// 与 PUT /queue/{turnId}（改内容）区分开，避免把两个语义挤进一个
		// 端点——一个改的是这条消息说什么，一个改的是它排第几个执行。
		if i := strings.Index(rest, "/position"); i >= 0 {
			s.handleSessionQueuePosition(w, r, sessionID, rest[:i])
			return
		}
		// 取全文：GET /queue/{turnId}/content。排队列表里的 content 是截断
		// 到 120 字的预览，编辑回填必须拿到完整原文（见 handleSessionQueueContent）。
		if i := strings.Index(rest, "/content"); i >= 0 {
			s.handleSessionQueueContent(w, r, sessionID, rest[:i])
			return
		}
		s.handleSessionQueueItem(w, r, sessionID, rest)
		return
	}

	// 能力清单：GET /capabilities 返回本会话真正可用的技能与 MCP 工具
	// （输入框的 /skill、/mcp 候选面板据此渲染）。
	if strings.HasSuffix(path, "/capabilities") {
		sessionID := strings.TrimSuffix(path, "/capabilities")
		s.handleSessionCapabilities(w, r, sessionID)
		return
	}

	// 上下文用量：GET /context 返回本会话发给模型的上下文按分类的 token 估算
	// （系统提示词 / 工具 / 对话消息 / 连接器及MCP / 技能），chat 页输入框的
	// "上下文用量"浮层数据源。注意要与 /cancel 等后缀区分开，放在通用 id
	// 分支之前。
	if strings.HasSuffix(path, "/context") {
		sessionID := strings.TrimSuffix(path, "/context")
		s.handleSessionContext(w, r, sessionID)
		return
	}

	// Check for reset endpoint
	if strings.HasSuffix(path, "/reset") {
		sessionID := strings.TrimSuffix(path, "/reset")
		s.handleSessionReset(w, r, sessionID)
		return
	}

	// Check for latest-descendant
	if strings.HasSuffix(path, "/latest-descendant") {
		sessionID := strings.TrimSuffix(path, "/latest-descendant")
		jsonResponse(w, map[string]interface{}{
			"requested_session_id": sessionID,
			"session_id":           sessionID,
			"path":                 []string{sessionID},
			"changed":              false,
		})
		return
	}

	// Check for goals endpoint - get goals linked to this session
	if strings.HasSuffix(path, "/goals") {
		sessionID := strings.TrimSuffix(path, "/goals")
		s.handleSessionGoals(w, r, sessionID)
		return
	}

	id := path
	if id == "" {
		http.Error(w, "not found", 404)
		return
	}

	if s.sessionStore == nil {
		http.Error(w, "session store not available", 500)
		return
	}

	dbSession, err := s.sessionStore.LoadSession(context.Background(), id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}

	switch r.Method {
	case "GET":
		jsonResponse(w, convertDBSessionToAPI(dbSession))
	case "PUT":
		var req struct {
			Name     string  `json:"name"`
			WorkDir  *string `json:"work_dir"`
			Archived *bool   `json:"archived"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if req.Name != "" {
			if err := s.sessionStore.RenameSession(context.Background(), id, req.Name); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		if req.Archived != nil {
			// 归档/取消归档：软隐藏单个字段，不删除数据，可随时切换。
			if err := s.sessionStore.SetSessionArchived(context.Background(), id, *req.Archived); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		if req.WorkDir != nil {
			// 工作目录的规则：**只能在发出第一条消息前选一次，之后固定**。
			//
			// 分界线取"有没有消息"而不是"有没有设过目录"：用户的心智是"这个
			// 对话还没开始干活，我可以挑个地方；已经聊起来了，就不能再换地方"。
			// 若按 once-set 拦，会话一旦设过目录就永久锁死，连"我选错了，退回
			// 默认目录"都做不到，默认目录（<working_dir>/chat/Chat_xxx）里的
			// 历史也就成了没人认领的孤岛。按消息数判，"开始对话"这件事本身就是
			// 唯一的分界线，且与前端只在新会话输入区给入口保持一致。
			//
			// dbSession 来自 LoadSession，消息正文随行读出，直接按它判定。
			if len(dbSession.Messages) > 0 {
				http.Error(w, "work directory is fixed once the conversation has started; start a new session in the desired directory", 409)
				return
			}

			dir := strings.TrimSpace(*req.WorkDir)
			userSet := dir != ""
			if err := s.sessionStore.UpdateWorkDir(context.Background(), id, dir, userSet); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// 目录级共享记忆 + 静态规则链：把已缓存 agent 的记忆 scope 绑定到该目录
			// 归一化键（召回/沉淀落目录桶），并开启从该目录向上发现规则文件
			// （AGENTS.md 等）的注入。dir 为空时一并清空，避免按旧目录召回。
			s.acquireAgentsMu()
			if a, ok := s.agents[id]; ok && a != nil {
				// cfgSnapshot 而非裸读 s.cfg：此处只持 agentsMu，而
				// reloadConfig/syncConfigFromDisk 会在 s.mu 下整体替换
				// s.cfg —— 无保护地读这个指针就是数据竞态
				// （hold agentsMu 再去拿 s.mu 会构成 AB-BA 死锁，所以
				// 只能走 cfgMu 这把叶子锁取快照）。
				cfg := s.cfgSnapshot()
				if (cfg != nil && cfg.Memory.Enabled) || s.cortexMgr != nil {
					var scope string
					if userSet {
						scope = normalizeDirScope(dir)
					}
					a.SetMemoryScope(scope)
				}
				if s.staticRulesEnabled() {
					a.SetRuleDir(dir)
				}
			}
			s.releaseAgentsMu()
		}
		// 回写"这一条"的最新状态，而不是只回 {"ok":true}。
		// 前端改完目录/标题后要立刻把侧栏和底栏刷成新值：若只回 ok，就得再发一次
		// GET（多一次 RTT），或者本地猜字段——后者已经出过问题（work_dir_chosen
		// 猜错导致底栏显示"未设置"）。这里直接给权威结果。
		//
		// 但摘要接口刻意不带 Preview（见 convertSessionSummaryToAPI），改了标题
		// 却把预览冲成空串就是回归；所以补上刚从 dbSession 拿到的预览。
		if sm, ok, serr := s.sessionStore.GetSessionSummary(context.Background(), id); serr == nil && ok {
			apiSess := convertSessionSummaryToAPI(sm)
			if apiSess != nil {
				apiSess.Preview = session.DeriveSessionMeta(dbSession.Messages).Preview
				jsonResponse(w, apiSess)
				return
			}
		}
		// 摘要取不到（极端竞态：刚被删）时不报错，保持旧契约，避免把一次成功的
		// 写入变成一次前端可见的失败。
		jsonResponse(w, map[string]bool{"ok": true})
	case "DELETE":
		var req struct {
			DeleteFiles bool `json:"delete_files"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		s.sessionStore.DeleteSession(context.Background(), id)
		s.acquireAgentsMu()
		delete(s.agents, id)
		s.releaseAgentsMu()

		if req.DeleteFiles {
			if dbSession.WorkDir != "" && !dbSession.WorkDirUserSet {
				s.cleanupSessionWorkDir(dbSession.WorkDir)
			} else if dbSession.WorkDir != "" {
				// User-set workdir: never remove the directory itself, but
				// still release the materialized attachment copies.
				os.RemoveAll(filepath.Join(dbSession.WorkDir, workdirAttachmentsDir))
			}
			// Always try to clean per-session uploads so deleting a chat also
			// releases disk space used by its attachments.
			s.cleanupSessionUploads(id)
		}

		jsonResponse(w, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleSessionReset(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}

	// Reset agent for this session
	s.acquireAgentsMu()
	delete(s.agents, sessionID)
	s.releaseAgentsMu()

	// Reset session messages in DB
	if s.sessionStore != nil {
		if sess, err := s.sessionStore.LoadSession(context.Background(), sessionID); err == nil {
			sess.Messages = []types.Message{}
			sess.InputTokens = 0
			sess.OutputTokens = 0
			sess.CacheReadTokens = 0
			sess.UpdatedAt = time.Now()
			s.sessionStore.SaveSession(context.Background(), sess)
		}
	}

	jsonResponse(w, map[string]bool{"ok": true})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		limitStr := r.URL.Query().Get("limit")
		offsetStr := r.URL.Query().Get("offset")

		limit := 20
		if limitStr != "" {
			if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
				limit = l
			}
		}
		offset := 0
		if offsetStr != "" {
			if o, err := strconv.Atoi(offsetStr); err == nil && o >= 0 {
				offset = o
			}
		}

		if s.sessionStore == nil {
			jsonResponse(w, map[string]interface{}{"sessions": []Session{}, "total": 0, "limit": limit})
			return
		}

		// 走轻量摘要查询：不读 messages 大字段，LIMIT/OFFSET 下推到 SQL。
		//
		// 旧实现是 ListSessions 把全表（含每个会话的全部消息 JSON）读出来、
		// 反序列化、再在内存里切片取 20 条 —— 取一页也要付"全部会话 × 全部消息"
		// 的代价，且随会话数与消息体量线性放大。首屏侧栏还要按目录分组拉全量，
		// 放大倍数更明显。
		//
		// archived 过滤：?archived=1 只看已归档（chat 页"已归档"视图的数据源），
		// 缺省只看未归档（默认侧栏）。总数字段 total 与过滤条件同源，
		// 前端按它判断 hasMore，两者必须一致。
		archivedFilter := 0
		if r.URL.Query().Get("archived") == "1" {
			archivedFilter = 1
		}
		summaries, total, err := s.sessionStore.ListSessionSummaries(r.Context(), limit, offset, archivedFilter)
		if err != nil {
			jsonResponse(w, map[string]interface{}{"sessions": []Session{}, "total": 0, "limit": limit})
			return
		}

		apiSessions := make([]*Session, 0, len(summaries))
		for _, sm := range summaries {
			apiSessions = append(apiSessions, convertSessionSummaryToAPI(sm))
		}

		// offset 超出总数时回显钳制后的值（与旧实现一致；查询本身由 SQL 返回空页）
		if offset > total {
			offset = total
		}

		jsonResponse(w, map[string]interface{}{
			"sessions": apiSessions,
			"total":    total,
			"limit":    limit,
			"offset":   offset,
		})
	case "POST":
		var req struct {
			Name     string `json:"name"`
			Title    string `json:"title"`
			Model    string `json:"model"`
			Platform string `json:"platform"`
			WorkDir  string `json:"work_dir"`
		}
		// Allow empty body for simple session creation
		if r.ContentLength > 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid request", 400)
				return
			}
		}

		now := time.Now()
		name := req.Name
		if name == "" {
			name = req.Title
		}
		if name == "" {
			name = fmt.Sprintf("Chat %s", now.Format("2006-01-02 15:04"))
		}

		sessionID := uuid.New().String()
		platform := req.Platform
		if platform == "" {
			platform = "web"
		}
		model := req.Model
		cfgSnap := s.cfgSnapshot()
		profileName := ""
		if cfgSnap != nil {
			profileName = cfgSnap.Profile
			if model == "" {
				model = cfgSnap.GetCurrentModel()
			}
		}

		workDir := req.WorkDir
		workDirUserSet := false
		if workDir == "" {
			workDir = s.getSessionWorkDir(sessionID, name)
		} else {
			workDirUserSet = true
		}

		if err := s.ensureSessionWorkDir(workDir); err != nil {
			http.Error(w, "failed to create session workdir: "+err.Error(), 500)
			return
		}

		newSession := &session.Session{
			ID:             sessionID,
			Profile:        profileName,
			Platform:       platform,
			Model:          model,
			WorkDir:        workDir,
			WorkDirUserSet: workDirUserSet,
			// 创建时就带了目录（侧栏目录分组「＋」、同目录会话面板「＋」），
			// 说明这个目录是用户选的，要标成 chosen，否则前端会当成系统默认目录。
			WorkDirChosen:   workDirUserSet,
			Messages:        []types.Message{},
			InputTokens:     0,
			OutputTokens:    0,
			CacheReadTokens: 0,
			CreatedAt:       now,
			UpdatedAt:       now,
		}

		if s.sessionStore != nil {
			if err := s.sessionStore.SaveSession(context.Background(), newSession); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}

		apiSess := convertDBSessionToAPI(newSession)
		if apiSess != nil {
			apiSess.Title = name
			apiSess.Model = req.Model
		}
		jsonResponse(w, apiSess)
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// SessionDirGroup groups sessions that share a working directory the user
// explicitly set at least once (chat 页面"按工作目录查看会话"的弹层数据源)。
type SessionDirGroup struct {
	Dir      string     `json:"dir"`
	Sessions []*Session `json:"sessions"`
	// IsDefaultDir 表示这一组的目录**不是用户选的**，而是系统按会话自动分配的
	// `<全局工作目录>/chat/<会话名>-<短ID>`——每个会话各占一个目录，天然是"一组一会话"。
	// 前端据此不再把它当成"可展开的同目录会话"（展开后永远只有自己，毫无信息量），
	// 只提供"打开所在文件夹"。由 handleSessionsDirGroups 计算，不来自数据库。
	IsDefaultDir bool `json:"is_default_dir"`
}

// handleSessionsDirGroups aggregates web sessions whose working directory was
// user-set, grouped by directory (newest activity first within each group).
// 只统计用户显式设置过工作目录的会话，网关/TUI 等平台的会话不参与分组。
func (s *Server) handleSessionsDirGroups(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	empty := map[string]interface{}{"groups": []SessionDirGroup{}, "total_sessions": 0}
	if s.sessionStore == nil {
		jsonResponse(w, empty)
		return
	}

	// 同样走轻量摘要：这个接口本身就是全量返回，若还带上每个会话的全部消息，
	// 打开"按目录查看会话"面板会非常重。
	summaries, err := s.sessionStore.ListSessionSummariesByUserWorkDir(r.Context())
	if err != nil {
		jsonResponse(w, empty)
		return
	}

	// 按规范化路径聚合（清理尾部分隔符等），组内按最近活动倒序
	byDir := map[string][]*Session{}
	total := 0
	for _, sm := range summaries {
		apiSess := convertSessionSummaryToAPI(sm)
		if apiSess == nil || strings.TrimSpace(apiSess.WorkDir) == "" {
			continue
		}
		key := filepath.Clean(apiSess.WorkDir)
		byDir[key] = append(byDir[key], apiSess)
		total++
	}

	groups := make([]SessionDirGroup, 0, len(byDir))
	for dir, list := range byDir {
		sort.Slice(list, func(i, j int) bool { return list[i].LastActive > list[j].LastActive })
		groups = append(groups, SessionDirGroup{Dir: dir, Sessions: list})
	}
	// 组间按组内最近一条会话的活动时间排序（最新在前）
	sort.Slice(groups, func(i, j int) bool {
		ai, bj := groups[i].Sessions, groups[j].Sessions
		if len(ai) == 0 {
			return false
		}
		if len(bj) == 0 {
			return true
		}
		return ai[0].LastActive > bj[0].LastActive
	})

	// 标出"系统自动分配的会话目录"：组里所有会话的目录都是会话级默认目录
	// （chosen=false）才算。用户显式选过的目录即使只有一个会话，也是真实目录。
	for _, g := range groups {
		allDefault := true
		for _, sess := range g.Sessions {
			if sess.WorkDirChosen {
				allDefault = false
				break
			}
		}
		g.IsDefaultDir = allDefault
	}

	jsonResponse(w, map[string]interface{}{
		"groups":         groups,
		"total_sessions": total,
	})
}

// handleSessionsBatch POST /api/sessions/batch —— 会话批量操作。
//
//	body: { "action": "archive" | "unarchive" | "delete", "ids": [...], "delete_files": bool }
//
// 与前端循环调单条接口相比，这里的好处不只是省往返：
//   - archive/unarchive 走单条 SQL（SetSessionsArchived），天然原子；
//   - delete 复用与单个 DELETE 完全相同的清理逻辑（工作目录/附件/上传文件），
//     但逐条独立执行、单条失败不影响其余条目，失败的 id 与原因逐条回给前端。
func (s *Server) handleSessionsBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sessionStore == nil {
		http.Error(w, "session store not available", 500)
		return
	}

	var req struct {
		Action      string   `json:"action"`
		IDs         []string `json:"ids"`
		DeleteFiles bool     `json:"delete_files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	if len(req.IDs) == 0 {
		http.Error(w, "ids required", 400)
		return
	}

	type batchFailure struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}

	switch req.Action {
	case "archive", "unarchive":
		affected, err := s.sessionStore.SetSessionsArchived(r.Context(), req.IDs, req.Action == "archive")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonResponse(w, map[string]interface{}{
			"ok":       true,
			"affected": affected,
		})

	case "delete":
		affected := 0
		var failed []batchFailure
		for _, id := range req.IDs {
			dbSession, err := s.sessionStore.LoadSession(context.Background(), id)
			if err != nil {
				// 与单条 DELETE 的语义对齐：会话不存在视为已删除成功，
				// 重复提交 / 并发删除不该让整批操作报错。
				affected++
				continue
			}
			if err := s.sessionStore.DeleteSession(context.Background(), id); err != nil {
				failed = append(failed, batchFailure{ID: id, Error: err.Error()})
				continue
			}
			affected++
			s.acquireAgentsMu()
			delete(s.agents, id)
			s.releaseAgentsMu()

			if req.DeleteFiles {
				if dbSession.WorkDir != "" && !dbSession.WorkDirUserSet {
					s.cleanupSessionWorkDir(dbSession.WorkDir)
				} else if dbSession.WorkDir != "" {
					os.RemoveAll(filepath.Join(dbSession.WorkDir, workdirAttachmentsDir))
				}
				s.cleanupSessionUploads(id)
			}
		}
		jsonResponse(w, map[string]interface{}{
			"ok":       true,
			"affected": affected,
			"failed":   failed,
		})

	default:
		http.Error(w, "unknown action: "+req.Action, 400)
	}
}

// chatPayload 是提交一条聊天消息的公共请求体（/stream 与 /messages 共用）。
type chatPayload struct {
	Content   string   `json:"content"`
	Images    []string `json:"images"`
	ImageURLs []string `json:"imageUrls"` // uploaded /api/uploads/ path per image (same order) — used as the persisted reference
	// 每张图片的原始文件名（与 images 同序）。图片走多模态通道，不在 files
	// 里，落库时要靠它把「缩略图旁边显示什么名字」记下来；缺省时后端会回查
	// uploads 元数据兜底（见 uploadDisplayName）。
	ImageNames []string `json:"imageNames"`
	// RetryOf 是「重新发送」的原排队项 id（可空）。带上它表示这是一次重发，
	// 服务端在入队前先摘掉原条目，避免两条同内容消息被查重逻辑合并成一条
	// 而让重发看起来毫无效果。见 handleSessionStream 里的处理。
	RetryOf string `json:"retry_of"`
	// Guide 为 true 表示这是一条「引导」消息：当前回合在跑时注入运行中的
	// 回合（模型在下一次 LLM 调用前看到，生成不被打断）；没有回合在跑或
	// 带附件时回落为普通入队。仅 /messages 处理该标志，仅纯文本有效。
	Guide bool `json:"guide"`
	Files []struct {
		Name     string `json:"name"`
		Filename string `json:"filename"`
		URL      string `json:"url"`
		Data     string `json:"data"` // legacy base64 data URL — kept for back-compat only
	} `json:"files"`
	// References 是「引用到对话」的工作区文件清单（可空）。与 Files 的本质
	// 区别：这些文件本来就在会话工作区里，不经过 uploads，也不需要读取或
	// 复制内容——只把路径注入提示词，模型用文件工具（沙箱在工作目录内）
	// 直接读取。Path 为工作区内文件的路径（通常来自 /api/fs/list 的 entry）。
	References []chatFileRef `json:"references"`
}

// chatFileRef 是一条工作区文件引用（「引用到对话」）。fsRefMime 用于把这类
// 引用在落库附件里与真实上传附件区分开：url 字段存的是文件系统路径，
// 前端预览时据此走 fsPath 通道而不是 uploads 票据通道。
type chatFileRef struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// fsRefMime 标记「工作区文件引用」伪附件的 MIME；与前端 sessions.ts 的
// FSREF_MIME 保持一致，改任一侧都必须同步另一侧。
const fsRefMime = "application/x-fsref"

// parsedChatPayload 是 chatPayload 解析后的结果：模型可见的 content parts、
// 落库用的引用、以及需要在执行前物化到工作目录的附件。
type parsedChatPayload struct {
	content            string
	contentParts       []types.ContentPart
	imageURLRefs       []string
	imageNames         []string
	pendingMaterialize []uploadToMaterialize
	// retryOf 见 chatPayload.RetryOf。
	retryOf string
	// guide 见 chatPayload.Guide。
	guide bool
}

// parseChatPayload 解析请求体并构建 content parts。
//
// 这段逻辑原本内联在 handleSessionStream 里；/messages 的 POST 也需要同样的
// 处理（它同样是"提交一条消息"，只是不等结果），因此抽出来共用，
// 避免两个入口对附件/图片的处理出现分叉。
// errMsg 非空表示是调用方应回给客户端的 4xx 校验错误。
func (s *Server) parseChatPayload(r *http.Request, sessionID string) (*parsedChatPayload, string) {
	var payload chatPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		return nil, "failed to decode payload: " + err.Error()
	}

	out := &parsedChatPayload{content: payload.Content, retryOf: payload.RetryOf, guide: payload.Guide}

	// Parse images from JSON body field. Inline base64 payloads are capped —
	// they ride in the request body, get embedded into the agent history for
	// every subsequent turn, and would otherwise let a handful of large
	// screenshots blow past the 16 MiB body limit and the model's context.
	const (
		maxImagesPerMessage  = 8
		maxImagePayloadBytes = 12 << 20 // 12 MiB of base64 payload in total
	)
	uploadsDir := s.uploadsRoot()
	if len(payload.Images) > 0 {
		if len(payload.Images) > maxImagesPerMessage {
			return nil, fmt.Sprintf("too many images: %d attached, max %d per message", len(payload.Images), maxImagesPerMessage)
		}
		totalImageBytes := 0
		for i, imgURL := range payload.Images {
			if imgURL == "" {
				continue
			}
			if idx := strings.Index(imgURL, ","); idx >= 0 {
				totalImageBytes += len(imgURL) - idx - 1
			} else {
				totalImageBytes += len(imgURL)
			}
			if totalImageBytes > maxImagePayloadBytes {
				return nil, "images too large: total inline payload exceeds 12 MiB — please attach fewer or smaller images"
			}
			ref := ""
			if i < len(payload.ImageURLs) {
				ref = payload.ImageURLs[i]
			}
			name := ""
			if i < len(payload.ImageNames) {
				name = payload.ImageNames[i]
			}
			out.contentParts = append(out.contentParts, types.ContentPart{
				Type:     "image_url",
				ImageURL: &types.MediaURL{URL: imgURL},
			})
			out.imageURLRefs = append(out.imageURLRefs, ref)
			out.imageNames = append(out.imageNames, name)
			// 图片同样物化到会话工作目录：文件工具被沙箱在工作目录里，没有
			// 这份副本，不支持视觉的模型（以及需要用工具处理图片的场景）
			// 对这张图就彻底无能为力；用户也会期望"发过的文件在目录里能看到"。
			if ref != "" {
				if local := resolveUploadLocalPath(uploadsDir, ref); local != "" {
					out.pendingMaterialize = append(out.pendingMaterialize, uploadToMaterialize{
						Name: name, Src: local,
					})
				}
			}
		}
	}

	// Parse files from JSON body field. Priority for resolving content:
	//   1. Filename-based lookup on local uploads (most common path — file is
	//      already on disk from /api/upload).
	//   2. Direct data URL provided by the client (legacy fallback; not used
	//      by the current frontend).
	//   3. Fetch external URL (when uploaded somewhere else).
	// All payloads live in the request body — the URL stays clean.
	// （uploadsDir 已在上方图片解析处取得，此处直接复用。）
	// 需要在回合开始前物化到会话工作目录的附件（agent 的文件工具被限制在
	// 工作目录内，够不到 <magicHome>/uploads 根目录）。物化在入队前完成，
	// 保证排队时间再长也不受上传目录清理影响。
	for _, f := range payload.Files {
		var dataURL string
		handled := false // set when we already emitted a content part for this file

		switch {
		case f.Filename != "":
			// Resolve relative path "/api/uploads/<session>/<file>" into a
			// real file by stripping the prefix.
			localName := f.Filename
			if f.URL != "" {
				idx := strings.IndexAny(f.URL, "?")
				clean := f.URL
				if idx >= 0 {
					clean = clean[:idx]
				}
				if strings.HasPrefix(clean, "/api/uploads/") {
					localName = strings.TrimPrefix(clean, "/api/uploads/")
				}
			}
			localName = filepath.Base(localName)
			// search the per-session bucket first, then _shared, then flat root
			candidates := []string{
				filepath.Join(uploadsDir, sessionID, localName),
				filepath.Join(uploadsDir, "_shared", localName),
				filepath.Join(uploadsDir, localName),
			}
			for _, candidate := range candidates {
				data, err := os.ReadFile(candidate)
				if err == nil {
					// Remember for workdir materialization: the agent's file
					// tools are sandboxed to the workdir and cannot reach the
					// uploads root, so we copy the file over at stream time.
					out.pendingMaterialize = append(out.pendingMaterialize, uploadToMaterialize{Name: f.Name, Src: candidate})
					// Office/PDF/RTF 文档对 LLM 不可读（二进制/压缩容器）——在这里
					// 抽取成纯文本，模型拿到真实内容而不是一段 base64，也不用再
					// 去文件系统里找一个它够不到的文件。
					if parsed, ok := parseOfficeText(f.Name, data); ok {
						payloadText := fmt.Sprintf("（以下内容从附件 %s 自动提取）\n\n%s", f.Name, parsed)
						out.contentParts = append(out.contentParts, types.ContentPart{
							Type: "file",
							File: &types.FileInfo{
								Name:     f.Name,
								MimeType: "text/plain",
								URL:      f.URL,
								Contents: "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte(payloadText)),
							},
						})
						handled = true
						break
					}
					mimeType := mimeFromFilename(f.Name)
					// Extensionless or unknown files (LICENSE, Makefile, .bin
					// fallbacks...) stay at octet-stream here. Sniff the real
					// content and override so convertFilePart doesn't file
					// them under "binary — not readable" and drop the payload.
					if mimeType == "application/octet-stream" && len(data) > 0 {
						sniffed := http.DetectContentType(data[:min(len(data), 512)])
						if i := strings.Index(sniffed, ";"); i >= 0 {
							sniffed = strings.TrimSpace(sniffed[:i])
						}
						switch {
						case strings.HasPrefix(sniffed, "text/"):
							// Normalize: isText() matches on exact map keys,
							// and only "text/plain"/"text/html" are listed.
							if sniffed == "text/html" || sniffed == "text/plain" {
								mimeType = sniffed
							} else {
								mimeType = "text/plain"
							}
						case sniffed != "application/octet-stream":
							// image/*, application/pdf etc. — trust the sniff.
							mimeType = sniffed
						}
					}
					base64Data := base64.StdEncoding.EncodeToString(data)
					dataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, base64Data)
					break
				}
			}
		case f.Data != "":
			// Legacy fallback: client supplied a data URL directly.
			dataURL = f.Data
		case f.URL != "":
			// External URL — fetch via the default client. We deliberately
			// do NOT forward the request's Authorization header here, since
			// it's our own dashboard token and the external service wouldn't
			// understand it.
			resp, err := http.Get(f.URL)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
					base64Data := base64.StdEncoding.EncodeToString(data)
					dataURL = fmt.Sprintf("data:application/octet-stream;base64,%s", base64Data)
				}
			}
		}

		if handled {
			continue
		}

		if dataURL != "" {
			// Derive the final mime (dataURL prefix wins — it reflects both
			// extension and sniff) and carry size/mime into FileInfo so
			// provider/convert doesn't re-guess from the filename alone.
			finalMime := "application/octet-stream"
			if strings.HasPrefix(dataURL, "data:") {
				if rest := dataURL[5:]; strings.Contains(rest, ";") {
					finalMime = rest[:strings.Index(rest, ";")]
				}
			}
			out.contentParts = append(out.contentParts, types.ContentPart{
				Type: "file",
				File: &types.FileInfo{
					Name:     f.Name,
					MimeType: finalMime,
					URL:      f.URL,
					Contents: dataURL,
				},
			})
		}
	}

	// 引用工作区文件（「引用到对话」）：注入两类部件，均追加在末尾（不参与
	// 图片/文件的既有下标对齐——stripInlineMediaParts 与 persistedContentParts
	// 的 imgIdx 只按顺序数 image 部件，追加在尾部是安全的）：
	//   1. 伪 file 部件（mime = fsRefMime，只带名字与路径，无内容）：
	//      落库后回放时 convertDBMessagesToAPI 会把它带回 msg.files，
	//      前端渲染成可点击的文件 chip，预览走 fsPath 通道。
	//   2. 路径清单摘要 text 部件：明确告诉模型这些文件在哪个路径、
	//      用文件工具直接读取。回放时 text 部件不会渲染进用户气泡。
	refs := make([]chatFileRef, 0, len(payload.References))
	for _, ref := range payload.References {
		if ref.Path == "" {
			continue
		}
		refs = append(refs, ref)
	}
	if len(refs) > 0 {
		for _, ref := range refs {
			out.contentParts = append(out.contentParts, types.ContentPart{
				Type: "file",
				File: &types.FileInfo{
					Name:     ref.Name,
					MimeType: fsRefMime,
					URL:      ref.Path,
				},
			})
		}
		lines := make([]string, 0, len(refs))
		for _, ref := range refs {
			lines = append(lines, fmt.Sprintf("- %s → %s", ref.Name, ref.Path))
		}
		// String literals in English (project convention), model-facing only.
		out.contentParts = append(out.contentParts, types.ContentPart{
			Type: "text",
			Text: "The user referenced the following workspace files in this message. " +
				"They already exist in the session working directory — read/process them " +
				"directly with your file tools when needed:\n" + strings.Join(lines, "\n"),
		})
	}

	return out, ""
}

// handleSessionStream POST /api/sessions/{id}/stream
//
// 语义（改造后）：
//   - 普通模式：把消息放入会话队列，然后保持 SSE 连接监听该会话的事件总线，
//     转发回合事件直到本回合结束（done）。回合由队列 worker 串行执行，
//     一个会话永远只有一个回合在跑，后续消息排队等待。
//   - 附着模式（?attach=1）：不提交消息，只把连接挂到事件总线，用于断线
//     （手机切后台）或回合进行中打开页面时续接实时输出。
//
// 之所以不再在 handler 里同步跑 agent：handler 的生命周期受 HTTP 连接
// 约束，而回合的生命周期只受超时与用户停止约束。排队功能要求"提交"与
// "执行"解耦——提交请求可以立刻返回，回合在后台按 FIFO 串行执行。
func (s *Server) handleSessionStream(w http.ResponseWriter, r *http.Request, sessionID string) {
	// Only POST is allowed. The frontend previously used GET with everything
	// stuffed into query params (token, base64 file contents, etc.) which leaks
	// secrets via browser history, Referer, reverse-proxy access logs, and
	// hits URL-length limits. POST keeps the payload in the body and lets us
	// authenticate via the Authorization header instead of the URL.
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if s.provider == nil {
		http.Error(w, "LLM provider not configured. Please add a provider in Models page.", 400)
		return
	}

	// Cap body size to a reasonable limit. 16 MiB is well above any realistic
	// chat payload but stops a malicious caller from streaming 10 GB into us.
	const maxStreamBodyBytes = 16 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxStreamBodyBytes)
	defer r.Body.Close()

	// 附着模式：只把连接挂到会话的事件总线上，不发送新消息（见下方说明）。
	attach := r.URL.Query().Get("attach") == "1"

	// Validate that we have at least content or media to send. 附着模式下
	// 不带消息，因此该校验只对普通发送生效。
	if !attach {
		if s.provider == nil {
			http.Error(w, "LLM provider not configured. Please set up a provider in Settings.", http.StatusServiceUnavailable)
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Disable server-wide WriteTimeout for SSE streams (long-running connections)
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", 500)
		return
	}

	sseW := newSSEWriter(w, flusher)
	writeSSE := sseW.Write
	// Close 的 defer 必须紧跟创建点注册：附着模式（attach=1）的所有 return
	// 都在下面很靠前的位置，曾经把 defer 写在普通模式分支里，附着模式一断开
	// （用户点停止/切后台掐掉连接）就直接 return，run() goroutine 永远收不到
	// close(ch)，泄漏着已返回请求的 http.ResponseWriter。连接被 net/http
	// 回收复用后，泄漏 goroutine 再对旧 response 写/Flush 就是 nil 指针
	// panic——直接杀死整个后端进程（桌面壳重启并重载窗口，用户看到
	// "打断后再完成，整个界面刷新、当前会话切到空白页"）。
	defer sseW.Close()

	// ------------------------------------------------------------------
	// 附着模式（?attach=1）：不发送任何新消息，只是把当前 SSE 连接挂到该
	// 会话的事件总线上，用于断线（手机切后台）或回合进行中打开页面时续接
	// 实时输出。没有回合在跑时不发 done，连接由 keepAlive 维持，直到客户端
	// 主动断开——前端若在附着期间发消息会关闭旧连接并以普通模式重开。
	// ------------------------------------------------------------------
	if attach {
		queue := s.sessionQueueFor(sessionID)

		// 先登记 sink（并按位点补发），再写 connected。
		//
		// 顺序不能颠倒：若先写 connected 再登记 sink，两步之间产生的事件
		// 既不在补发范围（sink 还没进 sinks 表，appendEvent 不会投递给它），
		// 也不会被后续 forwardTurnEvents 读到，客户端凭空丢掉一段正文。
		since := parseSinceParam(r)
		snk, resync := queue.addSinkFrom(since)
		defer func() {
			snk.cancel()
			queue.closeSink(snk)
		}()

		writeSSE("data: {\"type\":\"connected\"}\n\n")
		if resync {
			writeSSE(sseResyncPayload(since))
		}

		streamCtx, streamCancel := context.WithCancel(context.Background())
		defer streamCancel()
		startSSEClientWatch(r.Context(), streamCancel)

		if queue.snapshot().running {
			// 回合正在进行：只挂监听，实时事件照常转发（不发 done——
			// 本连接是附着者，回合结果由回合自身的结束信号负责）。
			// 补发的事件已在 sink 缓冲里，会被一并按序写出。
			s.forwardTurnEvents(streamCtx, writeSSE, snk)
			return
		}

		// 空闲：先把补发的事件冲刷出去，再报 started=false。
		//
		// 顺序不能反：started=false 描述的是"此刻没有回合在跑"，而补发里可能
		// 恰好含有一条 stream_started（断线期间新回合已经开始）。若先报空闲，
		// 前端会先切到空闲态、再被补发的事件切回执行态，白闪一下。
		if !flushPendingEvents(writeSSE, snk) {
			return
		}
		writeSSE("data: {\"type\":\"stream_started\",\"started\":false}\n\n")
		s.keepAlive(streamCtx, writeSSE, snk)
		return
	}

	parsed, errMsg := s.parseChatPayload(r, sessionID)
	if parsed == nil {
		writeSSE("data: " + sseErrorPayload(fmt.Errorf("%s", errMsg)) + "\n\n")
		return
	}
	if parsed.content == "" && len(parsed.contentParts) == 0 {
		writeSSE("data: " + sseErrorPayload(fmt.Errorf("content or media required")) + "\n\n")
		return
	}

	// 重发（retry）：这一条是某条排队消息被用户点「重新发送」后再提交的，
	// 服务端在入队前先把原条目摘掉。
	//
	// 为什么要服务端来摘：前端点重发时原条目在队列里是"活的"，两条内容相同
	// 的消息会被 enqueueChatTurn 的查重逻辑合并成一条，用户看到的现象是
	// "点了重发但什么都没发生"。所以必须让服务端原子地完成
	// 「摘掉旧的 + 放入新的」——放在前端做（先 DELETE 再提交）会留下一个
	// 窗口：DELETE 成功而提交失败，消息就凭空消失了。
	retryOf := parsed.retryOf
	if retryOf != "" {
		if q := s.lookupSessionQueue(sessionID); q != nil {
			q.dropItem(retryOf)
		}
	}

	aiAgent := s.getOrCreateAgent(sessionID)
	if aiAgent == nil {
		writeSSE("data: " + sseErrorPayload(errProviderNotConfigured{}) + "\n\n")
		return
	}

	// Inject the session's working directory into the turn run context.
	// 解析阶段就固定下来：排队消息可能在很久以后才被执行，期间用户可能改了
	// 会话的工作目录——一条消息的工作目录必须与发送它的那一刻一致。
	turnRun := &turnRunCtx{fileOps: NewTurnFileOpTracker()}
	if s.sessionStore != nil {
		if sess, err := s.sessionStore.LoadSession(context.Background(), sessionID); err == nil {
			turnRun.workDir = sess.WorkDir
			turnRun.workDirUserSet = sess.WorkDirUserSet
		}
	}

	// Materialize uploaded attachments into the session workdir so the model's
	// file tools (sandboxed to the workdir) can read them. The canonical copies
	// under <magicHome>/uploads stay untouched — they remain the source of
	// truth for GC and audit. 必须在入队前完成：排队项若携带上传引用，
	// 文件可能在真正执行前被清理，届时再物化就晚了。
	var materializeSummary string
	if len(parsed.pendingMaterialize) > 0 {
		materializeSummary = materializeUploads(parsed.pendingMaterialize, turnRun.workDir)
		if materializeSummary == "" {
			// 工作目录不可用（尚未创建？）：至少把服务器的规范路径告诉模型。
			lines := make([]string, 0, len(parsed.pendingMaterialize))
			for _, it := range parsed.pendingMaterialize {
				lines = append(lines, fmt.Sprintf("- %s → %s", it.Name, it.Src))
			}
			materializeSummary = "附件已保存在以下服务器路径（工作目录暂不可用，如需读取请告知用户）：\n" + strings.Join(lines, "\n")
		}
	}

	// 落库用的 content parts 在此处（入队前）算好：队列项里保留的是轻量引用，
	// 而 persistedContentParts 需要把 inline 载荷换成上传路径引用。
	persistedParts := persistedContentParts(parsed.contentParts, parsed.imageURLRefs, parsed.imageNames, s.uploadDisplayName)

	// inline base64 降级为轻量引用：排队项可能等上几分钟，带着几十 MB 的
	// base64 排队既占内存又会随会话落库膨胀。图片换成 "ref:" 引用部件，
	// 回合开跑时由 rehydrateMediaRefs 从磁盘还原（runQueuedTurn）。
	mediaParts := parsed.contentParts
	if slimmed := stripInlineMediaParts(parsed.contentParts, parsed.imageURLRefs, parsed.imageNames); slimmed != nil {
		mediaParts = slimmed
	}

	// 对话指令展开：/skill、/mcp 在这里被翻译成可注入模型的内容。
	// 必须在拿到 mediaParts 之后做——展开结果要拼在附件之前，且一旦命中就
	// 必须把用户正文也放进 parts（上层会丢弃 input 纯文本，见
	// chat_directives.go 的说明）。
	directive := s.expandChatDirectives(parsed.content)
	mediaParts = applyDirectiveParts(parsed.content, mediaParts, directive)
	persistedParts = applyDirectiveParts(parsed.content, persistedParts, directive)
	// 命中信息随 turnRunCtx 进回合：runQueuedTurn 开跑时合成可见的技能调用记录。
	turnRun.skillHits = directive.Skills

	// 先登记 sink，再入队。顺序不可颠倒。
	//
	// enqueueChatTurn 会顺手拉起队列 worker，而 worker 认领这条消息后**立刻**
	// 广播 stream_started。若那一刻本连接还没登记为 sink（且 since=0 没有补发
	// 任何历史事件），这条事件对本次连接而言就不存在了：前端永远不会从"排队"
	// 切到"流式"，正文照推但界面不渲染，直到 done 才突然出现整段回答，而排队
	// 气泡一直留在排队区——用户看到的就是"消息其实已经发出/执行完了，界面上
	// 还挂在排队列表里"。
	//
	// 先登记还有一个副作用是正向的：入队到登记之间不再有窗口，任何事件都必然
	// 落进补发日志或本 sink。
	queue := s.sessionQueueFor(sessionID)
	// 提交路径同样按位点登记：客户端在断线期间带着上一条连接的位点重连提交时，
	// 上一回合尾部尚未收完的事件会在这里被补上。缺了它，用户"断线后重发一条"
	// 就会让断线窗口内的事件永久消失——正文里出现一段谁都补不回来的空白。
	since := parseSinceParam(r)
	snk, resync := queue.addSinkFrom(since)
	defer func() {
		snk.cancel()
		queue.closeSink(snk)
	}()

	item, dup := s.enqueueChatTurn(sessionID, parsed.content, mediaParts, persistedParts, turnRun, materializeSummary, "")
	if item == nil {
		writeSSE("data: " + sseErrorPayload(fmt.Errorf("message not accepted, please retry")) + "\n\n")
		return
	}

	writeSSE("data: {\"type\":\"connected\"}\n\n")
	if resync {
		writeSSE(sseResyncPayload(since))
	}

	// 排队位置：入队后立刻回给前端，避免"点了发送但界面没反应"。
	if !dup {
		writeSSE(sseQueuedPayload(item, queue))
	}

	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	startSSEClientWatch(r.Context(), streamCancel)

	s.forwardTurnEvents(streamCtx, writeSSE, snk)
}

// enqueueChatTurn 把一条消息放入会话队列并确保 worker 在跑。重复提交
// （同 session 同内容、队列里已存在完全相同的待执行项）会被合并，避免
// 弱网重试在前端留下两条一模一样的排队气泡。
// contentParts 必须已经是剥离过 inline base64 的版本（调用方在拥有
// imageURLRefs/imageNames 的地方调 stripInlineMediaParts 完成）。
// turnID 为空时自生成；非空时必须由调用方保证其唯一性——目前唯一的非空
// 调用点是「引导未被消费 → 收尾回收」，它沿用引导自己的 id，使回收出的回合
// 与已落库的引导消息共用同一个 id（见 reclaimLeftoverGuides）。
// 返回 nil 表示队列正在回收（调用方应让客户端重试）。
func (s *Server) enqueueChatTurn(sessionID, content string, contentParts []types.ContentPart, persistedParts []types.ContentPart, run *turnRunCtx, materializeSummary, turnID string) (*queuedTurn, bool) {
	// 物化摘要并入 content parts，保持与改造前完全一致的模型输入顺序
	// （用户文本 → 图片/文件 → 物化摘要）。
	if materializeSummary != "" {
		contentParts = append(contentParts, types.ContentPart{Type: "text", Text: materializeSummary})
	}

	if turnID == "" {
		turnID = uuid.NewString()
	}
	item := &queuedTurn{
		id:             turnID,
		content:        content,
		contentParts:   contentParts,
		persistedParts: persistedParts,
		createdAt:      time.Now(),
		run:            run,
	}

	// 入队与 worker 拉起判定必须在**同一临界区**（chatQueuesMu）内完成。
	//
	// 拆开的写法留下过一个竞态窗口：先在锁内判定 spawnWorker（看到
	// workerLive=true，即上一回合的 worker 还活着），锁外再 enqueue——而
	// 那个 worker 可能恰好在此间隙走到生命终点：releaseWorker 把
	// workerLive 复位、发现队列为空且无监听者、把队列从 map 里回收。随后
	// 本消息带着 spawnWorker=false 入队，结果进入一个无人认领（甚至已被
	// 摘除）的队列——前端永远显示"排队中"，stream_started 永远不来。
	// 现在判定、置位、入队原子化，配合 releaseWorker 的代数守卫
	// （workerGen），两侧不再存在可交错的窗口。
	s.chatQueuesMu.Lock()
	queue := s.chatQueues[sessionID]
	if queue == nil {
		queue = newSessionQueue()
		s.chatQueues[sessionID] = queue
	}
	spawnWorker := !queue.workerLive
	if spawnWorker {
		queue.workerLive = true
		// 每次取得所有权都换代：使任何上一代残骸（含被看门狗放弃的僵尸
		// worker）的 defer releaseWorker 因代数不匹配而无操作。
		queue.workerGen++
	}

	if dupItem := queue.findDuplicate(content); dupItem != nil {
		// 命中查重：这一条不再入队。但上面刚置位 workerLive 时必须照常把
		// worker 拉起来——否则置位没有任何 goroutine 对应，队列里那条
		// 重复项无人消费，后续消息也只会堆积（弱网重试场景的"点了重发
		// 毫无反应"只是表象，队列死掉才是实质）。
		gen := queue.workerGen
		s.chatQueuesMu.Unlock()
		if spawnWorker {
			safeGo(func() { s.runQueue(sessionID, queue, gen) })
		}
		// 命中查重本身不产生新的入队动作，也就不带 enqueue 里的 cond.Signal。
		// 若此刻 worker 正挂在 cond.Wait 上（或 workerLive 标记与真实 worker
		// 状态短暂不一致），队列里那条已存在的重复项会一直没人取，用户看到
		// 的就是"点重发毫无反应"。Broadcast 对健康的 worker 是幂等空操作。
		queue.cond.Broadcast()
		return dupItem, true
	}
	// enqueue 内部会 cond.Signal 唤醒正在等待的 worker。
	//
	// 这一点是"上一条执行完后排队消息不执行"的另一半修复。worker 用
	// cond.Wait 挂起时，只有 Signal/Broadcast 能叫醒它——如果入队只是
	// 往 items 里塞一条就返回，worker 会一直睡到下一次有 sink 变动才醒。
	// 早期版本在"队列空且无监听者"的情况下 worker 已经提前 return 掉了，
	// 于是这条消息既没有 worker 认领、也没有任何人会去唤醒，永久滞留。
	queue.enqueue(item)

	gen := queue.workerGen
	s.chatQueuesMu.Unlock()

	if spawnWorker {
		safeGo(func() { s.runQueue(sessionID, queue, gen) })
	}
	return item, false
}

// findDuplicate 返回队列中内容完全相同的待执行项（仅比对文本，命中即视为
// 同一消息的重发）。
func (q *sessionQueue) findDuplicate(content string) *queuedTurn {
	if content == "" {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range q.items {
		if it.content == content {
			return it
		}
	}
	return nil
}

// forwardTurnEvents 把 sink 上的回合事件转发到这条 SSE 连接，直到客户端断开
// 或本连接不再需要（见下）。回合结束（done/error）**不再结束本次请求**。
//
// 为什么不能在第一个 done 就返回：
//
//	本会话的队列是串行多回合的。用户在上一条还在跑时又发了一条，第二条进入
//	队列等待；第一条结束时广播 done。如果这里见到 done 就 return，handler 的
//	defer 会立刻 snk.cancel() + closeSink()，sink 从队列上摘掉。紧接着 worker
//	开始执行第二条——此时队列已经一个监听者都没有，它的 stream_started 与所有
//	delta 全部落进"无人监听"的兜底路径（只写会话历史，不推给客户端）。用户
//	看到的现象正是：「消息执行完后，排队的消息没有自动发送」——其实服务端跑了，
//	只是这条连接已经死了，前端收不到任何事件。
//
// 因此这里改为：收到 done 后不返回，而是继续监听，让同一个 sink 承接后续回合。
// 退出条件交给调用方（客户端断开 / 空闲回收），见 handleSessionStream 里
// 对 sink 的 defer 清理。
// forwardTurnEvents 把 sink 上的事件逐条写出到 SSE 连接。
//
// 每条事件都带 SSE 标准的 id 字段（见 sseFrameWithID）：客户端记录最后收到
// 的序号，断线重连时用 ?since= 带回来，服务端只补发缺失的那一段。心跳帧
// 刻意不带 id——它不是事件流的一部分，客户端若把心跳当作位点推进，重连时
// 就会请求一个从未存在过的序号，把补发逻辑引向错误的位置。
func (s *Server) forwardTurnEvents(ctx context.Context, writeSSE func(string) bool, snk *turnSink) {
	// 回合执行期间必须由本函数自己发心跳。
	//
	// 曾经只有"空闲附着"路径走 keepAlive（那里有 ticker），而回合一旦开始
	// 就切到本函数、纯阻塞读 evch —— 于是一条正在跑的连接在任意静默期
	// （长工具执行、模型思考、等待审批）里一个字节都不下发。客户端无从
	// 区分"连接已死"和"回合正忙"，任何基于静默的停滞判据都会误杀健康
	// 连接：现象是长任务执行中被反复拆线重连，最后靠轮询整表替换收尾，
	// 用户看到的就是"整个页面刷新了一下"。
	//
	// 心跳帧刻意不带 id（见 sseFrameWithID 的说明）：它不是事件流的一部分，
	// 不能被客户端当作位点推进。
	hb := time.NewTicker(turnKeepAliveInterval)
	defer hb.Stop()
	for {
		select {
		case ev, ok := <-snk.evch:
			if !ok {
				return
			}
			if ev.err != nil {
				if !writeSSE(sseFrameWithID(ev.seq, "data: "+sseErrorPayload(ev.err)+"\n\n")) {
					return
				}
			}
			if ev.data != "" && !writeSSE(sseFrameWithID(ev.seq, ev.data)) {
				return
			}
			if ev.done && ev.queueIdle {
				// 队列已排空：后面不会再有回合，可以安全收尾。
				//
				// 收尾前必须把丢帧信号送达。丢帧往往正是伴随尾部 delta 发生的
				// （缓冲满时先丢中间/尾部 delta，done 反而投递成功），若这里
				// 直接 return，gapCh 里那条信号就再没人消费：前端拿不到缺口
				// 通知，用残缺的 streamContent 固化消息、连接又已关闭，只能
				// 靠用户刷新看到落库的完整结果——正是"渲染一半"的最典型路径。
				flushGapSignal(snk, writeSSE)
				return
			}
			// ev.done 但队列非空：留在循环里等下一条的 stream_started。
		case <-snk.gapCh:
			// appendEvent 被动丢弃了事件：通知前端按位点续传，把缺口补回来。
			if !writeSSE(sseGapPayload()) {
				return
			}
		case <-hb.C:
			if !writeSSE("data: {\"type\":\"ping\"}\n\n") {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// flushGapSignal 非阻塞地排空 sink 上的丢帧信号并写一条 stream_gap 帧。
//
// 调用点是"连接即将关闭"的收尾处：此刻若还有未被消费的 gapCh 信号，
// 不补发就再也没有机会了（前端会带着残缺正文永久停在半截）。写失败
// 一律忽略——连接本就要关闭，对端是否已走不影响收尾。
func flushGapSignal(snk *turnSink, writeSSE func(string) bool) {
	select {
	case <-snk.gapCh:
		writeSSE(sseGapPayload())
	default:
	}
}

// startSSEClientWatch 监视客户端是否断开。回合与连接已解耦：断开只意味着
// "没人看这条流了"，不取消回合；这里只是让读事件的循环尽快退出，避免
// handler goroutine 与 SSE 连接泄漏。
func startSSEClientWatch(rctx context.Context, cancel context.CancelFunc) {
	safeGo(func() {
		<-rctx.Done()
		cancel()
	})
}

// ============================================================================
// SSE payload helpers
// ============================================================================

func sseErrorPayload(err error) string {
	b, _ := json.Marshal(map[string]string{"error": err.Error()})
	return string(b)
}

// sseFrameWithID 给一条已经分好帧的事件（形如 "data: {...}\n\n"）加上 SSE
// 标准的 id 行：
//
//	id: 42
//	data: {...}
//
// 客户端据此维护"我已收到的最大事件序号"，断线重连时用 ?since=42 请求补发。
//
// data 为空时返回空串：绝不写出一条只有 id 没有内容的帧。那种帧会让客户端
// 把位点推进到一条它其实没看到任何内容的事件上，重连时服务端从那里往后补，
// 于是这条事件的正文永久丢失。
func sseFrameWithID(seq uint64, data string) string {
	if data == "" {
		return ""
	}
	return "id: " + strconv.FormatUint(seq, 10) + "\n" + data
}

// flushPendingEvents 非阻塞地把 sink 上已经到达的事件写出去，返回 false
// 表示客户端已断开（写失败）。
//
// 非阻塞（default 分支）是刻意的：调用点在"空闲附着"路径上，此刻不应有持续
// 的事件流，排空之后立即返回即可。若真有并发事件在排空之后才到达，交给紧随
// 其后的 keepAlive 循环消费——那条路径同样会读 sink，不会丢事件。
func flushPendingEvents(writeSSE func(string) bool, snk *turnSink) bool {
	for {
		select {
		case ev, ok := <-snk.evch:
			if !ok {
				return false
			}
			if ev.err != nil {
				if !writeSSE(sseFrameWithID(ev.seq, "data: "+sseErrorPayload(ev.err)+"\n\n")) {
					return false
				}
			}
			if ev.data != "" && !writeSSE(sseFrameWithID(ev.seq, ev.data)) {
				return false
			}
		default:
			return true
		}
	}
}

// sseResyncPayload 告诉客户端"你报的位点已经接不上了，请重新对账"。
//
// 这条事件是断线续传的诚实性保证：服务端宁可承认"这一段补不回来"，也不能
// 悄悄从日志起点开始补——前端会把残缺内容当成完整回答渲染，用户看到的就是
// 一段凭空缺失的正文，而且刷新也救不回来（服务端已无从知道缺了什么）。
// 前端收到它应当去 /running + /messages 重新拉整轮状态。
func sseResyncPayload(since uint64) string {
	b, _ := json.Marshal(map[string]interface{}{
		"type":   "resync",
		"since":  since,
		"reason": "requested event offset is no longer available; reload the turn state",
	})
	return "data: " + string(b) + "\n\n"
}

// sseGapPayload 告诉客户端"这条连接上有事件被丢弃，请按位点续传补齐"。
//
// 与 resync 的区别：resync 是位点已失效、无法补发，只能对账；gap 是事件
// 仍在补发日志里（appendEvent 先记日志再投递，丢弃只发生在投递环节），
// 客户端带着已渲染位点重连即可精确补齐整段缺口。
//
// 刻意不带 id：控制帧不参与位点推进，避免它把 rendered 推到缺口之后，
// 导致补发的事件被前端当成"已渲染"而去重丢弃。
func sseGapPayload() string {
	b, _ := json.Marshal(map[string]interface{}{
		"type":   "gap",
		"reason": "one or more events were dropped; reconnect from last rendered seq to resync",
	})
	return "data: " + string(b) + "\n\n"
}

// parseSinceParam 读取断线续传位点 ?since=N。
//
// 非法值一律按"全新连接"处理（返回 0）：宁可不补发（前端仍有 /running 对账
// 兜底），也不要因为一个畸形参数把客户端引到一个错误的位点上——那样它会
// 以为自己是连续的，从而永远不去对账。
func parseSinceParam(r *http.Request) uint64 {
	raw := strings.TrimSpace(r.URL.Query().Get("since"))
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func sseQueuedPayload(item *queuedTurn, queue *sessionQueue) string {
	b, _ := json.Marshal(map[string]interface{}{
		"type":       "queued",
		"id":         item.id,
		"content":    shortenQueuedContent(item.content),
		"position":   queue.positionOf(item.id),
		"created_at": item.createdAt.Unix(),
	})
	return "data: " + string(b) + "\n\n"
}

// positionOf 返回队列项的位置（1 起）；0 表示已经不在队列中（可能已开始执行）。
func (q *sessionQueue) positionOf(id string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, it := range q.items {
		if it.id == id {
			return i + 1
		}
	}
	return 0
}

// ============================================================================
// Attachment persistence helpers
// ============================================================================

// mimeFromFilename 按扩展名给出 MIME，未知一律 application/octet-stream，由
// 调用方决定是否再按内容嗅探修正。附件分类（文本 / 图片 / 二进制）依赖它。
func mimeFromFilename(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".json", ".yaml", ".yml", ".csv", ".xml", ".html", ".htm", ".js", ".ts", ".go", ".py", ".java", ".c", ".cpp", ".h", ".rs", ".rb", ".php", ".sh", ".css", ".sql", ".log":
		return "text/plain"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".doc":
		return "application/msword"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".docm":
		return "application/vnd.ms-word.document.macroEnabled.12"
	case ".xls":
		return "application/vnd.ms-excel"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".xlsm":
		return "application/vnd.ms-excel.sheet.macroEnabled.12"
	case ".ppt":
		return "application/vnd.ms-powerpoint"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".pptm":
		return "application/vnd.ms-powerpoint.presentation.macroEnabled.12"
	case ".rtf":
		return "application/rtf"
	case ".odt":
		return "application/vnd.oasis.opendocument.text"
	case ".ods":
		return "application/vnd.oasis.opendocument.spreadsheet"
	case ".odp":
		return "application/vnd.oasis.opendocument.presentation"
	case ".zip":
		return "application/zip"
	}
	return "application/octet-stream"
}

// imageMimeForRef 推断图片附件的 MIME：优先取 data URL 前缀（本轮请求里的图片
// 就是 data URL），落库后只剩引用路径时退回扩展名。两者都判不出时返回
// "image/*"——前端只要 startsWith("image/") 就能决定是否渲染缩略图。
func imageMimeForRef(dataURL, ref string) string {
	if strings.HasPrefix(dataURL, "data:") {
		rest := strings.TrimPrefix(dataURL, "data:")
		if i := strings.Index(rest, ";"); i > 0 {
			if m := strings.ToLower(rest[:i]); strings.HasPrefix(m, "image/") {
				return m
			}
		}
	}
	if m := mimeFromFilename(ref); strings.HasPrefix(m, "image/") {
		return m
	}
	return "image/*"
}

// persistedContentParts 把本轮内容部件转成可落库的形态：剥掉内联 base64（本轮
// 已消费完毕，几百 KB~几 MB 的 base64 存进会话库会让每次会话读取都变慢），
// 其余元信息保留。
//
// 图片刻意落成 file 部件而不是 image_url：MediaURL 没有名字字段，图片一旦只
// 剩一个 uuid 引用，回放时前端认不出它，气泡里就只剩 [文件] 占位。file 部件
// 能同时带上原始名、MIME 与引用路径，前端据此渲染缩略图 + 文件名。
// resolveName 在客户端没给名字时回查 uploads 元数据兜底（可为 nil）。
func persistedContentParts(parts []types.ContentPart, imageURLRefs, imageNames []string, resolveName func(string) string) []types.ContentPart {
	out := make([]types.ContentPart, 0, len(parts))
	imgIdx := 0
	for _, part := range parts {
		switch {
		case part.Type == "file" && part.File != nil:
			out = append(out, types.ContentPart{
				Type: "file",
				File: &types.FileInfo{
					Name: part.File.Name,
					URL:  part.File.URL,
					// MimeType kept — cheap and lets the API layer classify
					// the attachment after a session reload.
					MimeType: part.File.MimeType,
					Contents: "", // not persisted
				},
			})
		case part.Type == "image_url" && part.ImageURL != nil:
			ref, name := "", ""
			if imgIdx < len(imageURLRefs) {
				ref = imageURLRefs[imgIdx]
			}
			if imgIdx < len(imageNames) {
				name = imageNames[imgIdx]
			}
			imgIdx++
			if name == "" && resolveName != nil {
				name = resolveName(ref)
			}
			out = append(out, types.ContentPart{
				Type: "file",
				File: &types.FileInfo{
					Name:     name,
					MimeType: imageMimeForRef(part.ImageURL.URL, ref),
					URL:      ref,
				},
			})
		default:
			out = append(out, part)
		}
	}
	return out
}

// ============================================================================
// Stream lifecycle registry
//
// 回合与客户端连接解耦后（见 handleSessionStream），server 需要记录每个
// session 的队列状态，供 /running 探测（含排队深度）、/cancel 显式停止使用。
// 状态即 chatqueue.go 里的 sessionQueue：改造前这里是一个只有 cancel func
// 的全局 map，既不区分"在跑"与"排队"，也无法回答"还有几条在等"。
// ============================================================================

// handleSessionRunning GET /api/sessions/{id}/running — 前端在连接被手机
// 浏览器切后台杀掉后轮询此端点：running=true 表示回合仍在服务端执行，
// 继续等待；false 表示回合已结束，拉取 /messages 恢复完整回复。
// 同时返回队列信息，前端据此渲染"排队中"的消息并支持刷新后恢复。
func (s *Server) handleSessionRunning(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	snap := s.queueInfoFor(sessionID)
	queued := snap.items
	if queued == nil {
		queued = []queuedTurnInfo{}
	}
	// active_started_at：当前回合被认领的时刻（0=空闲）。前端据此显示
	// "当前回合已执行 X 分钟"——用户由此能判断服务端是"真的还在跑"
	// （时长持续增长）还是"其实已经结束/卡住了"，不再只能靠猜。
	var activeStartedAt int64
	if !snap.activeStartedAt.IsZero() {
		activeStartedAt = snap.activeStartedAt.Unix()
	}
	jsonResponse(w, map[string]interface{}{
		"session_id":        sessionID,
		"running":           snap.running,
		"active_id":         snap.activeID,
		"active_started_at": activeStartedAt,
		"queue_depth":       len(queued),
		"queued":            queued,
	})
}

// handleSessionCancel POST /api/sessions/{id}/cancel — 用户点"停止"时由前端
// 调用。连接解耦后，前端 abort 本地 fetch 不再能取消服务端回合，必须显式取消。
// 语义是「停止这一切」：既取消正在执行的回合，也丢弃全部排队消息——前端在
// 点停止时会同时清掉本地的排队气泡，服务端若保留队列，刷新后那些消息会
// 重新冒出来执行，与用户的意图相反。
func (s *Server) handleSessionCancel(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	res := cancelSignal{}
	if q := s.lookupSessionQueue(sessionID); q != nil {
		res = q.cancelAll()
	}
	jsonResponse(w, map[string]interface{}{
		"session_id":  sessionID,
		"cancelled":   res.active,
		"dropped":     res.pending,
		"queue_depth": 0,
	})
}

// handleSessionQueueClear POST /api/sessions/{id}/queue/clear — 只清空待发队列，
// 不打断正在执行的回合。
//
// 这是介于 /cancel（全停）与 /queue/{turnId} 删除（逐条）之间的第三种语义。
// 用户想撤掉后面排着的一串、但仍然想看当前这条回答时用它；用 /cancel 会把
// 正在生成的回答一起杀掉，逐条删又太笨。
//
// 实现上只切 q.items，不碰 q.cancel，因此运行中的回合完全无感——它照常把
// 这一轮跑完并广播 done。被丢弃的条目从未落库（persistUserMessage 是在
// 回合真正开跑时才写），所以清队列不会在会话历史里留下痕迹。
func (s *Server) handleSessionQueueClear(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dropped := 0
	if q := s.lookupSessionQueue(sessionID); q != nil {
		dropped = q.clearPending()
		// 通知其它连接（多标签页 / 手机）同步撤掉排队气泡。
		snap := q.snapshot()
		q.broadcast(turnEvent{data: sseQueueChangedPayload(sessionID, snap)})
	}
	jsonResponse(w, map[string]interface{}{
		"session_id":  sessionID,
		"dropped":     dropped,
		"queue_depth": 0,
	})
}

// handleSessionQueueContent GET /api/sessions/{id}/queue/{turnId}/content —
// 取一条排队消息的完整原文，供前端"编辑后重发"回填输入框。
//
// 为什么需要独立端点：/running 的 queued[].content 是 shortenQueuedContent
// 截到 120 字的**预览**，那是给排队列表一行显示用的。编辑要的是原文，
// 拿预览去填等于把用户写的内容悄悄砍掉大半——刷新页面后本地已无原件，
// 这个问题就必然暴露。
//
// 返回 404 表示该条已不在队列里（已被 worker 认领执行或已被删除），
// 与 PUT 的语义一致：来不及编辑了，前端应提示改用停止。
func (s *Server) handleSessionQueueContent(w http.ResponseWriter, r *http.Request, sessionID, turnID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if turnID == "" {
		http.Error(w, "not found", 404)
		return
	}
	q := s.lookupSessionQueue(sessionID)
	if q == nil {
		http.Error(w, "queued message not found", http.StatusNotFound)
		return
	}
	content, parts, ok := q.findItem(turnID)
	if !ok {
		// 不在队列里：可能已被认领（activeID 匹配）或已删除。
		snap := q.snapshot()
		if snap.activeID == turnID {
			jsonResponse(w, map[string]interface{}{
				"session_id": sessionID,
				"id":         turnID,
				"started":    true,
				"error":      "turn already started",
			})
			return
		}
		http.Error(w, "queued message not found", http.StatusNotFound)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"session_id":  sessionID,
		"id":          turnID,
		"content":     content,
		"attachments": parts,
	})
}

// handleSessionQueueItem 处理单条排队消息的编辑与删除。
//
//	DELETE /api/sessions/{id}/queue/{turnId}  — 丢弃这一条排队消息
//	PUT    /api/sessions/{id}/queue/{turnId}  — 修改这一条的内容（重发前先撤下）
//
// 只影响点名的那一条：正在执行的回合与其它排队消息都不动。若该条已经被
// worker 认领开始执行（不在 items 里了），返回 409 让前端知道"来不及改了"，
// 而不是假装删成功——前端据此可以提示用户改用停止。
func (s *Server) handleSessionQueueItem(w http.ResponseWriter, r *http.Request, sessionID, turnID string) {
	if turnID == "" {
		http.Error(w, "not found", 404)
		return
	}
	q := s.lookupSessionQueue(sessionID)
	if q == nil {
		// 队列不存在（回合早已结束 / 服务重启）→ 这条消息已经不可能执行了。
		jsonResponse(w, map[string]interface{}{
			"session_id":  sessionID,
			"id":          turnID,
			"removed":     false,
			"running":     false,
			"queue_depth": 0,
		})
		return
	}

	switch r.Method {
	case http.MethodDelete:
		removed := q.dropItem(turnID)
		snap := q.snapshot()
		// 通知其它连接刷新排队列表（多设备 / 多标签页保持一致）
		q.broadcast(turnEvent{data: sseQueueChangedPayload(sessionID, snap)})
		jsonResponse(w, map[string]interface{}{
			"session_id":  sessionID,
			"id":          turnID,
			"removed":     removed,
			"queue_depth": len(snap.items),
		})

	case http.MethodPut:
		// 先把 body 读进内存，再交给 parseChatPayload 复用同一套附件/图片处理。
		// 直接调用 parseChatPayload 需要一个 *http.Request，这里用读到的字节
		// 重建 body，保证两条路径对 content parts 的构造完全一致。
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		parsed, errMsg := s.parseChatPayload(r, sessionID)
		if errMsg != "" {
			http.Error(w, errMsg, http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(parsed.content) == "" {
			http.Error(w, "content required", http.StatusBadRequest)
			return
		}
		// 该条已被认领执行：不能改（回合已带着旧内容跑起来了）
		if !q.itemExists(turnID) {
			snap := q.snapshot()
			if snap.activeID == turnID {
				jsonResponse(w, map[string]interface{}{
					"session_id": sessionID,
					"id":         turnID,
					"updated":    false,
					"started":    true,
					"error":      "turn already started",
				})
				return
			}
			http.Error(w, "queued message not found", http.StatusNotFound)
			return
		}
		persisted := persistedContentParts(parsed.contentParts, parsed.imageURLRefs, parsed.imageNames, s.uploadDisplayName)
		ok := q.updateItem(turnID, parsed.content, parsed.contentParts, persisted)
		snap := q.snapshot()
		q.broadcast(turnEvent{data: sseQueueChangedPayload(sessionID, snap)})
		jsonResponse(w, map[string]interface{}{
			"session_id":  sessionID,
			"id":          turnID,
			"updated":     ok,
			"queue_depth": len(snap.items),
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSessionQueuePosition 处理排队消息的拖动排序。
//
//	PUT /api/sessions/{id}/queue/{turnId}/position  body: {"to": n}
//
// "to" 是队列内的目标下标（0 起，0 表示下一个执行）。越界会被夹到有效
// 区间内，前端因此不必为"拖过头"处理特例。拖动只改等待中的顺序，正在执行
// 的回合不受影响——这也是它与 /cancel 的根本区别。
//
// 队列本身仍是 FIFO 串行执行，排序只决定"下一条是谁"。为了让其它端
// （多标签页 / 手机）立刻看到新顺序，成功改动后广播 queue_changed。
func (s *Server) handleSessionQueuePosition(w http.ResponseWriter, r *http.Request, sessionID, turnID string) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if turnID == "" {
		http.Error(w, "not found", 404)
		return
	}

	var body struct {
		To int `json:"to"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}

	q := s.lookupSessionQueue(sessionID)
	if q == nil {
		// 队列已回收（回合结束 / 服务重启）：这条消息不会再执行了。
		jsonResponse(w, map[string]interface{}{
			"session_id":  sessionID,
			"id":          turnID,
			"moved":       false,
			"queue_depth": 0,
		})
		return
	}

	exists, moved := q.moveItem(turnID, body.To)
	snap := q.snapshot()
	if exists && moved {
		// 只在实际位移后广播：拖回原位不该让其它端的列表重排闪烁。
		q.broadcast(turnEvent{data: sseQueueChangedPayload(sessionID, snap)})
	}
	if !exists {
		// 已被 worker 认领开始执行：改不动了，让前端把它从排队区移除
		// （它已经转入流式渲染），而不是留一条永远拖不动的死行。
		jsonResponse(w, map[string]interface{}{
			"session_id":  sessionID,
			"id":          turnID,
			"moved":       false,
			"started":     snap.activeID == turnID,
			"queue_depth": len(snap.items),
		})
		return
	}
	jsonResponse(w, map[string]interface{}{
		"session_id":  sessionID,
		"id":          turnID,
		"moved":       moved,
		"queue_depth": len(snap.items),
	})
}

// sseQueueChangedPayload 构造"队列发生变化"的 SSE 载荷，让附着在同一会话
// 上的其它连接同步刷新排队气泡（删除/编辑后位置与条目都要重排）。
func sseQueueChangedPayload(sessionID string, snap queueSnapshot) string {
	items := snap.items
	if items == nil {
		items = []queuedTurnInfo{}
	}
	// active_started_at 与 /running 对齐：queue_changed 也是前端对账队列
	// 状态的一条通道，带上后前端在任何对账路径都能刷新"当前回合已执行
	// X 分钟"的显示。
	var activeStartedAt int64
	if !snap.activeStartedAt.IsZero() {
		activeStartedAt = snap.activeStartedAt.Unix()
	}
	b, _ := json.Marshal(map[string]interface{}{
		"type":              "queue_changed",
		"session_id":        sessionID,
		"active_id":         snap.activeID,
		"active_started_at": activeStartedAt,
		"queue_depth":       len(items),
		"queued":            items,
	})
	return "data: " + string(b) + "\n\n"
}

func (s *Server) handleSessionMessages(w http.ResponseWriter, r *http.Request, sessionID string) {
	switch r.Method {
	case "GET":
		if s.sessionStore == nil {
			jsonResponse(w, map[string]interface{}{"session_id": sessionID, "messages": []map[string]interface{}{}})
			return
		}

		dbSession, err := s.sessionStore.LoadSession(context.Background(), sessionID)
		if err != nil {
			http.Error(w, "not found", 404)
			return
		}

		messages := convertDBMessagesToAPI(sessionID, dbSession.Messages)
		jsonResponse(w, map[string]interface{}{
			"session_id": sessionID,
			"messages":   messages,
		})
	case "POST":
		// POST /api/sessions/{id}/messages —— 非流式提交入口。
		//
		// 改造后语义变为"入队"：消息进入会话队列后立即返回，由队列 worker
		// 串行执行，结果通过 SSE 流（/stream）或会话消息接口异步获取。这样
		// 客户端在一个回合进行中提交第二条消息时不会被阻塞或丢弃。
		// 注意这不再是"同步等结果"的接口——需要实时输出的调用方应使用 /stream。
		if s.provider == nil {
			http.Error(w, "provider not configured", 400)
			return
		}

		const maxBodyBytes = 16 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		defer r.Body.Close()

		// 与 /stream 共用同一套解析：图片上限、Office 文本抽取、附件物化
		// 等处理必须完全一致，否则两条入口会出现行为分叉。
		parsed, errMsg := s.parseChatPayload(r, sessionID)
		if parsed == nil {
			http.Error(w, errMsg, 400)
			return
		}

		// 重发：与 /stream 一致的语义——先摘掉原排队项再入队，否则两条同内容
		// 消息会被 enqueueChatTurn 的查重合并成一条，重发看起来毫无效果。
		if parsed.retryOf != "" {
			if q := s.lookupSessionQueue(sessionID); q != nil {
				q.dropItem(parsed.retryOf)
			}
		}

		// 引导（guide）：回合进行中把这条消息注入运行中的回合——模型在下一次
		// LLM 调用前看到它并调整方向，生成不被打断。没有回合在跑、带附件或
		// 拿不到 agent 时回落为普通入队（引导退化为排队消息，绝不静默丢弃）。
		// 响应里 guided=true/false，前端据此决定乐观气泡转正还是转回排队项。
		if parsed.guide {
			if resp := s.tryInjectGuide(sessionID, parsed); resp != nil {
				jsonResponse(w, resp)
				return
			}
		}

		run := &turnRunCtx{fileOps: NewTurnFileOpTracker()}
		if s.sessionStore != nil {
			if sess, err := s.sessionStore.LoadSession(context.Background(), sessionID); err == nil {
				run.workDir = sess.WorkDir
				run.workDirUserSet = sess.WorkDirUserSet
			}
		}

		var materializeSummary string
		if len(parsed.pendingMaterialize) > 0 {
			materializeSummary = materializeUploads(parsed.pendingMaterialize, run.workDir)
			if materializeSummary == "" {
				lines := make([]string, 0, len(parsed.pendingMaterialize))
				for _, it := range parsed.pendingMaterialize {
					lines = append(lines, fmt.Sprintf("- %s → %s", it.Name, it.Src))
				}
				materializeSummary = "附件已保存在以下服务器路径（工作目录暂不可用，如需读取请告知用户）：\n" + strings.Join(lines, "\n")
			}
		}

		persistedParts := persistedContentParts(parsed.contentParts, parsed.imageURLRefs, parsed.imageNames, s.uploadDisplayName)

		// 与 /stream 相同：入队前剥离 inline base64，执行时再还原。
		mediaParts := parsed.contentParts
		if slimmed := stripInlineMediaParts(parsed.contentParts, parsed.imageURLRefs, parsed.imageNames); slimmed != nil {
			mediaParts = slimmed
		}

		// 与 /stream 相同：对话指令（/skill、/mcp）展开成可注入模型的内容。
		directive := s.expandChatDirectives(parsed.content)
		mediaParts = applyDirectiveParts(parsed.content, mediaParts, directive)
		persistedParts = applyDirectiveParts(parsed.content, persistedParts, directive)
		run.skillHits = directive.Skills

		item, dup := s.enqueueChatTurn(sessionID, parsed.content, mediaParts, persistedParts, run, materializeSummary, "")
		if item == nil {
			http.Error(w, "message not accepted, please retry", http.StatusServiceUnavailable)
			return
		}

		// 没有 SSE 监听者时，本回合的 stream_started/delta/done 没有任何连接能
		// 收到：worker 仍会把回合跑完并落库（runQueuedTurn 的无人监听兜底），
		// 但页面上就是"发送成功、模型没有应答"，往往要用户重发一次（重发会
		// 新建一条带 sink 的流）才看到结果。把事实显式回给前端，让它立刻补挂
		// 一条附着流承接事件，而不是等 15s 后的停滞对账。
		//
		// 典型触发：上一回合 done(queue_idle) 后服务端 handler 已 return 并
		// 摘掉 sink，前端那条连接对象却还挂在 sessionEventSources 上——下一次
		// 发送因此走 /messages 复用"半死连接"，事件推给了一个已经不存在的订阅者。
		streamRequired := false
		if q := s.lookupSessionQueue(sessionID); q != nil {
			streamRequired = !q.hasAnySink()
		}

		jsonResponse(w, map[string]interface{}{
			"id":              item.id,
			"role":            "user",
			"content":         parsed.content,
			"queued":          !dup,
			"duplicate":       dup,
			"timestamp":       item.createdAt.Unix(),
			"stream_required": streamRequired,
		})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleSessionGoals(w http.ResponseWriter, r *http.Request, sessionID string) {
	if s.goalMgr == nil {
		jsonResponse(w, map[string]interface{}{"session_id": sessionID, "goals": []map[string]interface{}{}})
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}

	ctx := r.Context()
	goals, err := s.goalMgr.GetGoalsBySession(ctx, sessionID)
	if err != nil {
		jsonResponse(w, map[string]interface{}{"session_id": sessionID, "goals": []map[string]interface{}{}})
		return
	}

	// Convert to simple format for display
	result := []map[string]interface{}{}
	for _, g := range goals {
		result = append(result, map[string]interface{}{
			"id":       g.ID,
			"title":    g.Title,
			"status":   g.Status,
			"progress": g.Progress,
		})
	}

	jsonResponse(w, map[string]interface{}{
		"session_id": sessionID,
		"goals":      result,
	})
}

func (s *Server) handleSessionSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "method not allowed", 405)
		return
	}

	query := r.URL.Query().Get("q")
	results := []map[string]interface{}{}

	if s.sessionStore == nil {
		jsonResponse(w, map[string]interface{}{"results": results})
		return
	}

	dbSessions, err := s.sessionStore.ListSessions(context.Background(), "")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	for _, sess := range dbSessions {
		// Search in messages content
		for _, m := range sess.Messages {
			if strings.Contains(strings.ToLower(m.Content), strings.ToLower(query)) {
				curModel := ""
				if cs := s.cfgSnapshot(); cs != nil {
					curModel = cs.GetCurrentModel()
				}
				results = append(results, map[string]interface{}{
					"session_id":      sess.ID,
					"snippet":         utils.Truncate(m.Content, 200),
					"role":            m.Role,
					"source":          sess.Platform,
					"model":           curModel,
					"session_started": sess.CreatedAt.Unix(),
				})
				break // One match per session
			}
		}
	}

	jsonResponse(w, map[string]interface{}{"results": results})
}
