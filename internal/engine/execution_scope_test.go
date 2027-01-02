package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestRepositoryScopedRoleGateAndScriptArtifacts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repositories := make([]domain.RepositoryContext, 0, 2)
	for _, name := range []string{"frontend", "backend"} {
		source := filepath.Join(root, name+"-source")
		if err := os.MkdirAll(source, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"init", "-q", "-b", "master"},
			{"config", "user.email", "scope-test@example.com"},
			{"config", "user.name", "Scope Test"},
			{"commit", "--allow-empty", "-qm", "baseline"},
		} {
			cmd := exec.Command("git", append([]string{"-C", source}, args...)...)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %s %v: %v: %s", name, args, err, output)
			}
		}
		repositories = append(repositories, domain.RepositoryContext{
			RepositoryID: name, Name: name, CloneURL: source, BaseBranch: "master", WorkBranch: "feature/scoped-execution",
		})
	}
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	putGateTestAgent(t, s, "repository-validator", []domain.VerificationGate{{
		ID: "scope-gate", Name: "Scope gate", Mode: "command", Required: true,
		ExecutionScope: domain.ExecutionScopeRepositories,
		Commands:       []string{`test -s scope.txt && test "$AGENTFLOW_EXECUTION_SCOPE" = repositories`},
	}})
	wf := domain.WorkflowDefinition{
		ID: "repository-scope", Name: "Repository scope", SandboxProfileID: "test-native",
		Nodes: []domain.WorkflowNode{
			{
				ID: "prepare", Name: "Prepare", Type: "script", ScriptLanguage: "shell",
				ExecutionScope:  domain.ExecutionScopeRepositories,
				Script:          `printf '%s|%s|%s\n' "$AGENTFLOW_REPOSITORY_ID" "$AGENTFLOW_REPOSITORY_NAME" "$PWD" > scope.txt`,
				ArtifactOutputs: []domain.ArtifactContract{{Name: "scope", Path: "scope.txt", MediaType: "text/plain", Required: true}},
				MaxAttempts:     1,
			},
			{
				ID: "validate", Name: "Validate", Type: "agent", AgentID: "repository-validator", ExecutorID: "mock",
				ExecutionScope: domain.ExecutionScopeRepositories, MaxAttempts: 1,
			},
			{
				ID: "consume", Name: "Consume", Type: "script", ScriptLanguage: "shell",
				ExecutionScope: domain.ExecutionScopeRun,
				Script:         `test -s .agentflow/inputs/prepare/frontend/scope.txt && test -s .agentflow/inputs/prepare/backend/scope.txt`,
				MaxAttempts:    1,
			},
		},
		Edges: []domain.WorkflowEdge{
			{ID: "prepare-validate", Source: "prepare", Target: "validate", When: "success"},
			{ID: "validate-consume", Source: "validate", Target: "consume", When: "success"},
		},
	}
	if err := s.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	e := New(s, runtime.NewManager(filepath.Join(root, "workspaces")))
	defer drainTestEngine(t, e)
	run, err := e.StartWithRepositoriesContext(wf.ID, "", repositories, domain.TelemetryContext{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := s.Run(run.ID)
		if ok && (current.Status == "succeeded" || current.Status == "failed") {
			run = current
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run.Status != "succeeded" {
		t.Fatalf("run status = %s, node = %+v", run.Status, run.Nodes["prepare"])
	}
	seen := map[string]bool{}
	for _, artifact := range run.Artifacts {
		if artifact.Name == "scope" {
			seen[artifact.RepositoryDir] = strings.Contains(artifact.Content, artifact.RepositoryDir)
		}
	}
	for _, repository := range run.RepositoryContexts() {
		if !seen[repository.WorkspaceDir] {
			t.Fatalf("repository artifact missing for %s: %+v", repository.WorkspaceDir, run.Artifacts)
		}
	}
}

func TestRepositoryExecutionScopeRequiresRepository(t *testing.T) {
	t.Parallel()
	if _, err := executionTargets(domain.Run{}, domain.ExecutionScopeRepositories); err == nil {
		t.Fatal("repository scope accepted a repository-less Run")
	}
}

func TestWorkBranchModeManifestAndFrozenWorkBaseline(t *testing.T) {
	t.Parallel()
	repos := []domain.RepositoryContext{
		{RepositoryID: "api", WorkspaceDir: "api", BaseBranch: "master", WorkBranch: "loop-autodev/26-202612171000-alice", CreateNewWorkBranch: true},
		{RepositoryID: "web", WorkspaceDir: "web", BaseBranch: "main", WorkBranch: "feat/existing-work", RequireExistingWorkBranch: true},
		{RepositoryID: "docs", WorkspaceDir: "docs", BaseBranch: "main", WorkBranch: "feature/default-work"},
		{RepositoryID: "ref", WorkspaceDir: "ref", BaseBranch: "main", ReadOnly: true},
	}
	gotModes := workBranchModeManifest(repos)
	wantModes := "api\tnew\nweb\texisting\ndocs\tdefault"
	if gotModes != wantModes {
		t.Fatalf("workBranchModeManifest = %q, want %q", gotModes, wantModes)
	}
	boundRun := bindExecutionTarget("true", executionTarget{Scope: domain.ExecutionScopeRun, Repositories: repos})
	if !strings.Contains(boundRun, "AGENTFLOW_WORK_BRANCH_MODES=") || !strings.Contains(boundRun, "web\texisting") {
		t.Fatalf("Run-scoped command missing AGENTFLOW_WORK_BRANCH_MODES: %s", boundRun)
	}
	boundRepo := bindExecutionTarget("true", executionTarget{Scope: domain.ExecutionScopeRepositories, Repository: &repos[1]})
	if !strings.Contains(boundRepo, "AGENTFLOW_WORK_BRANCH_MODE='existing'") {
		t.Fatalf("Repo-scoped command missing AGENTFLOW_WORK_BRANCH_MODE: %s", boundRepo)
	}

	// Verify continued existing branch freezes agentflow-work-baseline at initial origin/<work> SHA,
	// distinct from agentflow-baseline (origin/<base>), and stays frozen across new commits + resume.
	seed := t.TempDir()
	testGit(t, seed, "init", "-b", "main")
	testGit(t, seed, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	baseSHA := testGit(t, seed, "rev-parse", "HEAD")

	testGit(t, seed, "checkout", "-b", "feat/existing-work")
	if err := os.WriteFile(filepath.Join(seed, "prior.txt"), []byte("prior work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, seed, "add", "prior.txt")
	testGit(t, seed, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "prior branch commit")
	priorWorkSHA := testGit(t, seed, "rev-parse", "HEAD")

	remote := filepath.Join(t.TempDir(), "origin.git")
	testGit(t, seed, "clone", "--bare", ".", remote)

	workspace := filepath.Join(t.TempDir(), "web")
	rc := domain.RepositoryContext{
		RepositoryID: "web", Name: "web", WorkspaceDir: "web",
		CloneURL: remote, BaseBranch: "main", WorkBranch: "feat/existing-work", RequireExistingWorkBranch: true,
	}
	if err := prepareRepository(t.Context(), workspace, rc); err != nil {
		t.Fatalf("prepareRepository continued branch: %v", err)
	}
	gotBase, err := os.ReadFile(filepath.Join(workspace, ".git", "agentflow-baseline"))
	if err != nil || strings.TrimSpace(string(gotBase)) != baseSHA {
		t.Fatalf("agentflow-baseline = %q (err=%v), want %q", strings.TrimSpace(string(gotBase)), err, baseSHA)
	}
	gotWorkBase, err := os.ReadFile(filepath.Join(workspace, ".git", "agentflow-work-baseline"))
	if err != nil || strings.TrimSpace(string(gotWorkBase)) != priorWorkSHA {
		t.Fatalf("agentflow-work-baseline = %q (err=%v), want %q", strings.TrimSpace(string(gotWorkBase)), err, priorWorkSHA)
	}

	// Add a new commit in this run and resume checkout; frozen work-baseline must NOT move.
	if err := os.WriteFile(filepath.Join(workspace, "round2.txt"), []byte("round 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, workspace, "add", "round2.txt")
	testGit(t, workspace, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "round 2 commit")
	if err := resumeRepository(t.Context(), workspace, rc); err != nil {
		t.Fatalf("resumeRepository continued branch: %v", err)
	}
	gotWorkBaseAfter, err := os.ReadFile(filepath.Join(workspace, ".git", "agentflow-work-baseline"))
	if err != nil || strings.TrimSpace(string(gotWorkBaseAfter)) != priorWorkSHA {
		t.Fatalf("agentflow-work-baseline moved after commit+resume: got=%q want=%q", strings.TrimSpace(string(gotWorkBaseAfter)), priorWorkSHA)
	}
}
