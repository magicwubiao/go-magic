package server

// 钉住"发送成功却没有应答 / 好像没发送过"这条链路的服务端契约：
//
//   - POST /messages 是"入队即返回"，它不登记 SSE sink。若此刻会话队列没有
//     任何监听者，worker 跑完回合只会把结果落库（runQueuedTurn 的无人监听
//     兜底），页面一个事件都收不到 —— 用户看到的就是"模型没有应答"，往往
//     要重发一次（重发会新建带 sink 的流）才看到结果。因此响应必须如实
//     回报 stream_required，让前端立刻补挂监听。
//   - 命中查重的重复提交不产生入队动作，也就没有 enqueue 里的 cond.Signal。
//     若 worker 正挂在 cond.Wait 上，必须靠 Broadcast 把它唤醒，否则"点重发
//     毫无反应"会固化成队列永久卡死。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// submitListenerTestServer 构造一个不会真的执行回合的 Server：预置队列并
// 把 workerLive 置真，enqueueChatTurn 便不会 spawn worker，断言只针对响应体。
func submitListenerTestServer(sid string) (*Server, *sessionQueue) {
	s := &Server{
		provider:   &aiFillStubProvider{responses: []string{"ok"}},
		chatQueues: make(map[string]*sessionQueue),
	}
	q := newSessionQueue()
	q.workerLive = true
	s.chatQueues[sid] = q
	return s, q
}

func postSessionMessage(t *testing.T, s *Server, sid, content string) map[string]interface{} {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sid+"/messages",
		strings.NewReader(`{"content":"`+content+`"}`))
	rec := httptest.NewRecorder()
	s.handleSessionMessages(rec, req, sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /messages status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v (body=%s)", err, rec.Body.String())
	}
	return body
}

func TestSessionMessagesReportsStreamRequiredWithoutSink(t *testing.T) {
	const sid = "submit-no-sink"
	s, _ := submitListenerTestServer(sid)

	body := postSessionMessage(t, s, sid, "hello")
	if body["stream_required"] != true {
		t.Fatalf("无 SSE 监听者时 stream_required 应为 true，实际 %v (body=%v)", body["stream_required"], body)
	}
	if body["id"] == nil || body["id"] == "" {
		t.Fatalf("响应缺少队列项 id: %v", body)
	}
}

func TestSessionMessagesNoStreamRequiredWithSink(t *testing.T) {
	const sid = "submit-with-sink"
	s, q := submitListenerTestServer(sid)
	snk := q.addSink()
	defer q.closeSink(snk)

	body := postSessionMessage(t, s, sid, "hello")
	if body["stream_required"] != false {
		t.Fatalf("已有 SSE 监听者时 stream_required 应为 false，实际 %v (body=%v)", body["stream_required"], body)
	}
}

// TestDuplicateSubmitWakesWaitingWorker 复现"Signal 丢失"窗口：队列里已有
// 一条待执行项，而 worker 正挂在 cond.Wait 上（没有 Signal 到达）。此时用户
// 重发同内容消息命中查重，dup 分支必须 Broadcast 唤醒 worker 把原项取走。
func TestDuplicateSubmitWakesWaitingWorker(t *testing.T) {
	const sid = "dup-wake-worker"
	s, q := submitListenerTestServer(sid)

	claimed := make(chan string, 1)
	ready := make(chan struct{})
	go func() {
		q.mu.Lock()
		close(ready)
		for len(q.items) == 0 {
			q.cond.Wait()
		}
		it := q.items[0]
		q.items = q.items[1:]
		q.mu.Unlock()
		claimed <- it.id
	}()
	<-ready

	// 直接塞入队列项、刻意不 Signal（模拟入队与唤醒之间的丢失窗口）。
	// q.mu.Lock 会等到上面的 worker 进入 Wait 并释放锁，天然完成同步。
	q.mu.Lock()
	q.items = append(q.items, &queuedTurn{id: "original", content: "hello", createdAt: time.Now()})
	q.mu.Unlock()

	item, dup := s.enqueueChatTurn(sid, "hello", nil, nil,
		&turnRunCtx{fileOps: NewTurnFileOpTracker()}, "", "")
	if !dup || item == nil || item.id != "original" {
		t.Fatalf("应命中查重并返回原项：item=%v dup=%v", item, dup)
	}

	select {
	case id := <-claimed:
		if id != "original" {
			t.Fatalf("worker 认领了错误的项：%s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("重复提交没有唤醒等待中的 worker，队列会永久卡在排队中")
	}

	// 顺带确认查重没有把同一条消息再插一遍。
	q.mu.Lock()
	left := len(q.items)
	q.mu.Unlock()
	if left != 0 {
		t.Fatalf("查重提交不应新增队列项，剩余 %d 条", left)
	}
}
