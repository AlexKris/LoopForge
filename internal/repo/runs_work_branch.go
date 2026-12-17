package repo

import (
	"encoding/json"
	"strings"

	"agentflow/internal/domain"
)

// ActiveWorkBranchConflict checks whether any active (running, queued, or
// waiting) run already holds a writable checkout on the same canonical Git
// remote and work branch. Targets map canonical remote key -> work branch.
func (r *RunsRepo) ActiveWorkBranchConflict(targets map[string]string) (runID, repoName, branch string, err error) {
	if len(targets) == 0 {
		return "", "", "", nil
	}
	var rows []struct {
		ID           string
		Repository   []byte
		Repositories []byte
	}
	if err := r.DB.Table("runs").
		Select("id, repository, repositories").
		Where("status IN ?", []string{"running", "queued", "waiting"}).
		Find(&rows).Error; err != nil {
		return "", "", "", err
	}
	for _, row := range rows {
		var repos []domain.RepositoryContext
		if len(row.Repositories) > 0 {
			_ = json.Unmarshal(row.Repositories, &repos)
		}
		if len(repos) == 0 && len(row.Repository) > 0 {
			var single domain.RepositoryContext
			if json.Unmarshal(row.Repository, &single) == nil && strings.TrimSpace(single.RepositoryID) != "" {
				repos = []domain.RepositoryContext{single}
			}
		}
		for _, rc := range repos {
			if rc.ReadOnly || rc.AlignOnly {
				continue
			}
			work := strings.TrimSpace(rc.WorkBranch)
			if work == "" {
				continue
			}
			remote := strings.TrimSpace(rc.CloneURL)
			if remote == "" {
				remote = strings.TrimSpace(rc.LocalPath)
			}
			key := domain.NormalizeGitRemoteKey(remote)
			if key == "" {
				key = "repo:" + strings.TrimSpace(rc.RepositoryID)
			}
			if want, ok := targets[key]; ok && want == work {
				name := strings.TrimSpace(rc.Name)
				if name == "" {
					name = rc.RepositoryID
				}
				return row.ID, name, work, nil
			}
		}
	}
	return "", "", "", nil
}
