package httpapi

import (
	"net/http"
	"path/filepath"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"agentflow/internal/tracker"
)

func TestFailedRerunPreservesExistingIssueStatusAndReleasesTask(t *testing.T) {
	root := t.TempDir()
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	wf := domain.WorkflowDefinition{
		ID:               "wf-rerun-guard",
		Name:             "Rerun guard",
		SandboxProfileID: "missing-sandbox-to-fail-start",
		Nodes:            []domain.WorkflowNode{{ID: "step", Name: "Step", Type: "script", Script: "true"}},
	}
	// Insert via low-level valid sandbox first, then switch sandbox ID to fail StartWithRepositoriesContext.
	wf.SandboxProfileID = repo.TestNativeSandboxID
	if err := s.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	e := engine.New(s, runtime.NewManager(filepath.Join(root, "workspaces")))
	h := New(s, e, tracker.NewService(), "", "")

	if err := s.PutRepository(domain.Repository{
		ID:            "repo-rerun-guard",
		ProjectID:     "platform",
		Name:          "repo-rerun-guard",
		Provider:      "gitlab",
		CloneURL:      "https://example.invalid/platform/repo-rerun-guard.git",
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	issue := domain.Issue{
		ID:             "iss-rerun-keep-active",
		ProjectID:      "platform",
		Source:         "local",
		Kind:           "requirement",
		Number:         99,
		Title:          "Active requirement",
		Status:         "in_progress",
		WorkflowID:     wf.ID,
		RepositoryID:   "repo-rerun-guard",
		AssigneeUserID: 1,
		LatestTaskID:   "task-running-1",
	}
	if err := s.PutIssue(issue); err != nil {
		t.Fatal(err)
	}
	if err := s.PutTask(domain.Task{ID: "task-running-1", IssueID: issue.ID, WorkflowID: wf.ID, RunID: "run-active-1", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	// Pause/drain engine so StartWithRepositoriesContext fails with ErrExecutionDisabled.
	e.ConfigureExecution("inst-1", "host-1", 0, true)
	if err := e.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}

	_ = requestJSON[map[string]any](t, h, http.MethodPost, "/api/issues/"+issue.ID+"/dispatch", map[string]any{"rerun": true}, http.StatusForbidden)

	after, ok := s.Issue(issue.ID)
	if !ok {
		t.Fatal("issue missing")
	}
	if after.Status != "in_progress" || after.LatestTaskID != "task-running-1" {
		t.Fatalf("failed rerun corrupted active issue: status=%q latestTask=%q", after.Status, after.LatestTaskID)
	}
	if tasks := s.Tasks(); len(tasks) != 1 || tasks[0].ID != "task-running-1" {
		t.Fatalf("failed rerun left orphan task behind: %+v", tasks)
	}
}
