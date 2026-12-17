package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func TestSOPWorkBranchTemplateWithUserAndMixedRepositories(t *testing.T) {
	e, store := retryEngine(t)
	project := domain.Project{ID: "demo", Key: "PRJA", Name: "Demo"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	user := domain.User{ID: 101, LoginName: "yanglingxiao", ChineseName: "YLX"}
	if err := store.PutUser(user); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api", "web"} {
		def := domain.Repository{
			ID: id, Name: id, ProjectID: project.ID, DefaultBranch: "main",
			WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"},
		}
		if err := store.PutRepository(def); err != nil {
			t.Fatal(err)
		}
	}
	issue := domain.Issue{
		ID: "bug", ProjectID: project.ID, Number: 26, Title: "Bug",
		Description: "\uFEFF\n\nbranch-slug: remove-old-alias\r\n\r\nDetails",
	}
	if err := store.PutIssue(issue); err != nil {
		t.Fatal(err)
	}
	ec := domain.TelemetryContext{ProjectID: project.ID, IssueID: issue.ID, IssueNumber: issue.Number, ResponsibleUserID: user.ID}
	now := time.Date(2026, 12, 16, 16, 50, 59, 0, time.Local)
	stamp := now.In(time.Local).Format("200601021504")

	for template, want := range map[string]string{
		"loop-autodev/{number}-{timestamp}-{user}":          "loop-autodev/26-" + stamp + "-yanglingxiao",
		"loop-autofix/{number}-{slug}-{timestamp}-{user}":   "loop-autofix/26-remove-old-alias-" + stamp + "-yanglingxiao",
		"loop-autoclear/{number}-{slug}-{timestamp}-{user}": "loop-autoclear/26-remove-old-alias-" + stamp + "-yanglingxiao",
		"dev/{project}/{issue}-{timestamp}":                 "dev/PRJA/PRJA-26-" + stamp,
	} {
		repos := []domain.RepositoryContext{
			{RepositoryID: "api"},
			{RepositoryID: "web"},
			{RepositoryID: "web", ReadOnly: true},
			{RepositoryID: "api", WorkBranch: "existing-branch", RequireExistingWorkBranch: true},
		}
		if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", template, now, nil); err != nil {
			t.Fatalf("template %q failed: %v", template, err)
		}
		for _, r := range repos[:2] {
			if r.WorkBranch != want || !r.CreateNewWorkBranch || !gitBranchName(r.WorkBranch) {
				t.Fatalf("template %q: %+v, want %s", template, r, want)
			}
		}
		if repos[2].WorkBranch != "" || !repos[2].ReadOnly {
			t.Fatalf("readonly repo altered: %+v", repos[2])
		}
		if repos[3].WorkBranch != "existing-branch" || !repos[3].RequireExistingWorkBranch || repos[3].CreateNewWorkBranch {
			t.Fatalf("existing-branch repo altered: %+v", repos[3])
		}
	}

	// Empty template follows repository prefix rule without any hardcoded loop-autodev magic.
	repos := []domain.RepositoryContext{{RepositoryID: "api"}}
	if err := e.assignSOPWorkBranches(context.Background(), ec, repos, "", "", now, nil); err != nil {
		t.Fatal(err)
	}
	wantLegacyPrefix := "loop-autodev/requirement-26-" + now.In(time.Local).Format("20060102-1504")
	if repos[0].WorkBranch != wantLegacyPrefix {
		t.Fatalf("empty template got %q, want %q", repos[0].WorkBranch, wantLegacyPrefix)
	}
}

func TestWorkflowWorkBranchTemplateValidation(t *testing.T) {
	_, store := retryEngine(t)
	wf := domain.WorkflowDefinition{ID: "branch-demo", Name: "Branch demo", SandboxProfileID: repo.DefaultSandboxProfileID}
	for _, tmpl := range []string{
		"../{number}-{timestamp}",
		"main",
		"task/{number}-{bad}-{timestamp}",
		"task/{project}-{user}",
		"task/{issue}-{designSlug}-{timestamp}",
		"task/{number}-$foo-{timestamp}",
	} {
		wf.WorkBranchTemplate = tmpl
		if err := store.PutWorkflow(wf); err == nil {
			t.Fatalf("accepted invalid template: %q", tmpl)
		}
	}
	wf.WorkBranchTemplate = "loop-autodev/{number}-{timestamp}-{user}"
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	if saved, ok := store.Workflow(wf.ID); !ok || saved.WorkBranchTemplate != wf.WorkBranchTemplate {
		t.Fatal("workflow did not retain its branch template")
	}
}

func TestTemplateRejectsExistingRemoteBranchBeforeCreatingRun(t *testing.T) {
	e, store := retryEngine(t)
	e.ConfigureExecution("tmpl-remote", "test", time.Minute, false)
	project := domain.Project{ID: "p1", Key: "PRJA", Name: "P1"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	user := domain.User{ID: 102, LoginName: "alice"}
	if err := store.PutUser(user); err != nil {
		t.Fatal(err)
	}

	// Build two bare remotes; only remote2 already has the target branch.
	makeRemote := func(extraBranch string) string {
		src := t.TempDir()
		testGit(t, src, "init", "-b", "main")
		testGit(t, src, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
		if extraBranch != "" {
			testGit(t, src, "branch", extraBranch)
		}
		bare := filepath.Join(t.TempDir(), "origin.git")
		testGit(t, src, "clone", "--bare", ".", bare)
		return bare
	}
	const colliding = "loop-autodev/26-alice"
	r1 := makeRemote("")
	r2 := makeRemote(colliding)
	for _, def := range []domain.Repository{
		{ID: "repo-1", Name: "repo-1", ProjectID: project.ID, CloneURL: r1, DefaultBranch: "main"},
		{ID: "repo-2", Name: "repo-2", ProjectID: project.ID, CloneURL: r2, DefaultBranch: "main"},
	} {
		if err := store.PutRepository(def); err != nil {
			t.Fatal(err)
		}
	}
	wf := domain.WorkflowDefinition{
		ID: "wf-tmpl-remote", Name: "Template remote check", SandboxProfileID: repo.DefaultSandboxProfileID,
		WorkBranchTemplate: "loop-autodev/{number}-{user}",
		Nodes:              []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	run, err := e.StartWithRepositoriesContext(wf.ID, "test", []domain.RepositoryContext{
		{RepositoryID: "repo-1", Name: "repo-1", CloneURL: r1, BaseBranch: "main"},
		{RepositoryID: "repo-2", Name: "repo-2", CloneURL: r2, BaseBranch: "main"},
	}, domain.TelemetryContext{ProjectID: project.ID, IssueNumber: 26, ResponsibleUserID: user.ID})
	if !errors.Is(err, gitwork.ErrWorkBranchExists) || run.ID != "" {
		t.Fatalf("expected ErrWorkBranchExists with no run created, got run=%q err=%v", run.ID, err)
	}
	if runs := store.Runs(); len(runs) != 0 {
		t.Fatalf("colliding template start persisted orphan runs: %d", len(runs))
	}
}

func TestTwoPhaseGuardBlocksConcurrentSameBranchAndSharedCloneURL(t *testing.T) {
	e, store := retryEngine(t)
	e.ConfigureExecution("tmpl-race", "test", time.Minute, false)
	for _, p := range []domain.Project{
		{ID: "proj-a", Key: "PRJA", Name: "A"},
		{ID: "proj-b", Key: "PRJB", Name: "B"},
	} {
		if err := store.PutProject(p); err != nil {
			t.Fatal(err)
		}
	}
	user := domain.User{ID: 103, LoginName: "yanglingxiao"}
	if err := store.PutUser(user); err != nil {
		t.Fatal(err)
	}
	// Two projects referencing the same Git repository via HTTPS vs SSH.
	if err := store.PutRepository(domain.Repository{
		ID: "repo-a", Name: "shared-a", ProjectID: "proj-a",
		CloneURL: "https://gitlab.example.com/team/shared.git", DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRepository(domain.Repository{
		ID: "repo-b", Name: "shared-b", ProjectID: "proj-b",
		CloneURL: "ssh://git@gitlab.example.com:6622/team/shared.git", DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	wf := domain.WorkflowDefinition{
		ID: "wf-shared-guard", Name: "Shared guard", SandboxProfileID: repo.DefaultSandboxProfileID,
		WorkBranchTemplate: "loop-autodev/{number}-{user}",
		Nodes:              []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	if err := store.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}

	// Concurrent starts targeting the same canonical remote + branch: exactly one succeeds.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			proj, repoID, cloneURL := "proj-a", "repo-a", "https://gitlab.example.com/team/shared.git"
			if idx%2 == 1 {
				proj, repoID, cloneURL = "proj-b", "repo-b", "ssh://git@gitlab.example.com:6622/team/shared.git"
			}
			_, err := e.StartWithRepositoriesContext(wf.ID, "concurrent", []domain.RepositoryContext{
				{RepositoryID: repoID, Name: repoID, CloneURL: cloneURL, BaseBranch: "main"},
			}, domain.TelemetryContext{ProjectID: proj, IssueNumber: 26, ResponsibleUserID: user.ID})
			if err == nil {
				winners.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent winner for same canonical remote+branch, got %d", winners.Load())
	}
}
