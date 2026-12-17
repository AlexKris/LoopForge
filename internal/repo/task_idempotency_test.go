package repo

import (
	"sync"
	"sync/atomic"
	"testing"

	"agentflow/internal/domain"
)

func TestCreateTaskUsesTaskIDAsAtomicIdempotencyKey(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.PutIssue(domain.Issue{ID: "issue-1", ProjectID: "platform", Title: "dispatch target"}); err != nil {
		t.Fatal(err)
	}
	first := domain.Task{ID: "task-primary-fixed", IssueID: "issue-1", Status: "queued", DispatchMode: "scheduled", ScheduleJobID: "job-1"}
	stored, created, err := st.ReserveIssueDispatch(first)
	if err != nil || !created || stored.ID != first.ID {
		t.Fatalf("first reservation: created=%t task=%+v err=%v", created, stored, err)
	}
	duplicate, created, err := st.ReserveIssueDispatch(domain.Task{ID: first.ID, IssueID: "issue-1", Status: "queued"})
	if err != nil || created || duplicate.ScheduleJobID != "job-1" {
		t.Fatalf("duplicate reservation: created=%t task=%+v err=%v", created, duplicate, err)
	}
}

func TestCreateTaskConcurrentPrimaryReservationHasOneWinner(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.PutIssue(domain.Issue{ID: "issue-1", ProjectID: "platform", Title: "dispatch target"}); err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, created, err := st.ReserveIssueDispatch(domain.Task{ID: "task-primary-concurrent", IssueID: "issue-1", Status: "queued"})
			if err != nil {
				t.Errorf("ReserveIssueDispatch: %v", err)
				return
			}
			if created {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("reservation winners=%d", winners.Load())
	}
}

func TestReserveIssueDispatchBlocksConcurrentInFlightRerun(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.PutIssue(domain.Issue{ID: "issue-rerun", ProjectID: "platform", Title: "rerun target"}); err != nil {
		t.Fatal(err)
	}
	first := domain.Task{ID: "task-rerun-1", IssueID: "issue-rerun", WorkflowID: "wf-1", Status: "queued", DispatchMode: "rerun"}
	stored, created, err := st.ReserveIssueDispatch(first)
	if err != nil || !created || stored.ID != first.ID {
		t.Fatalf("first rerun reservation: created=%t task=%+v err=%v", created, stored, err)
	}
	second := domain.Task{ID: "task-rerun-2", IssueID: "issue-rerun", WorkflowID: "wf-1", Status: "queued", DispatchMode: "rerun"}
	dup, created, err := st.ReserveIssueDispatch(second)
	if err != nil || created || dup.ID != first.ID {
		t.Fatalf("concurrent in-flight rerun should be rejected: created=%t task=%+v err=%v", created, dup, err)
	}
	// A different workflow lane on the same issue is independent.
	otherWF := domain.Task{ID: "task-rerun-other-wf", IssueID: "issue-rerun", WorkflowID: "wf-2", Status: "queued", DispatchMode: "rerun"}
	if _, created, err := st.ReserveIssueDispatch(otherWF); err != nil || !created {
		t.Fatalf("different workflow rerun should succeed: created=%t err=%v", created, err)
	}
	// Once the first reservation is released, a new rerun succeeds.
	if err := st.ReleaseTaskReservation(first.ID); err != nil {
		t.Fatal(err)
	}
	third := domain.Task{ID: "task-rerun-3", IssueID: "issue-rerun", WorkflowID: "wf-1", Status: "queued", DispatchMode: "rerun"}
	if _, created, err := st.ReserveIssueDispatch(third); err != nil || !created {
		t.Fatalf("rerun after release should succeed: created=%t err=%v", created, err)
	}
}

func TestTerminalIssueIsPersistentlyIgnoredByAutomation(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.PutIssue(domain.Issue{ID: "done", ProjectID: "platform", Title: "done", Status: "done"}); err != nil {
		t.Fatal(err)
	}
	issue, _ := st.Issue("done")
	if issue.AutomationState != "ignored" {
		t.Fatalf("automationState=%q", issue.AutomationState)
	}
	issue.Status = "todo"
	issue.AutomationState = ""
	if err := st.PutIssue(issue); err != nil {
		t.Fatal(err)
	}
	issue, _ = st.Issue("done")
	if issue.AutomationState != "ignored" {
		t.Fatalf("sync-like update cleared ignored state: %+v", issue)
	}
}
