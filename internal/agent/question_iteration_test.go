package agent_test

import (
	"ai-pm-system/internal/agent"
	"ai-pm-system/internal/app"
	"ai-pm-system/internal/domain"
	"ai-pm-system/internal/gitrepo"
	"ai-pm-system/internal/storage/sqlite"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Uses the real Pi SDK and its native tool loop with a deterministic local model.
// It verifies actual reads, durable suggestions, current-turn consent and receipt
// handling rather than relying on the system prompt text alone.
func TestPiQuestionProposesLinkedIterationAndWaitsForConfirmation(t *testing.T) {
	worker, _ := filepath.Abs("../../runtime/worker.mjs")
	if _, e := os.Stat(filepath.Join(filepath.Dir(worker), "node_modules/@earendil-works/pi-coding-agent")); e != nil {
		t.Skip("install Pi runtime dependencies")
	}
	var source domain.Task
	var fileID string
	var sawPolicy, sawDetail, sawReceipt atomic.Bool
	idPattern := regexp.MustCompile(`intake_[0-9a-f]{24}`)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if e := json.NewDecoder(r.Body).Decode(&body); e != nil {
			t.Error(e)
			return
		}
		all, _ := json.Marshal(body)
		if strings.Contains(string(all), "这次是在已验收的") && strings.Contains(string(all), "iteration_source") {
			sawPolicy.Store(true)
		}
		catalog, _ := json.Marshal(body["tools"])
		if strings.Contains(string(catalog), "submit_requirement_review") {
			http.Error(w, "fixture review temporarily unavailable", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta any, finish any) {
			b, _ := json.Marshal(map[string]any{"id": "iteration-fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		done := func(text string) {
			send(map[string]string{"content": text}, nil)
			send(map[string]any{}, "stop")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
		if !strings.Contains(string(catalog), "propose_requirement") {
			done("退款能力迭代")
			return
		}
		messages := body["messages"].([]any)
		latest := 0
		prompt := ""
		for i, msg := range messages {
			m := msg.(map[string]any)
			if m["role"] == "user" {
				latest = i
				b, _ := json.Marshal(m["content"])
				prompt = string(b)
			}
		}
		results := []string{}
		for _, msg := range messages[latest+1:] {
			m := msg.(map[string]any)
			if m["role"] == "tool" {
				v, ok := m["content"].(string)
				if !ok {
					b, _ := json.Marshal(m["content"])
					v = string(b)
				}
				results = append(results, v)
			}
		}
		name := ""
		var args any
		if len(results) > 0 && strings.Contains(results[len(results)-1], `"status":"created"`) {
			var receipt struct {
				domain.RequirementIntake
				Receipt struct {
					TaskID           string                          `json:"task_id"`
					TaskStatus       string                          `json:"task_status"`
					ProjectVersionID string                          `json:"project_version_id"`
					Iteration        *domain.RequirementIterationRef `json:"iteration"`
					NextAction       string                          `json:"next_action"`
				} `json:"creation_receipt"`
			}
			if e := json.Unmarshal([]byte(results[len(results)-1]), &receipt); e != nil {
				t.Error(e)
			}
			if receipt.Iteration == nil || receipt.Receipt.Iteration == nil || receipt.Receipt.Iteration.ParentTaskID != source.ID || receipt.TaskID != receipt.Receipt.TaskID || receipt.Receipt.TaskStatus != "clarify" || receipt.Receipt.ProjectVersionID == source.ProjectVersionID || receipt.Receipt.NextAction == "" {
				t.Errorf("wrong iteration creation receipt: %+v", receipt)
			} else {
				sawReceipt.Store(true)
			}
			done("迭代已保存，正在独立评审。")
			return
		}
		confirm := strings.Contains(prompt, "用户输入：同意追加迭代")
		dismiss := strings.Contains(prompt, "用户输入：暂不创建")
		if confirm || dismiss {
			if len(results) > 0 {
				done("建议已暂不创建。")
				return
			}
			confirmation, action := "同意追加迭代", "create"
			if dismiss {
				confirmation, action = "暂不创建", "dismiss"
			}
			name = "resolve_requirement_proposal"
			args = map[string]string{"proposal_id": idPattern.FindString(prompt), "action": action, "confirmation": confirmation}
		} else {
			switch len(results) {
			case 0:
				name = "requirement_pool"
				args = map[string]any{"status": "done", "query": "退款", "limit": 10}
			case 1:
				var pool app.RequirementPoolResult
				if e := json.Unmarshal([]byte(results[0]), &pool); e != nil || len(pool.Items) != 1 {
					t.Errorf("live pool: %s %v", results[0], e)
					done("查询失败")
					return
				}
				name = "requirement_detail"
				args = map[string]string{"task_id": pool.Items[0].ID}
			case 2:
				var detail app.RequirementDetailResult
				if e := json.Unmarshal([]byte(results[1]), &detail); e != nil || detail.Task.Status != "done" || detail.Task.Description != "ACCEPTED_REFUND_CONTEXT" {
					t.Errorf("live detail: %s %v", results[1], e)
					done("查询失败")
					return
				}
				sawDetail.Store(true)
				name = "propose_requirement"
				args = app.RequirementIntakeInput{IterationSource: &app.RequirementIterationSourceInput{TaskID: detail.Task.ID, SourceVersion: detail.Task.Version}, Title: "退款能力追加金额上限", Kind: "requirement", Description: "新增退款金额上限，保留已经验收的审计能力。", Acceptance: []string{"不超过退款上限"}, AttachmentIDs: []string{fileID}, MissingDetails: []string{"超过上限的提示文案"}, Reason: "在已验收退款需求基础上改进"}
			default:
				done("这次是在已验收的《退款能力》基础上改进，是否追加一轮迭代？")
				return
			}
		}
		raw, _ := json.Marshal(args)
		send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("iteration-%d", len(messages)), "type": "function", "function": map[string]string{"name": name, "arguments": string(raw)}}}}, nil)
		send(map[string]any{}, "tool_calls")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()
	c := context.Background()
	dir := t.TempDir()
	db, e := sqlite.Open(filepath.Join(dir, "pm.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	s := &app.Service{Store: db}
	profile, e := s.SaveProfile(c, domain.Profile{Name: "fixture", Provider: "fixture", Model: "fixture", BaseURL: model.URL + "/v1", API: "openai-completions"}, "fixture-key")
	if e != nil {
		t.Fatal(e)
	}
	db.PutPlatformSettings(c, domain.PlatformSettings{ProfileID: profile.ID})
	p, _ := s.SaveProject(c, domain.Project{Name: "退款迭代"})
	made, e := s.CreateTask(c, app.Human(), p.ID, app.TaskInput{Title: "退款能力", Description: "ACCEPTED_REFUND_CONTEXT", Acceptance: []string{"可追溯"}, RequestID: "source"})
	if e != nil {
		t.Fatal(e)
	}
	source = made.Task
	for _, stage := range []string{"ready", "claim", "submit", "test_pass", "mark_deployed", "accept"} {
		in := app.Action{Action: stage, RequestID: stage, Revision: source.Revision}
		if stage == "submit" {
			in.Submission = &domain.Submission{SHA: "accepted-sha", Summary: "已交付", Tests: "通过"}
		}
		if stage == "test_pass" {
			in.Version = source.Version
			in.TestVerification = &domain.TestVerification{Revision: source.Revision, SHA: source.Submission.SHA, Environment: "fixture", Note: "测试通过"}
		}
		if stage == "mark_deployed" {
			in.Deployment = &domain.Deployment{SHA: "accepted-sha", Revision: source.Revision, Environment: "fixture", Body: "已上线"}
		}
		if stage == "accept" {
			in.Review = &domain.Review{SHA: "accepted-sha", Revision: source.Revision, Environment: "fixture", Checks: []string{"passed"}}
		}
		actor := app.Human()
		if stage == "claim" {
			actor = domain.Actor{ID: "fixture-developer", Kind: "developer", ProjectID: p.ID}
		}
		out, e := s.Act(c, actor, source.ID, in)
		if e != nil {
			t.Fatal(e)
		}
		source = out.Task
	}
	version, e := s.ProjectVersionContext(c, app.Human(), source.ProjectVersionID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.ActProjectVersion(c, app.Human(), source.ProjectVersionID, app.ProjectVersionAction{Action: "complete", Version: version.ProjectVersion.Version, Body: "本期完成", RequestID: "end"}); e != nil {
		t.Fatal(e)
	}
	f, e := s.SaveAttachment(c, app.Human(), p.ID, "本轮规则.md", []byte("用户补充的金额上限说明"))
	if e != nil {
		t.Fatal(e)
	}
	fileID = f.ID
	m := agent.New(c, s, &gitrepo.Repositories{Root: filepath.Join(dir, "repos"), App: s}, worker, dir)
	defer m.Close()
	wait := func(id string) domain.Run {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
			r, _ := db.GetRun(c, id)
			if r.Status != "queued" && r.Status != "running" {
				if r.Status != "succeeded" {
					t.Fatalf("question failed: %+v", r)
				}
				return r
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("question timeout")
		return domain.Run{}
	}
	ask, e := m.StartAs(c, app.Human(), p.ID, "", "question", "想在已经完成的退款功能上增加金额上限", "", fileID)
	if e != nil {
		t.Fatal(e)
	}
	wait(ask.ID)
	tasks, _ := db.ListTasks(c, p.ID)
	proposals, _ := s.RequirementIntakes(c, app.Human(), p.ID)
	if len(tasks) != 1 || len(proposals) != 1 || proposals[0].Status != "suggested" || proposals[0].Iteration.ParentTaskID != source.ID {
		t.Fatal("unconfirmed suggestion not durable or created work", tasks, proposals)
	}
	confirm, e := m.StartAs(c, app.Human(), p.ID, "", "question", "同意追加迭代", ask.ID)
	if e != nil {
		t.Fatal(e)
	}
	wait(confirm.ID)
	proposals, _ = s.RequirementIntakes(c, app.Human(), p.ID)
	child, e := db.GetTask(c, proposals[0].TaskID)
	if e != nil || child.Iteration == nil || child.Iteration.Source.Submission.SHA != "accepted-sha" || len(child.Attachments) != 1 || child.Attachments[0].ID != fileID {
		t.Fatal(child, e)
	}
	for end := time.Now().Add(10 * time.Second); ; {
		v, _ := db.GetRequirementReview(c, child.ID)
		if v.Status == "failed" {
			if v.Source.Iteration == nil {
				t.Fatal("review lost accepted context")
			}
			break
		}
		if time.Now().After(end) {
			t.Fatal("review failure not saved")
		}
		time.Sleep(25 * time.Millisecond)
	}
	again, e := m.StartAs(c, app.Human(), p.ID, "", "question", "同意追加迭代", confirm.ID)
	if e != nil {
		t.Fatal(e)
	}
	wait(again.ID)
	tasks, _ = db.ListTasks(c, p.ID)
	if len(tasks) != 2 {
		t.Fatal("repeated consent duplicated iteration", tasks)
	}
	other, e := m.StartAs(c, app.Human(), p.ID, "", "question", "再讨论一次退款改进", "", fileID)
	if e != nil {
		t.Fatal(e)
	}
	wait(other.ID)
	no, e := m.StartAs(c, app.Human(), p.ID, "", "question", "暂不创建", other.ID)
	if e != nil {
		t.Fatal(e)
	}
	wait(no.ID)
	tasks, _ = db.ListTasks(c, p.ID)
	if len(tasks) != 2 {
		t.Fatal("decline created iteration")
	}
	if !sawPolicy.Load() || !sawDetail.Load() || !sawReceipt.Load() {
		t.Fatal("policy/live detail/creation receipt missing", sawPolicy.Load(), sawDetail.Load(), sawReceipt.Load())
	}
}
