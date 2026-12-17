package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func TestCancelledRunCleanupProtectsUnownedOrMovedRemoteBranch(t *testing.T) {
	e, store := retryEngine(t)
	workspaceRoot := t.TempDir()
	e.sandboxes = runtime.NewManager(workspaceRoot)

	seed := t.TempDir()
	testGit(t, seed, "init", "-b", "main")
	testGit(t, seed, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	remote := filepath.Join(t.TempDir(), "origin.git")
	testGit(t, seed, "clone", "--bare", ".", remote)

	// Another run (or human) already pushed branchA on remote.
	const branchA = "loop-autodev/26-202612171000"
	testGit(t, seed, "checkout", "-b", branchA)
	if err := os.WriteFile(filepath.Join(seed, "other.txt"), []byte("other run work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, seed, "add", "other.txt")
	testGit(t, seed, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "other run commit")
	otherSHA := testGit(t, seed, "rev-parse", "HEAD")
	testGit(t, seed, "push", remote, "HEAD:refs/heads/"+branchA)

	// Case 1: Cancelled run never pushed branchA (e.g. collided or cancelled early).
	runCollided := domain.Run{
		ID: "run-cancelled-unpushed", Status: "cancelled",
		Repository: domain.RepositoryContext{
			RepositoryID: "repo-1", Name: "repo-1", WorkspaceDir: "repo-1",
			CloneURL: remote, BaseBranch: "main", WorkBranch: branchA, CreateNewWorkBranch: true,
		},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := store.PutRun(runCollided); err != nil {
		t.Fatal(err)
	}
	owned := e.cancelledRunOwnedRemoteHeads(runCollided)
	e.cleanupCancelledRunBranches(runCollided, owned)
	if got := testGit(t, remote, "rev-parse", "refs/heads/"+branchA); got != otherSHA {
		t.Fatalf("unpushed cancelled run deleted or altered someone else's remote branch: got=%q want=%q", got, otherSHA)
	}

	// Case 2: Run actually created and pushed branchB from its own workspace, then cancelled.
	const branchB = "loop-autodev/27-202612171000"
	runOwned := domain.Run{
		ID: "run-cancelled-owned", Status: "cancelled",
		Repository: domain.RepositoryContext{
			RepositoryID: "repo-1", Name: "repo-1", WorkspaceDir: "repo-1",
			CloneURL: remote, BaseBranch: "main", WorkBranch: branchB, CreateNewWorkBranch: true,
		},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	checkoutB := filepath.Join(e.sandboxes.RunWorkspace(runOwned.ID), "repo-1")
	if err := os.MkdirAll(checkoutB, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, checkoutB, "clone", "--branch", "main", remote, ".")
	testGit(t, checkoutB, "checkout", "-b", branchB)
	if err := os.WriteFile(filepath.Join(checkoutB, "mine.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, checkoutB, "add", "mine.txt")
	testGit(t, checkoutB, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "owned commit")
	testGit(t, checkoutB, "push", "-u", "origin", branchB)

	ownedB := e.cancelledRunOwnedRemoteHeads(runOwned)
	if len(ownedB) != 1 {
		t.Fatalf("expected owned remote head captured, got %+v", ownedB)
	}
	e.cleanupCancelledRunBranches(runOwned, ownedB)
	if out := testGit(t, remote, "for-each-ref", "refs/heads/"+branchB); out != "" {
		t.Fatalf("expected run-owned ghost branch deleted, got %q", out)
	}

	// Case 3: Run pushed branchC, then someone else pushed a newer commit before cancel.
	const branchC = "loop-autodev/28-202612171000"
	runMoved := domain.Run{
		ID: "run-cancelled-moved", Status: "cancelled",
		Repository: domain.RepositoryContext{
			RepositoryID: "repo-1", Name: "repo-1", WorkspaceDir: "repo-1",
			CloneURL: remote, BaseBranch: "main", WorkBranch: branchC, CreateNewWorkBranch: true,
		},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	checkoutC := filepath.Join(e.sandboxes.RunWorkspace(runMoved.ID), "repo-1")
	if err := os.MkdirAll(checkoutC, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, checkoutC, "clone", "--branch", "main", remote, ".")
	testGit(t, checkoutC, "checkout", "-b", branchC)
	if err := os.WriteFile(filepath.Join(checkoutC, "c1.txt"), []byte("c1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, checkoutC, "add", "c1.txt")
	testGit(t, checkoutC, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "c1")
	testGit(t, checkoutC, "push", "-u", "origin", branchC)

	// External push advances branchC on remote.
	human := t.TempDir()
	testGit(t, human, "clone", "--branch", branchC, remote, ".")
	if err := os.WriteFile(filepath.Join(human, "human.txt"), []byte("human follow-up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, human, "add", "human.txt")
	testGit(t, human, "-c", "user.name=Human", "-c", "user.email=human@example.com", "commit", "-m", "human commit")
	humanSHA := testGit(t, human, "rev-parse", "HEAD")
	testGit(t, human, "push", "origin", branchC)

	ownedC := e.cancelledRunOwnedRemoteHeads(runMoved)
	e.cleanupCancelledRunBranches(runMoved, ownedC)
	if got := testGit(t, remote, "rev-parse", "refs/heads/"+branchC); got != humanSHA {
		t.Fatalf("cancelled run deleted remote branch after external push: got=%q want=%q", got, humanSHA)
	}
}
