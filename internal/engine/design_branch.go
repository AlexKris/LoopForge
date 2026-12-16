package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

// The design must be the only entry step after workspace preparation.
// A parallel implementation step could otherwise start on the baseline.
func designBranchNode(wf domain.WorkflowDefinition) (domain.WorkflowNode, error) {
	roots := make(map[string]domain.WorkflowNode)
	preparation := make(map[string]bool)
	for _, n := range wf.Nodes {
		if n.RunOnWorkspaceRebuild {
			preparation[n.ID] = true
		} else {
			roots[n.ID] = n
		}
	}
	for _, edge := range wf.Edges {
		if !preparation[edge.Source] {
			delete(roots, edge.Target)
		}
	}
	for _, n := range roots {
		if len(roots) == 1 && (n.Type == "agent" || n.Type == "script") && n.ExecutionScope != domain.ExecutionScopeRepositories {
			return n, nil
		}
	}
	return domain.WorkflowNode{}, fmt.Errorf("{designSlug} 需要唯一的设计入口节点，且必须按整条运行执行")
}

func (e *Engine) validateDesignBranch(wf domain.WorkflowDefinition) error {
	if !strings.Contains(wf.WorkBranchTemplate, domain.DesignSlugPlaceholder) {
		return nil
	}
	node, err := designBranchNode(wf)
	if err != nil {
		return err
	}
	contracts := node.ArtifactOutputs
	if node.AgentID != "" {
		if role, ok := workflowAgent(e.repo, wf, node.AgentID); ok {
			contracts = mergeArtifactContracts(role.ArtifactOutputs, contracts)
		}
	}
	for _, contract := range contracts {
		if contract.Path == "design.md" && contract.Required {
			return nil
		}
	}
	return fmt.Errorf("{designSlug} 需要设计节点声明必需产物 design.md")
}

func pendingDesignIssue(run domain.Run) string {
	for _, r := range run.RepositoryContexts() {
		if r.PendingDesignIssue != "" {
			return r.PendingDesignIssue
		}
	}
	return ""
}

// Read only the accepted attempt from the archive. The workspace may have
// been rebuilt or edited while a human decision was pending.
func (e *Engine) approvedDesign(run domain.Run, nodeID string) (string, error) {
	node := run.Nodes[nodeID]
	if node == nil || node.Status != "succeeded" {
		return "", fmt.Errorf("设计尚未通过，不能创建工作分支")
	}
	for _, a := range run.Artifacts {
		if a.NodeID == nodeID && a.Path == "design.md" && a.RepositoryDir == "" && !run.ArtifactIsStale(a) {
			if body, ok := e.repo.Artifact(run.ID, a.ID); ok {
				return body.Content, nil
			}
		}
	}
	return "", fmt.Errorf("缺少本次设计的 design.md，请重试设计节点")
}

// Called under the run environment's preparation lock. Commit one name for
// all writable checkouts before Git runs, so a partial checkout can resume.
func (e *Engine) assignDesignBranch(ctx context.Context, run *domain.Run, node domain.WorkflowNode, env *runEnvironment) error {
	issue := pendingDesignIssue(*run)
	if issue == "" || node.RunOnWorkspaceRebuild {
		return nil
	}
	design, err := designBranchNode(run.WorkflowSnapshot)
	if err != nil {
		return err
	}
	if design.ID == node.ID {
		return nil
	}
	body, err := e.approvedDesign(*run, design.ID)
	if err != nil {
		return err
	}
	branch, err := domain.FormatWorkBranch(run.WorkflowSnapshot.WorkBranchTemplate, issue, body, time.Now())
	if err != nil {
		return err
	}
	repos := append([]domain.RepositoryContext(nil), run.RepositoryContexts()...)
	for i, rc := range repos {
		if rc.PendingDesignIssue == "" {
			continue
		}
		def, ok := e.repo.Repository(rc.RepositoryID)
		if !ok || def.ProjectID != run.ExecutionContext.ProjectID || rc.PendingDesignIssue != issue {
			return fmt.Errorf("设计通过后仓库或需求归属不一致")
		}
		if err := validateSOPWorkBranch(branch, rc, def); err != nil {
			return fmt.Errorf("仓库 %q：%w", rc.Name, err)
		}
		// On first assignment, an existing local ref cannot belong to this
		// run. After persistence, normal checkout recovery handles retries.
		if env.sandbox != nil && e.defaultExecutionRunner(*run) == "" {
			dir := repositoryWorkspacePath(env.Workspace(), rc)
			if _, exists := gitwork.RevParse(gitwork.WithWorkspaceCheckoutRoot(ctx, env.Workspace()), dir, "refs/heads/"+branch); exists {
				return fmt.Errorf("仓库 %q 已有本地分支 %s，不能作为新工作分支", rc.Name, branch)
			}
		}
		rc.ReadOnly, rc.PendingDesignIssue = false, ""
		rc.WorkBranch, rc.CreateNewWorkBranch = branch, true
		repos[i] = rc
	}
	var assigned bool
	_, err = e.updateRunAtErr(run.ID, false, func(current *domain.Run) {
		accepted, next := current.Nodes[design.ID], current.Nodes[node.ID]
		if current.Generation != run.Generation || current.CancelRequested || current.PauseRequested ||
			next == nil || next.Status != "running" || next.Attempt != run.Nodes[node.ID].Attempt ||
			accepted == nil || accepted.Status != "succeeded" || accepted.Attempt != run.Nodes[design.ID].Attempt || pendingDesignIssue(*current) != issue {
			return
		}
		current.Repository, current.Repositories = repos[0], repos
		e.event(current, node.ID, "repository.branch.assigned", "设计已通过，分配工作分支 "+branch)
		assigned = true
	})
	if err != nil {
		return err
	}
	if !assigned {
		return fmt.Errorf("运行状态已变更，未分配工作分支")
	}
	run.Repository, run.Repositories = repos[0], repos
	env.repositoriesPrepared = false
	return nil
}
