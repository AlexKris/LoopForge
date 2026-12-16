package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/repo"
)

// Chat workspaces and free collaboration runs have no issue to name their
// branch after; two opened in the same minute must still get their own.
func TestDefaultWorkBranchKeepsUnrelatedRunsApart(t *testing.T) {
	now := time.Date(2026, 10, 30, 19, 38, 9, 0, time.Local)
	a, b := defaultWorkBranch(0, "", now), defaultWorkBranch(0, "", now)
	if a == b || !strings.HasPrefix(a, "feature/fix-20261030-1938-") || !gitBranchName(a) {
		t.Fatalf("same-minute branches %q and %q", a, b)
	}
	if got := defaultWorkBranch(12, "", now); got != "feature/fix-issue-12-20261030-1938" {
		t.Fatalf("issue branch changed: %q", got)
	}
}

func gitBranchName(name string) bool {
	return exec.Command("git", "check-ref-format", "refs/heads/"+name).Run() == nil
}

func TestSOPWorkBranchAutoDev(t *testing.T) {
	e, store := retryEngine(t)
	project := domain.Project{ID: "branch-demo", Key: "DEMO", Name: "Branch demo"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api", "front", "legacy"} {
		prefix := "loop-autodev/"
		if id == "legacy" {
			prefix = "feature-"
		}
		if err := store.PutRepository(domain.Repository{
			ID: id, Name: id, ProjectID: project.ID, DefaultBranch: "main",
			WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: prefix},
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 31, 16, 5, 59, 0, time.UTC)
	ec := domain.TelemetryContext{ProjectID: project.ID, IssueNumber: 22}
	repos := []domain.RepositoryContext{
		{RepositoryID: "api"}, {RepositoryID: "front"}, {RepositoryID: "legacy"},
		{RepositoryID: "api", WorkBranch: "existing", RequireExistingWorkBranch: true},
		{RepositoryID: "front", ReadOnly: true},
	}
	if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", "", now, nil); err != nil {
		t.Fatal(err)
	}
	const want = "loop-autodev/DEMO-22-202701010005"
	for _, r := range repos[:2] {
		if r.WorkBranch != want || !r.CreateNewWorkBranch || !gitBranchName(r.WorkBranch) {
			t.Fatalf("unexpected generated branch: %+v", r)
		}
	}
	legacy := "feature-fix-issue-22-" + now.Local().Format("20060102-1504")
	if repos[2].WorkBranch != legacy || repos[3].WorkBranch != "existing" || repos[4].WorkBranch != "" {
		t.Fatalf("other branch selections changed: %+v", repos[2:])
	}
}

func TestSOPWorkBranchNamingRetriesAnExistingRemoteName(t *testing.T) {
	const taken = "aicb/payment-timeout-retry"
	const available = "aicb/retry-payment-timeouts"
	source := t.TempDir()
	testGit(t, source, "init", "-b", "main")
	testGit(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	testGit(t, source, "branch", taken)
	remote := filepath.Join(t.TempDir(), "origin.git")
	testGit(t, source, "clone", "--bare", ".", remote)
	oldHead := testGit(t, remote, "rev-parse", "refs/heads/"+taken)

	e, store := retryEngine(t)
	e.ConfigureExecution("branch-probe", "test", time.Minute, false)
	repository := domain.Repository{
		ID: "branch-probe", ProjectID: "platform", Name: "Example", CloneURL: remote, DefaultBranch: "main",
		WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingAI, ExecutorID: "codebuddy", Model: "hy4std", Prompt: "Use aicb/ and lowercase English words"},
	}
	if err := store.PutRepository(repository); err != nil {
		t.Fatal(err)
	}
	wf := domain.WorkflowDefinition{
		ID: "branch-probe", Name: "Branch probe", SandboxProfileID: repo.DefaultSandboxProfileID,
		Nodes: []domain.WorkflowNode{{ID: "check", Name: "Check", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	for _, retry := range []string{available, taken} {
		t.Run(retry, func(t *testing.T) {
			calls := 0
			e.GenerateSOPWorkBranch = func(_ context.Context, request SOPWorkBranchRequest) (string, error) {
				calls++
				if calls == 1 {
					return taken, nil
				}
				if request.Prompt != repository.WorkBranchNaming.Prompt || !strings.Contains(request.Feedback, taken) {
					t.Fatalf("retry did not receive the collision and original naming requirements: %+v", request)
				}
				return retry, nil
			}
			r, err := e.StartWithRepositoriesContext(wf.ID, "Add retry for payment timeouts", []domain.RepositoryContext{
				{RepositoryID: repository.ID, Name: repository.Name, CloneURL: remote, BaseBranch: repository.DefaultBranch},
			}, domain.TelemetryContext{ProjectID: repository.ProjectID, ResponsibleUserID: 1})
			if calls != 2 {
				t.Fatalf("generator called %d times, want 2", calls)
			}
			if retry == taken {
				if !errors.Is(err, gitwork.ErrWorkBranchExists) || r.ID != "" {
					t.Fatalf("repeated collision created run %q with error %v", r.ID, err)
				}
				return
			}
			if err != nil || r.Repository.WorkBranch != available || !r.Repository.CreateNewWorkBranch {
				t.Fatalf("wanted a snapshot of the available branch, got %+v, %v", r.Repository, err)
			}
			workspace := t.TempDir()
			if err := prepareRepository(context.Background(), workspace, r.Repository); err != nil {
				t.Fatal(err)
			}
			if branch := testGit(t, workspace, "branch", "--show-current"); branch != available {
				t.Fatalf("checked out branch %q, want %q", branch, available)
			}
		})
	}
	if head := testGit(t, remote, "rev-parse", "refs/heads/"+taken); head != oldHead {
		t.Fatalf("existing branch head changed from %q to %q", oldHead, head)
	}
}

func TestSOPWorkBranchNamingStartsLeaseAfterGeneration(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	e := leaseEngine(t, store, "branch-lease")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Drain(ctx); err != nil {
			t.Error(err)
		}
	})
	repository := domain.Repository{
		ID: "branch-lease", ProjectID: "platform", Name: "example", LocalPath: t.TempDir(), DefaultBranch: "main",
		WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingAI, ExecutorID: "codebuddy", Model: "hy4std"},
	}
	if err := store.PutRepository(repository); err != nil {
		t.Fatal(err)
	}
	workflow := domain.WorkflowDefinition{
		ID: "branch-lease", Name: "Branch lease", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{{ID: "check", Name: "Check", Type: "script", ScriptLanguage: "shell", Script: "true"}},
	}
	if err := store.PutWorkflow(workflow); err != nil {
		t.Fatal(err)
	}
	var namedAt time.Time
	e.GenerateSOPWorkBranch = func(context.Context, SOPWorkBranchRequest) (string, error) {
		namedAt = time.Now().UTC()
		return "test-branch", nil
	}
	run, err := e.StartWithRepositoriesContext(workflow.ID, "Test", []domain.RepositoryContext{
		{RepositoryID: repository.ID, Name: repository.Name, LocalPath: repository.LocalPath, BaseBranch: repository.DefaultBranch},
	}, domain.TelemetryContext{ProjectID: "platform", ResponsibleUserID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if namedAt.IsZero() || run.CreatedAt.Before(namedAt) || run.LeaseUntil.Before(namedAt.Add(e.leaseTTL)) {
		t.Fatalf("branch named at %v, run created at %v and leased until %v", namedAt, run.CreatedAt, run.LeaseUntil)
	}
}

func TestSOPWorkBranchTemplate(t *testing.T) {
	e, store := retryEngine(t)
	project := domain.Project{ID: "demo", Key: "DEMO", Name: "Demo"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api", "web"} {
		def := domain.Repository{ID: id, Name: id, ProjectID: project.ID, DefaultBranch: "main"}
		if id == "api" {
			def.WorkBranchNaming = &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"}
		}
		if err := store.PutRepository(def); err != nil {
			t.Fatal(err)
		}
	}
	issue := domain.Issue{ID: "bug", ProjectID: project.ID, Number: 42, Title: "Bug", Description: "Branch-Slug: remove-old-alias\r\n\r\nDetails"}
	if err := store.PutIssue(issue); err != nil {
		t.Fatal(err)
	}
	ec := domain.TelemetryContext{ProjectID: project.ID, IssueID: issue.ID, IssueNumber: issue.Number}
	now := time.Date(2026, 12, 31, 16, 5, 59, 0, time.UTC)
	for template, want := range map[string]string{
		"loop-autofix/{issue}-{slug}-{timestamp}":   "loop-autofix/DEMO-42-remove-old-alias-202701010005",
		"loop-autoclear/{issue}-{slug}-{timestamp}": "loop-autoclear/DEMO-42-remove-old-alias-202701010005",
		"docs/{timestamp}/{issue}":                  "docs/202701010005/DEMO-42",
	} {
		repos := []domain.RepositoryContext{
			{RepositoryID: "api"}, {RepositoryID: "web"}, {RepositoryID: "web", ReadOnly: true},
			{RepositoryID: "api", WorkBranch: "existing", RequireExistingWorkBranch: true},
		}
		if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", template, now, nil); err != nil {
			t.Fatal(err)
		}
		for _, r := range repos[:2] {
			if r.WorkBranch != want || !r.CreateNewWorkBranch || !gitBranchName(r.WorkBranch) {
				t.Fatalf("template %q: %+v, want %s", template, r, want)
			}
		}
		if repos[2].WorkBranch != "" || repos[3].WorkBranch != "existing" {
			t.Fatalf("unexpected branch override: %+v", repos[2:])
		}
	}
	const template = "task/{issue}-{slug}-{timestamp}"
	for _, desc := range []string{"missing", "Details\nBranch-Slug: hidden", "Branch-Slug: bad/path", "Branch-Slug: bad--slug", "Branch-Slug: " + strings.Repeat("a", 49)} {
		issue.Description = desc
		if err := store.PutIssue(issue); err != nil {
			t.Fatal(err)
		}
		repos := []domain.RepositoryContext{{RepositoryID: "api"}}
		if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", template, now, nil); err == nil || repos[0].WorkBranch != "" {
			t.Fatalf("accepted invalid branch description %q", desc)
		}
	}
}

func TestWorkflowWorkBranchTemplateValidation(t *testing.T) {
	_, store := retryEngine(t)
	wf := domain.WorkflowDefinition{ID: "branch-demo", Name: "Branch demo", SandboxProfileID: repo.DefaultSandboxProfileID}
	for _, tmpl := range []string{"../{issue}-{timestamp}", "main", "task/{issue}-{bad}-{timestamp}", "task/{issue}-{slug}", "task/{issue}-$foo-{timestamp}", "task/{issue}-{slug}-{designSlug}-{timestamp}"} {
		wf.WorkBranchTemplate = tmpl
		if err := store.PutWorkflow(wf); err == nil {
			t.Fatalf("accepted invalid template: %q", tmpl)
		}
	}
	wf.WorkBranchTemplate = "task/{issue}-{slug}-{timestamp}"
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	if saved, ok := store.Workflow(wf.ID); !ok || saved.WorkBranchTemplate != wf.WorkBranchTemplate {
		t.Fatal("workflow did not retain its branch template")
	}
}

func TestDesignBranchAfterApproval(t *testing.T) {
	e, store := retryEngine(t)
	e.ConfigureExecution("design", "design-host", time.Minute, true)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Drain(ctx); err != nil {
			t.Error(err)
		}
	})
	project := domain.Project{ID: "design-demo", Key: "DEMO", Name: "Demo"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	var repos []domain.RepositoryContext
	for _, id := range []string{"api", "web"} {
		source := t.TempDir()
		base := "trunk-" + id
		testGit(t, source, "init", "-b", base)
		testGit(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
		remote := filepath.Join(t.TempDir(), "origin.git")
		testGit(t, source, "clone", "--bare", ".", remote)
		if err := store.PutRepository(domain.Repository{ID: id, Name: id, ProjectID: project.ID, CloneURL: remote, DefaultBranch: base}); err != nil {
			t.Fatal(err)
		}
		repos = append(repos, domain.RepositoryContext{RepositoryID: id, Name: id, WorkspaceDir: id, CloneURL: remote, BaseBranch: base})
	}
	wf := domain.WorkflowDefinition{
		ID: "design-demo", ProjectID: project.ID, Name: "Example", SandboxProfileID: repo.TestNativeSandboxID,
		WorkBranchTemplate: "work/{issue}-{designSlug}-{timestamp}",
		Nodes: []domain.WorkflowNode{
			{ID: "plan", Name: "Plan", Type: "script", ScriptLanguage: "shell", Script: `set -eu
test -z "$AGENTFLOW_WORK_BRANCHES"
printf 'Branch-Slug: align-export-dates\n\n# Design\n' >design.md`, ArtifactOutputs: []domain.ArtifactContract{{Name: "design", Path: "design.md", Required: true}}},
			{ID: "review", Name: "Review", Type: "approval"},
			{ID: "build", Name: "Build", Type: "script", ScriptLanguage: "shell", Script: `set -eu
work=$(git -C api branch --show-current)
test "$work" = "$(git -C web branch --show-current)"
case "$work" in work/DEMO-42-align-export-dates-*) ;; *) exit 1;; esac
test "$(printf '%s\n' "$AGENTFLOW_WORK_BRANCHES" | cut -f2 | sort -u)" = "$work"`},
		},
		Edges: []domain.WorkflowEdge{{ID: "a", Source: "plan", Target: "review", When: "success"}, {ID: "b", Source: "review", Target: "build", When: "success"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	run, err := e.StartWithRepositoriesContext(wf.ID, "test", repos, domain.TelemetryContext{ProjectID: project.ID, IssueNumber: 42})
	if err != nil {
		t.Fatal(err)
	}
	ready := func(r domain.Run) bool { return r.Status == "waiting" || domain.TerminalRunStatus(r.Status) }
	waiting := waitRun(t, store, run.ID, 30*time.Second, ready)
	if waiting.Nodes["review"].Status != "waiting_approval" || workBranchManifest(waiting.Repositories) != "" {
		t.Fatalf("before approval: %s %s %s", waiting.Status, waiting.Nodes["plan"].Error, workBranchManifest(waiting.Repositories))
	}
	// Changing the catalog must not rename an in-flight run.
	wf, _ = store.Workflow(wf.ID)
	wf.WorkBranchTemplate = "changed/{issue}-{timestamp}"
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	if err := e.Approve(run.ID, "review", "approved for local fixture"); err != nil {
		t.Fatal(err)
	}
	done := waitRun(t, store, run.ID, 30*time.Second, ready)
	if done.Status != "succeeded" {
		t.Fatalf("%s: %s %s", done.Status, done.Nodes["build"].Error, done.Nodes["build"].Output)
	}
	branch := done.Repository.WorkBranch
	if !strings.HasPrefix(branch, "work/DEMO-42-align-export-dates-") || !gitBranchName(branch) {
		t.Fatalf("wrong branch %q", branch)
	}
	for _, r := range done.Repositories {
		if !r.CreateNewWorkBranch || r.ReadOnly || r.WorkBranch != branch {
			t.Fatalf("invalid repository: %+v", r)
		}
	}
}

func TestDesignBranchChecksAndRetries(t *testing.T) {
	e, store := retryEngine(t)
	project := domain.Project{ID: "sample", Key: "DEMO", Name: "Sample"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRepository(domain.Repository{ID: "web", Name: "web", ProjectID: project.ID, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	template := "task/{issue}-{designSlug}-{timestamp}"
	plan := domain.WorkflowNode{ID: "plan", Name: "Plan", Type: "agent", ArtifactOutputs: []domain.ArtifactContract{{Name: "design", Path: "design.md", Required: true}}}
	build := domain.WorkflowNode{ID: "build", Name: "Build", Type: "agent"}
	wf := domain.WorkflowDefinition{ID: "test", WorkBranchTemplate: template, Nodes: []domain.WorkflowNode{plan, build}}
	if err := e.validateDesignBranch(wf); err == nil {
		t.Fatal("parallel entry allowed")
	}
	wf.Edges = []domain.WorkflowEdge{{Source: "plan", Target: "build", When: "success"}}
	if err := e.validateDesignBranch(wf); err != nil {
		t.Fatal(err)
	}
	ec := domain.TelemetryContext{ProjectID: project.ID, IssueNumber: 43}
	repos := []domain.RepositoryContext{{RepositoryID: "web"}, {RepositoryID: "web", ReadOnly: true}, {RepositoryID: "web", WorkBranch: "existing", RequireExistingWorkBranch: true}}
	if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", template, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if !repos[0].ReadOnly || repos[0].WorkBranch != "" || repos[1].PendingDesignIssue != "" || repos[2].WorkBranch != "existing" {
		t.Fatalf("unexpected checkouts: %+v", repos)
	}
	run := domain.Run{ID: "defer-demo", WorkflowID: wf.ID, WorkflowSnapshot: wf, ExecutionContext: ec, Repository: repos[0], Repositories: repos, Status: "running", CreatedAt: time.Now().UTC(),
		Nodes: map[string]*domain.NodeRun{"plan": {NodeID: "plan", Status: "waiting_approval", Attempt: 2}, "build": {NodeID: "build", Status: "running", Attempt: 1}}}
	if prompt := renderPromptSpec(wf, plan, "Plan the change", run); !strings.Contains(prompt, "Branch-Slug:") {
		t.Fatal("no design slug instruction")
	}
	env := &runEnvironment{repositoriesPrepared: true}
	refuse := func() {
		t.Helper()
		if err := e.assignDesignBranch(context.Background(), &run, build, env); err == nil || run.Repository.WorkBranch != "" || !env.repositoriesPrepared {
			t.Fatal("design did not block branch assignment")
		}
	}
	refuse()
	run.Nodes["plan"].Status = "succeeded"
	run.Artifacts = []domain.Artifact{newArtifact(run.ID, "plan", 1, "design", "design.md", "text/markdown", []byte("Branch-Slug: stale"))}
	refuse()
	run.Artifacts = append(run.Artifacts, newArtifact(run.ID, "plan", 2, "design", "design.md", "text/markdown", []byte("Branch-Slug: bad/slug")))
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	refuse()
	run.Nodes["plan"].Attempt = 3
	run.Artifacts = append(run.Artifacts, newArtifact(run.ID, "plan", 3, "design", "design.md", "text/markdown", []byte("Branch-Slug: fix-clock")))
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if err := e.assignDesignBranch(context.Background(), &run, build, env); err != nil {
		t.Fatal(err)
	}
	branch := run.Repository.WorkBranch
	if env.repositoriesPrepared || !strings.HasPrefix(branch, "task/DEMO-43-fix-clock-") || !run.Repositories[1].ReadOnly || run.Repositories[2].WorkBranch != "existing" {
		t.Fatalf("unexpected assignment: %+v", run.Repositories)
	}
	saved, ok := store.RunProgress(run.ID)
	if !ok || saved.Repository.WorkBranch != branch {
		t.Fatal("branch was not persisted")
	}
	env.repositoriesPrepared = true
	if err := e.assignDesignBranch(context.Background(), &saved, build, env); err != nil || !env.repositoriesPrepared || saved.Repository.WorkBranch != branch {
		t.Fatalf("retry renamed a branch: %v", err)
	}
}
