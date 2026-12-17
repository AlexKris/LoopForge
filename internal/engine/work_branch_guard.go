package engine

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"agentflow/internal/domain"
)

var workBranchReservationLocks sync.Map

func workBranchRemoteKey(rc domain.RepositoryContext) string {
	remote := repositoryCheckoutRemote(rc)
	if key := domain.NormalizeGitRemoteKey(remote); key != "" {
		return key
	}
	if id := strings.TrimSpace(rc.RepositoryID); id != "" {
		return "repo:" + id
	}
	return ""
}

// acquireWorkBranchCreationLock serializes the short persistence window right
// before PutRun/submitAutoAssignRun for runs creating named work branches, and
// verifies no active run already occupies the same canonical remote + branch.
func (e *Engine) acquireWorkBranchCreationLock(repositories []domain.RepositoryContext) (func(), error) {
	targets := map[string]string{}
	keys := make([]string, 0, len(repositories))
	seen := map[string]bool{}
	for _, rc := range repositories {
		if !rc.CreateNewWorkBranch || rc.ReadOnly || rc.AlignOnly || rc.RequireExistingWorkBranch {
			continue
		}
		branch := strings.TrimSpace(rc.WorkBranch)
		remoteKey := workBranchRemoteKey(rc)
		if branch == "" || remoteKey == "" {
			continue
		}
		targets[remoteKey] = branch
		lockKey := remoteKey + "\x00" + branch
		if !seen[lockKey] {
			seen[lockKey] = true
			keys = append(keys, lockKey)
		}
	}
	if len(keys) == 0 {
		return func() {}, nil
	}
	sort.Strings(keys)
	held := make([]*sync.Mutex, 0, len(keys))
	for _, k := range keys {
		raw, _ := workBranchReservationLocks.LoadOrStore(k, &sync.Mutex{})
		mu := raw.(*sync.Mutex)
		mu.Lock()
		held = append(held, mu)
	}
	unlock := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
	}
	runID, repoName, branch, err := e.repo.ActiveWorkBranchConflict(targets)
	if err != nil {
		unlock()
		return nil, fmt.Errorf("检查活跃工作分支占用失败：%w", err)
	}
	if runID != "" {
		unlock()
		return nil, fmt.Errorf("仓库 %q 的工作分支 %s 正被在途运行 %s 占用，请稍后重试或调整模板", repoName, branch, runID)
	}
	return unlock, nil
}
