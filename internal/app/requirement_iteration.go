package app

import (
	"ai-pm-system/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type RequirementIterationInput struct {
	TaskInput
	SourceVersion int `json:"source_version"`
}

type RequirementIterationSourceInput struct {
	TaskID        string `json:"task_id"`
	SourceVersion int    `json:"source_version"`
}

func validateRequirementIterationSource(source domain.Task, project string, version int) error {
	if source.ProjectID != project {
		return domain.ErrForbidden
	}
	if source.Status != "done" {
		return errors.New("只有已验收的需求才能追加迭代；开发完成、待验收或已关闭均不算完成")
	}
	if version <= 0 || source.Version != version {
		return fmt.Errorf("%w: 原需求已变化，请核对最新内容并重新整理；已输入的内容仍保留", domain.ErrConflict)
	}
	return nil
}

func requirementIterationSnapshot(source domain.Task) *domain.RequirementIteration {
	lineage := &domain.RequirementIteration{ParentTaskID: source.ID, RootTaskID: source.ID}
	if source.Iteration != nil {
		lineage.RootTaskID = source.Iteration.RootTaskID
		baseline := source.Iteration.Source
		if source.Iteration.Baseline != nil {
			baseline = *source.Iteration.Baseline
		}
		baseline.Iteration = nil
		baseline.ClaimHash = ""
		lineage.Baseline = &baseline
	}
	source.Iteration = nil
	source.ClaimHash = ""
	lineage.Source = source
	return lineage
}

type RequirementIterationHistory struct {
	Root       RequirementSummary   `json:"root"`
	Items      []RequirementSummary `json:"items"`
	Total      int                  `json:"total"`
	HasMore    bool                 `json:"has_more"`
	NextOffset int                  `json:"next_offset"`
}

func (s *Service) RequirementIterations(c context.Context, a domain.Actor, id string, offset, limit int) (RequirementIterationHistory, error) {
	var out RequirementIterationHistory
	task, e := s.Store.GetTask(c, id)
	if e != nil {
		return out, e
	}
	if e = s.RequirePages(c, a, task.ProjectID, "tasks", "reviews", "versions"); e != nil {
		return out, e
	}
	if offset < 0 || limit < 0 || limit > 50 {
		return out, errors.New("offset不能为负，limit为1–50")
	}
	if limit == 0 {
		limit = 10
	}
	root := task
	if task.Iteration != nil {
		root, e = s.Store.GetTask(c, task.Iteration.RootTaskID)
		if e != nil {
			return out, e
		}
		if root.ProjectID != task.ProjectID {
			return out, domain.ErrForbidden
		}
	}
	items, total, e := s.Store.ListRequirementIterations(c, task.ProjectID, root.ID, offset, limit)
	if e != nil {
		return out, e
	}
	out = RequirementIterationHistory{Root: requirementSummary(root), Items: []RequirementSummary{}, Total: total, NextOffset: offset + len(items), HasMore: offset+len(items) < total}
	for _, item := range items {
		out.Items = append(out.Items, requirementSummary(item))
	}
	return out, nil
}

func (s *Service) CreateRequirementIteration(c context.Context, a domain.Actor, id string, in RequirementIterationInput) (domain.Mutation, error) {
	return s.createRequirementIteration(c, a, id, in, nil)
}
func (s *Service) CreateRequirementIterationFromMCP(c context.Context, a domain.Actor, id string, in RequirementIterationInput, grant ProductAuthorization) (domain.Mutation, error) {
	auth, e := productAuthorization(a, grant)
	if e != nil {
		return domain.Mutation{}, e
	}
	return s.createRequirementIteration(c, a, id, in, auth)
}
func (s *Service) createRequirementIteration(c context.Context, a domain.Actor, id string, in RequirementIterationInput, auth *domain.TaskActionAuthorization) (domain.Mutation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out domain.Mutation
	if a.Kind != "human" && auth == nil {
		return out, domain.ErrForbidden
	}
	source, e := s.Store.GetTask(c, id)
	if e != nil {
		return out, e
	}
	if e = s.RequirePages(c, a, source.ProjectID, "tasks"); e != nil {
		return out, e
	}
	// Iteration always starts new requirement work; choosing kind=bug must not
	// turn it into a bypass of requirement.create.
	if e = s.RequireAction(c, a, source.ProjectID, domain.ActionCreateRequirement); e != nil {
		return out, e
	}
	if in.Kind == "bug" {
		if e = s.RequireAction(c, a, source.ProjectID, domain.ActionCreateBug); e != nil {
			return out, e
		}
	}
	if in.RequestID == "" {
		return out, errors.New("缺少request_id")
	}
	key := receiptKey(a, source.ProjectID, in.RequestID)
	fp := authorizedFingerprint(struct {
		Operation, ID string
		Input         RequirementIterationInput
	}{"requirement_iteration", id, in}, auth)
	if old, ok, e := s.prior(c, key, fp); ok || e != nil {
		return old, e
	}
	if e = validateRequirementIterationSource(source, source.ProjectID, in.SourceVersion); e != nil {
		return out, e
	}
	if e = validateInput(&in.TaskInput); e != nil {
		return out, e
	}
	files, e := s.taskAttachments(c, a, source.ProjectID, in.AttachmentIDs)
	if e != nil {
		return out, e
	}
	lineage := requirementIterationSnapshot(source)
	task := domain.Task{ID: domain.ID("tsk_"), ProjectID: source.ProjectID, Title: in.Title, Kind: in.Kind, Description: in.Description, Acceptance: in.Acceptance, Attachments: files, Priority: in.Priority, Reviewer: in.Reviewer, Status: "clarify", Revision: 1, Version: 1, CreatedAt: domain.Now(), Iteration: lineage}
	task.UpdatedAt = task.CreatedAt
	creator := reviewActor(a, auth)
	task.Creator = &creator
	for attempt := 0; attempt < 32; attempt++ {
		if e = c.Err(); e != nil {
			return out, e
		}
		plan, e := s.newVersionPlan(c, a, source.ProjectID)
		if e != nil {
			return out, e
		}
		candidate := task
		if e = plan.bindTask(&candidate, in.ProjectVersionID); e != nil {
			if errors.Is(e, domain.ErrConflict) {
				continue
			}
			return out, e
		}
		data := map[string]any{"parent_task_id": source.ID, "root_task_id": lineage.RootTaskID, "iteration_task_id": candidate.ID, "project_version_id": candidate.ProjectVersionID}
		if auth != nil {
			data["authorization"] = auth
		}
		plan.event(candidate, "created", "基于已验收需求追加迭代："+source.Title, data)
		if e = s.addCreationProductMention(c, candidate, &plan.events[len(plan.events)-1]); e != nil {
			return out, e
		}
		plan.event(source, "iteration_created", "追加迭代："+candidate.Title, data)
		out = domain.Mutation{Task: candidate}
		body, _ := json.Marshal(out)
		batch := plan.batch()
		e = s.Store.CommitVersionPlan(c, nil, []domain.VersionTaskWrite{{Value: candidate}}, nil, &domain.Receipt{Key: key, Fingerprint: fp, Response: body}, batch)
		if e == nil {
			s.NotifyWork(source.ProjectID)
			return out, nil
		}
		if !errors.Is(e, domain.ErrConflict) {
			return out, e
		}
		if old, ok, x := s.prior(c, key, fp); ok || x != nil {
			return old, x
		}
		latest, x := s.Store.GetTask(c, id)
		if x != nil {
			return out, x
		}
		if latest.Version != source.Version || latest.Status != "done" {
			return out, domain.ErrConflict
		}
		time.Sleep(time.Duration(attempt+1) * time.Millisecond)
	}
	return out, domain.ErrConflict
}
