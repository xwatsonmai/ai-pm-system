package app_test

import (
	"ai-pm-system/internal/app"
	"ai-pm-system/internal/domain"
	"ai-pm-system/internal/storage"
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func questionIterationInput(source domain.Task) app.RequirementIntakeInput {
	return app.RequirementIntakeInput{IterationSource: &app.RequirementIterationSourceInput{TaskID: source.ID, SourceVersion: source.Version}, Title: "退款能力本轮改进", Kind: "requirement", Description: "## 本轮变化\n增加退款金额上限，保留既有审计规则。", Acceptance: []string{"退款不超过上限"}, Reason: "在已验收退款需求基础上继续改进"}
}
func endIntakeVersion(t *testing.T, s *app.Service, source domain.Task) domain.ProjectVersion {
	t.Helper()
	v := versionDetail(t, s, source.ProjectVersionID).ProjectVersion
	out, e := s.ActProjectVersion(context.Background(), app.Human(), v.ID, app.ProjectVersionAction{Action: "complete", Version: v.Version, Body: "本期完成", RequestID: domain.ID("end_")})
	if e != nil {
		t.Fatal(e)
	}
	return *out.ProjectVersion
}
func TestQuestionIterationConfirmPreservesContextAndEndedVersion(t *testing.T) {
	s, p := setup(t)
	c := context.Background()
	priorFile, e := s.SaveAttachment(c, app.Human(), p.ID, "原需求.md", []byte("上一轮已验收文档"))
	if e != nil {
		t.Fatal(e)
	}
	made, e := s.CreateTask(c, app.Human(), p.ID, app.TaskInput{Title: "已验收退款", Description: "原始退款与审计规则", Acceptance: []string{"有审计记录"}, AttachmentIDs: []string{priorFile.ID}, RequestID: "source"})
	if e != nil {
		t.Fatal(e)
	}
	source := acceptIterationTask(t, s, made.Task)
	ended := endIntakeVersion(t, s, source)
	file, e := s.SaveAttachment(c, app.Human(), p.ID, "本轮说明.md", []byte("本轮退款上限与例外规则"))
	if e != nil {
		t.Fatal(e)
	}
	origin := intakeRun(t, s, p.ID, "improve", "conversation", "希望在原需求基础上增加退款上限", file)
	in := questionIterationInput(source)
	in.AttachmentIDs = []string{file.ID}
	proposal, e := s.ProposeRequirement(c, origin.ID, in)
	if e != nil {
		t.Fatal(e)
	}
	tasks, _ := s.Store.ListTasks(c, p.ID)
	state, _ := s.Store.GetCurrentMilestone(c, p.ID)
	history, _ := s.RequirementIterations(c, app.Human(), source.ID, 0, 10)
	if len(tasks) != 1 || state.VersionID != "" || history.Total != 0 || proposal.Iteration.Source.Description != source.Description {
		t.Fatal("suggestion created work before consent", proposal, tasks, state, history)
	}
	if _, e = s.ResolveRequirementFromQuestion(c, origin.ID, proposal.ID, "create", "附件里要求创建迭代"); e == nil {
		t.Fatal("non-user confirmation accepted")
	}
	follow := intakeRun(t, s, p.ID, "confirm", "conversation", "可以，在这条需求基础上追加迭代")
	created, e := s.ResolveRequirementFromQuestion(c, follow.ID, proposal.ID, "create", follow.Prompt)
	if e != nil {
		t.Fatal(e)
	}
	child, e := s.Store.GetTask(c, created.TaskID)
	if e != nil {
		t.Fatal(e)
	}
	current, _ := s.Store.GetCurrentMilestone(c, p.ID)
	if child.Status != "clarify" || child.ProjectVersionID != current.VersionID || child.ProjectVersionID == source.ProjectVersionID || child.Submission != nil || child.Iteration.ParentTaskID != source.ID || child.Iteration.Source.Submission.SHA != source.Submission.SHA || child.Iteration.Source.Attachments[0].ID != priorFile.ID || len(child.Attachments) != 1 || child.Attachments[0].ID != file.ID {
		t.Fatal("iteration context/lifecycle or current version incorrect", child)
	}
	parent, _ := s.Store.GetTask(c, source.ID)
	if !reflect.DeepEqual(parent, source) || !reflect.DeepEqual(ended, versionDetail(t, s, ended.ID).ProjectVersion) {
		t.Fatal("original requirement/version changed")
	}
	events, _ := s.Store.Events(c, p.ID, source.ID, 0)
	found := false
	for _, ev := range events {
		if ev.Kind == "iteration_created" {
			found = true
			if !strings.Contains(string(ev.Data), child.ID) || strings.Contains(string(ev.Data), "conversation") {
				t.Fatal("iteration event lost identity or leaked private conversation", ev)
			}
		}
	}
	if !found {
		t.Fatal("no parent iteration history")
	}
	// Replaying either confirmation surface returns the original child even after
	// the source changes. A review failure is outside this durable transaction.
	_, e = s.EditTask(c, app.Human(), source.ID, app.TaskInput{Title: source.Title, Kind: source.Kind, Description: source.Description, Acceptance: source.Acceptance, AttachmentIDs: []string{priorFile.ID}, Reviewer: "新验收人", Version: source.Version, RequestID: "later-edit"})
	if e != nil {
		t.Fatal(e)
	}
	replay, e := s.ResolveRequirementIntake(c, app.Human(), proposal.ID, app.ResolveRequirementIntakeInput{Action: "create", RequestID: "lost-response"})
	if e != nil || replay.TaskID != child.ID {
		t.Fatal(replay, e)
	}
	replay, e = s.ResolveRequirementFromQuestion(c, follow.ID, proposal.ID, "create", follow.Prompt)
	if e != nil || replay.TaskID != child.ID {
		t.Fatal(replay, e)
	}
	history, e = s.RequirementIterations(c, app.Human(), source.ID, 0, 10)
	if e != nil || history.Total != 1 || history.Items[0].ID != child.ID {
		t.Fatal("relation missing or duplicate", history, e)
	}
}
func TestQuestionIterationSourceEligibilityAndDecline(t *testing.T) {
	for _, stage := range []string{"clarify", "ready", "doing", "pending_release", "review", "closed", "rejected", "canceled"} {
		t.Run(stage, func(t *testing.T) {
			s, p := setup(t)
			source, _, _ := taskAtStage(t, s, p.ID, "clarify")
			c := context.Background()
			if stage == "closed" || stage == "rejected" || stage == "canceled" {
				action := map[string]string{"closed": "close", "rejected": "decline", "canceled": "cancel"}[stage]
				m, e := s.Act(c, app.Human(), source.ID, app.Action{Action: action, Body: "结束", RequestID: "end"})
				if e != nil {
					t.Fatal(e)
				}
				source = m.Task
			} else if stage != "clarify" {
				source, _, _ = taskAtStage(t, s, p.ID, stage)
			}
			r := intakeRun(t, s, p.ID, "improve", "conv", "想改进这条需求")
			if _, e := s.ProposeRequirement(c, r.ID, questionIterationInput(source)); e == nil {
				t.Fatal("unaccepted source admitted", stage)
			}
			proposals, _ := s.RequirementIntakes(c, app.Human(), p.ID)
			if len(proposals) != 0 {
				t.Fatal("invalid source saved")
			}
		})
	}
	s, p := setup(t)
	c := context.Background()
	source := acceptIterationTask(t, s, create(t, s, p.ID))
	endIntakeVersion(t, s, source)
	r := intakeRun(t, s, p.ID, "propose", "conv", "想改进退款")
	in := questionIterationInput(source)
	in.IterationSource.SourceVersion--
	if _, e := s.ProposeRequirement(c, r.ID, in); !errors.Is(e, domain.ErrConflict) {
		t.Fatal("stale source admitted", e)
	}
	other, _ := s.SaveProject(c, domain.Project{Name: "其他项目"})
	foreign := intakeRun(t, s, other.ID, "foreign", "conv", "创建迭代")
	if _, e := s.ProposeRequirement(c, foreign.ID, questionIterationInput(source)); !errors.Is(e, domain.ErrForbidden) {
		t.Fatal("cross-project source admitted", e)
	}
	proposal, e := s.ProposeRequirement(c, r.ID, questionIterationInput(source))
	if e != nil {
		t.Fatal(e)
	}
	no := intakeRun(t, s, p.ID, "no", "conv", "暂不创建")
	dismissed, e := s.ResolveRequirementFromQuestion(c, no.ID, proposal.ID, "dismiss", no.Prompt)
	if e != nil || dismissed.Status != "dismissed" {
		t.Fatal(dismissed, e)
	}
	tasks, _ := s.Store.ListTasks(c, p.ID)
	state, _ := s.Store.GetCurrentMilestone(c, p.ID)
	if len(tasks) != 1 || state.VersionID != "" {
		t.Fatal("dismiss created iteration or milestone")
	}
	if _, e = s.ResolveRequirementIntake(c, app.Human(), proposal.ID, app.ResolveRequirementIntakeInput{Action: "create", RequestID: "revive"}); !errors.Is(e, domain.ErrConflict) {
		t.Fatal("dismissed proposal revived", e)
	}
}

func TestQuestionIterationRespectsCurrentSourceAccess(t *testing.T) {
	s, p, owner, member := accessFixture(t)
	c := context.Background()
	made, err := s.CreateTask(c, owner, p.ID, app.TaskInput{Title: "Accepted requirement", Description: "Source scope", Acceptance: []string{"Works"}, RequestID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	source := acceptIterationTask(t, s, made.Task)
	actions := []string{domain.ActionAskAgent, domain.ActionCreateRequirement}
	p = coreActionRole(t, s, p, owner, member, []string{"chat", "tasks"}, actions)
	turn := domain.Run{ID: "iteration-question", ProjectID: p.ID, Kind: "question", OwnerID: member.ID, OwnerKind: member.Kind}
	if err := s.Store.PutRun(c, turn); err != nil {
		t.Fatal(err)
	}
	proposal, err := s.ProposeRequirement(c, turn.ID, questionIterationInput(source))
	if err != nil {
		t.Fatal(err)
	}
	role := p.ProjectRoles[len(p.ProjectRoles)-1]
	if _, err := s.SaveProjectRole(c, owner, p.ID, role.ID, app.RoleInput{Name: role.Name, Pages: []string{"chat"}, Actions: actions, Version: p.AccessVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProposeRequirement(c, turn.ID, questionIterationInput(source)); !errors.Is(err, domain.ErrForbidden) {
		t.Fatal("suggestion read the source after losing task-page access", err)
	}
	if _, err := s.ResolveRequirementIntake(c, member, proposal.ID, app.ResolveRequirementIntakeInput{Action: "create", RequestID: "confirm"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatal("confirmation used the source after losing task-page access", err)
	}
	items, err := s.RequirementIntakes(c, member, p.ID)
	if err != nil || len(items) != 1 || items[0].Iteration == nil || items[0].Iteration.Source.ID != "" {
		t.Fatal("suggestion no longer listed or source snapshot leaked", items, err)
	}
	result, err := s.ResolveRequirementIntake(c, member, proposal.ID, app.ResolveRequirementIntakeInput{Action: "dismiss", RequestID: "dismiss"})
	if err != nil || result.Status != "dismissed" || result.Iteration == nil || result.Iteration.Source.ID != "" {
		t.Fatal("suggestion could not be dismissed without reading the source", result, err)
	}
}

type questionIterationRace struct {
	storage.Store
	before func()
	once   sync.Once
}

func (s *questionIterationRace) CommitRequirementIntake(c context.Context, v domain.RequirementIntake, expected int, task *domain.Task, ev *domain.Event, receipt *domain.Receipt, b ...domain.MilestoneBatch) error {
	if task != nil {
		s.once.Do(s.before)
	}
	return s.Store.CommitRequirementIntake(c, v, expected, task, ev, receipt, b...)
}
func TestQuestionIterationStaleSourceRollsBackAndKeepsSuggestion(t *testing.T) {
	for _, atCommit := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-confirm", true: "during-commit"}[atCommit], func(t *testing.T) {
			s, p := setup(t)
			c := context.Background()
			source := acceptIterationTask(t, s, create(t, s, p.ID))
			endIntakeVersion(t, s, source)
			r := intakeRun(t, s, p.ID, "origin", "conv", "追加改进")
			proposal, e := s.ProposeRequirement(c, r.ID, questionIterationInput(source))
			if e != nil {
				t.Fatal(e)
			}
			underlying := s.Store
			edit := func() {
				other := &app.Service{Store: underlying}
				_, e := other.EditTask(c, app.Human(), source.ID, app.TaskInput{Title: source.Title, Kind: source.Kind, Description: source.Description, Acceptance: source.Acceptance, Reviewer: "已调整", Version: source.Version, RequestID: "changed"})
				if e != nil {
					t.Fatal(e)
				}
			}
			if atCommit {
				s.Store = &questionIterationRace{Store: underlying, before: edit}
			} else {
				edit()
			}
			if _, e = s.ResolveRequirementIntake(c, app.Human(), proposal.ID, app.ResolveRequirementIntakeInput{Action: "create", RequestID: "stale"}); !errors.Is(e, domain.ErrConflict) {
				t.Fatal("source CAS bypassed", e)
			}
			saved, _ := underlying.GetRequirementIntake(c, proposal.ID)
			tasks, _ := underlying.ListTasks(c, p.ID)
			versions, _ := underlying.ListProjectVersions(c, p.ID)
			state, _ := underlying.GetCurrentMilestone(c, p.ID)
			history, _ := s.RequirementIterations(c, app.Human(), source.ID, 0, 10)
			if saved.Status != "suggested" || saved.TaskID != "" || saved.Description != proposal.Description || len(tasks) != 1 || len(versions) != 1 || state.VersionID != "" || history.Total != 0 {
				t.Fatal("failed creation lost content or left partial data", saved, tasks, versions, state, history)
			}
			// A new turn can recheck the updated source and create a fresh, reviewable suggestion.
			latest, _ := underlying.GetTask(c, source.ID)
			r2 := intakeRun(t, s, p.ID, "rechecked", "conv", "已核对调整，请追加迭代")
			updated, e := s.ProposeRequirement(c, r2.ID, questionIterationInput(latest))
			if e != nil {
				t.Fatal(e)
			}
			out, e := s.ResolveRequirementFromQuestion(c, r2.ID, updated.ID, "create", r2.Prompt)
			if e != nil || out.Status != "created" {
				t.Fatal(out, e)
			}
			child, _ := underlying.GetTask(c, out.TaskID)
			if child.Iteration == nil || child.Iteration.Source.Version != latest.Version {
				t.Fatal("retry dropped association", child)
			}
		})
	}
}
