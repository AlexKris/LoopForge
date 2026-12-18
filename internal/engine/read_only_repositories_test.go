package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
)

func TestPutWorkflowRejectsReadOnlyWithWorkBranchTemplate(t *testing.T) {
	_, store := retryEngine(t)
	wf := domain.WorkflowDefinition{
		ID:                   "wf-readonly-conflict",
		Name:                 "Read-only conflict",
		SandboxProfileID:     repo.DefaultSandboxProfileID,
		ReadOnlyRepositories: true,
		WorkBranchTemplate:   "task/{number}-{timestamp}",
		Nodes:                []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err == nil || !strings.Contains(err.Error(), "只读仓库模式") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	wf.WorkBranchTemplate = ""
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatalf("PutWorkflow read-only without template failed: %v", err)
	}
	saved, ok := store.Workflow(wf.ID)
	if !ok || !saved.ReadOnlyRepositories {
		t.Fatalf("saved workflow lost ReadOnlyRepositories: ok=%v wf=%+v", ok, saved)
	}
}

func TestReadOnlyRepositoriesWorkflowSkipsWorkBranchesAndChecksOutBaselines(t *testing.T) {
	makeBareRepo := func(branch string) (string, string) {
		source := t.TempDir()
		testGit(t, source, "init", "-b", branch)
		testGit(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base "+branch)
		head := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))
		remote := filepath.Join(t.TempDir(), branch+".git")
		testGit(t, source, "clone", "--bare", ".", remote)
		return remote, head
	}

	backendRemote, backendHead := makeBareRepo("master")
	frontendRemote, frontendHead := makeBareRepo("main")

	e, store := retryEngine(t)
	e.ConfigureExecution("ro-check", "test", time.Minute, false)

	repos := []domain.Repository{
		{
			ID: "repo-be", ProjectID: "platform", Name: "reportai", CloneURL: backendRemote,
			DefaultBranch: "master", Provider: domain.RepositoryProviderHTTPS,
			WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"},
		},
		{
			ID: "repo-fe", ProjectID: "platform", Name: "reportai-front", CloneURL: frontendRemote,
			DefaultBranch: "main", Provider: domain.RepositoryProviderHTTPS,
			WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"},
		},
	}
	for _, r := range repos {
		if err := store.PutRepository(r); err != nil {
			t.Fatal(err)
		}
	}

	wf := domain.WorkflowDefinition{
		ID:                   "wf-readonly-design",
		Name:                 "Read-only design",
		SandboxProfileID:     repo.DefaultSandboxProfileID,
		ReadOnlyRepositories: true,
		Nodes:                []domain.WorkflowNode{{ID: "analyze", Name: "Analyze", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}

	inputRepos := []domain.RepositoryContext{
		{RepositoryID: "repo-be", Name: "reportai", Provider: domain.RepositoryProviderHTTPS, CloneURL: backendRemote, BaseBranch: "master", DefaultBranch: "master"},
		{RepositoryID: "repo-fe", Name: "reportai-front", Provider: domain.RepositoryProviderHTTPS, CloneURL: frontendRemote, BaseBranch: "main", DefaultBranch: "main"},
	}
	run, err := e.StartWithRepositoriesContext(wf.ID, "Analyze architecture", inputRepos, domain.TelemetryContext{
		ProjectID:         "platform",
		ResponsibleUserID: 1,
		IssueNumber:       41,
	})
	if err != nil {
		t.Fatalf("StartWithRepositoriesContext failed: %v", err)
	}
	if len(run.Repositories) != 2 {
		t.Fatalf("expected 2 repositories, got %d", len(run.Repositories))
	}
	for _, rc := range run.Repositories {
		if !rc.ReadOnly || rc.WorkBranch != "" || rc.CreateNewWorkBranch || rc.RequireExistingWorkBranch {
			t.Fatalf("repository %s should be pure read-only without work branch: %+v", rc.Name, rc)
		}
	}
	if !run.Repository.ReadOnly || run.Repository.WorkBranch != "" {
		t.Fatalf("primary repository should be read-only without work branch: %+v", run.Repository)
	}

	// Verify real Git checkout + resume leave both repos on agentflow-base at exact baseline SHAs with no work branch.
	ws := t.TempDir()
	if err := prepareRepositories(context.Background(), ws, run.Repositories); err != nil {
		t.Fatalf("prepareRepositories failed: %v", err)
	}
	if err := prepareRepositories(context.Background(), ws, run.Repositories); err != nil {
		t.Fatalf("second prepareRepositories (resume) failed: %v", err)
	}
	for i, wantHead := range []string{backendHead, frontendHead} {
		dir := repositoryWorkspacePath(ws, run.Repositories[i])
		if gotBranch := strings.TrimSpace(testGit(t, dir, "branch", "--show-current")); gotBranch != "agentflow-base" {
			t.Fatalf("%s checked out branch %q, want agentflow-base", run.Repositories[i].Name, gotBranch)
		}
		if gotHead := strings.TrimSpace(testGit(t, dir, "rev-parse", "HEAD")); gotHead != wantHead {
			t.Fatalf("%s HEAD=%s, want %s", run.Repositories[i].Name, gotHead, wantHead)
		}
		branches := strings.Fields(testGit(t, dir, "for-each-ref", "--format=%(refname:short)", "refs/heads"))
		for _, branch := range branches {
			if branch != "agentflow-base" && branch != run.Repositories[i].BaseBranch {
				t.Fatalf("%s unexpected work branch %q in local branches %v", run.Repositories[i].Name, branch, branches)
			}
		}
	}

	// Verify script execution scope exposes no writable work branches.
	runCmd := bindExecutionTarget("true", executionTarget{Scope: domain.ExecutionScopeRun, Repositories: run.Repositories})
	if !strings.Contains(runCmd, "export AGENTFLOW_WORK_BRANCHES=''") || !strings.Contains(runCmd, "export AGENTFLOW_WORK_BRANCH_MODES=''") {
		t.Fatalf("expected empty work branch manifests for read-only run: %s", runCmd)
	}
	repoCmd := bindExecutionTarget("true", executionTarget{Scope: domain.ExecutionScopeRepositories, Repository: &run.Repositories[0]})
	if !strings.Contains(repoCmd, "export AGENTFLOW_WORK_BRANCH=''") || !strings.Contains(repoCmd, "export AGENTFLOW_BASE_BRANCH='master'") {
		t.Fatalf("expected empty AGENTFLOW_WORK_BRANCH and master base branch: %s", repoCmd)
	}

	// Verify rendered prompt states read-only repositories and suppresses delivery push/work-branch instructions.
	node := domain.WorkflowNode{ID: "analyze", Name: "Analyze", Type: "agent"}
	rendered := renderPromptSpec(wf, node, "Repo: {{repository}}\nMR: {{existingMR}}", run)
	if !strings.Contains(rendered, "只读代码仓库") || !strings.Contains(rendered, "只读基线") {
		t.Fatalf("rendered prompt missing read-only repository guidance:\n%s", rendered)
	}
	if strings.Contains(rendered, "## 仓库工作分支") || strings.Contains(rendered, "只推本轮工作分支") || strings.Contains(rendered, "git push 后创建新 MR") {
		t.Fatalf("rendered prompt leaked writable branch/push guidance:\n%s", rendered)
	}
}

func TestReadOnlyRepositoriesWorkflowPromotesSelectedFeatureBranchToBase(t *testing.T) {
	source := t.TempDir()
	testGit(t, source, "init", "-b", "master")
	testGit(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	testGit(t, source, "checkout", "-b", "feature/analysis-target")
	testGit(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "feature commit")
	featureHead := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))
	remote := filepath.Join(t.TempDir(), "origin.git")
	testGit(t, source, "clone", "--bare", ".", remote)

	e, store := retryEngine(t)
	e.ConfigureExecution("ro-feature", "test", time.Minute, false)
	if err := store.PutRepository(domain.Repository{
		ID: "repo-1", ProjectID: "platform", Name: "reportai", CloneURL: remote, DefaultBranch: "master",
	}); err != nil {
		t.Fatal(err)
	}
	wf := domain.WorkflowDefinition{
		ID:                   "wf-ro-feature",
		Name:                 "Read-only feature analysis",
		SandboxProfileID:     repo.DefaultSandboxProfileID,
		ReadOnlyRepositories: true,
		Nodes:                []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}

	run, err := e.StartWithRepositoriesContext(wf.ID, "Inspect feature branch", []domain.RepositoryContext{
		{
			RepositoryID:              "repo-1",
			Name:                      "reportai",
			CloneURL:                  remote,
			BaseBranch:                "master",
			DefaultBranch:             "master",
			WorkBranch:                "feature/analysis-target",
			RequireExistingWorkBranch: true,
			IntegrateBranch:           "sit",
		},
	}, domain.TelemetryContext{ProjectID: "platform", ResponsibleUserID: 1})
	if err != nil {
		t.Fatalf("StartWithRepositoriesContext failed: %v", err)
	}
	rc := run.Repositories[0]
	if !rc.ReadOnly || rc.BaseBranch != "feature/analysis-target" || rc.WorkBranch != "" || rc.RequireExistingWorkBranch || rc.IntegrateBranch != "" {
		t.Fatalf("unexpected read-only promoted repository context: %+v", rc)
	}

	ws := t.TempDir()
	if err := prepareRepositories(context.Background(), ws, run.Repositories); err != nil {
		t.Fatalf("prepareRepositories failed: %v", err)
	}
	dir := repositoryWorkspacePath(ws, rc)
	if gotHead := strings.TrimSpace(testGit(t, dir, "rev-parse", "HEAD")); gotHead != featureHead {
		t.Fatalf("expected feature branch HEAD %s, got %s", featureHead, gotHead)
	}
}
