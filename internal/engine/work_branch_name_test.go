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
	for _, tmpl := range []string{"../{issue}-{timestamp}", "main", "task/{issue}-{bad}-{timestamp}", "task/{issue}-{slug}", "task/{issue}-$foo-{timestamp}"} {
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
