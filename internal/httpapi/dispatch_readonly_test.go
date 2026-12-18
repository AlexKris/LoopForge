package httpapi

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"agentflow/internal/tracker"
)

func TestDispatchIssueWithReadOnlyRepositoriesWorkflow(t *testing.T) {
	root := t.TempDir()
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	be := domain.Repository{
		ID: "repo-be", ProjectID: "platform", Name: "reportai",
		Provider: domain.RepositoryProviderHTTPS, CloneURL: "https://git.example.com/group/reportai.git",
		DefaultBranch: "master", IntegrateBranch: "sit",
		WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"},
	}
	fe := domain.Repository{
		ID: "repo-fe", ProjectID: "platform", Name: "reportai-front",
		Provider: domain.RepositoryProviderHTTPS, CloneURL: "https://git.example.com/group/reportai-front.git",
		DefaultBranch: "main", IntegrateBranch: "sit",
		WorkBranchNaming: &domain.WorkBranchNaming{Mode: domain.WorkBranchNamingPrefix, Prefix: "loop-autodev/"},
	}
	for _, r := range []domain.Repository{be, fe} {
		if err := s.PutRepository(r); err != nil {
			t.Fatal(err)
		}
	}

	wf := domain.WorkflowDefinition{
		ID:                   "wf-ro-dispatch",
		Name:                 "Design analysis",
		ProjectID:            "platform",
		SandboxProfileID:     repo.TestNativeSandboxID,
		ReadOnlyRepositories: true,
		Nodes:                []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	if err := s.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}

	e := engine.New(s, runtime.NewManager(filepath.Join(root, "workspaces")))
	e.ConfigureExecution("ro-http", "host", time.Minute, false)
	h := New(s, e, tracker.NewService(), "", "")

	// Reject conflicting workflow configuration over HTTP API.
	conflictWF := wf
	conflictWF.WorkBranchTemplate = "task/{number}-{timestamp}"
	_ = requestJSON[map[string]any](t, h, http.MethodPut, "/api/workflows", conflictWF, http.StatusBadRequest)

	t.Run("blank branch checks out default branches read-only", func(t *testing.T) {
		issue := domain.Issue{
			ID:             "iss-ro-default",
			ProjectID:      "platform",
			Source:         "local",
			Kind:           "requirement",
			Number:         101,
			Title:          "Design review on main/master",
			Description:    "Inspect current implementation",
			Status:         "backlog",
			WorkflowID:     wf.ID,
			RepositoryID:   be.ID,
			RepositoryIDs:  []string{be.ID, fe.ID},
			AssigneeUserID: 1,
		}
		if err := s.PutIssue(issue); err != nil {
			t.Fatal(err)
		}
		task := requestJSON[domain.Task](t, h, http.MethodPost, "/api/issues/"+issue.ID+"/dispatch", map[string]any{}, http.StatusCreated)
		run, ok := s.Run(task.RunID)
		if !ok {
			t.Fatalf("dispatched run %q not found", task.RunID)
		}
		if len(run.Repositories) != 2 {
			t.Fatalf("expected 2 run repositories, got %+v", run.Repositories)
		}
		if !run.Repositories[0].ReadOnly || run.Repositories[0].BaseBranch != "master" || run.Repositories[0].WorkBranch != "" {
			t.Fatalf("unexpected backend repo context: %+v", run.Repositories[0])
		}
		if !run.Repositories[1].ReadOnly || run.Repositories[1].BaseBranch != "main" || run.Repositories[1].WorkBranch != "" {
			t.Fatalf("unexpected frontend repo context: %+v", run.Repositories[1])
		}
		if !strings.Contains(run.Input, "read-only baseline branch: master") || !strings.Contains(run.Input, "read-only baseline branch: main") {
			t.Fatalf("expected read-only baseline context in run input:\n%s", run.Input)
		}
		if strings.Contains(run.Input, "merge request target branch") || strings.Contains(run.Input, "prepares the work branch") {
			t.Fatalf("run input leaked writable MR/branch guidance:\n%s", run.Input)
		}
	})

	t.Run("selected feature branch becomes read-only baseline", func(t *testing.T) {
		issue := domain.Issue{
			ID:                 "iss-ro-feature",
			ProjectID:          "platform",
			Source:             "local",
			Kind:               "requirement",
			Number:             102,
			Title:              "Inspect feature branch",
			Description:        "Analyze feature/foo",
			Status:             "backlog",
			WorkflowID:         wf.ID,
			RepositoryID:       be.ID,
			RepositoryIDs:      []string{be.ID},
			BaseBranch:         "feature/foo",
			RepositoryBranches: map[string]string{be.ID: "feature/foo"},
			AssigneeUserID:     1,
		}
		if err := s.PutIssue(issue); err != nil {
			t.Fatal(err)
		}
		task := requestJSON[domain.Task](t, h, http.MethodPost, "/api/issues/"+issue.ID+"/dispatch", map[string]any{}, http.StatusCreated)
		run, ok := s.Run(task.RunID)
		if !ok {
			t.Fatalf("dispatched run %q not found", task.RunID)
		}
		rc := run.Repositories[0]
		if !rc.ReadOnly || rc.BaseBranch != "feature/foo" || rc.WorkBranch != "" || rc.RequireExistingWorkBranch || rc.IntegrateBranch != "" {
			t.Fatalf("unexpected read-only feature repo context: %+v", rc)
		}
		if !strings.Contains(run.Input, "read-only baseline branch: feature/foo") {
			t.Fatalf("expected feature/foo read-only baseline in run input:\n%s", run.Input)
		}
	})
}
