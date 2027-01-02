package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/locale"
	"agentflow/internal/repo"
)

// SOPWorkBranchRequest contains the task and the repository's naming
// instructions. The model needs neither repository access nor Git credentials.
type SOPWorkBranchRequest struct {
	Execution   domain.TelemetryContext  `json:"-"`
	Executor    domain.AssistantDefaults `json:"-"`
	Repository  string                   `json:"repository"`
	Task        string                   `json:"task"`
	IssueNumber int                      `json:"issueNumber,omitempty"`
	Prompt      string                   `json:"namingInstructions,omitempty"`
	Feedback    string                   `json:"feedback,omitempty"`
}

func (e *Engine) assignSOPWorkBranches(ctx context.Context, ec domain.TelemetryContext, repositories []domain.RepositoryContext, input, template string, now time.Time, candidates []autoAssignCandidate) error {
	template = strings.TrimSpace(template)
	issueID := strings.TrimSpace(ec.IssueID)
	getIssue := sync.OnceValues(func() (domain.Issue, bool) {
		if issueID == "" {
			return domain.Issue{}, false
		}
		return e.repo.Issue(issueID)
	})
	generateDefault := sync.OnceValue(func() string {
		if issue, found := getIssue(); found {
			return domain.DefaultWorkBranch(issue, now)
		}
		return defaultWorkBranch(ec.IssueNumber, issueID, now)
	})
	templateBranch := sync.OnceValues(func() (string, error) {
		vars := domain.WorkBranchTemplateVars{
			IssueNumber: ec.IssueNumber,
			Now:         now,
		}
		if strings.Contains(template, "{project}") || strings.Contains(template, "{issue}") {
			project, found := e.repo.Project(ec.ProjectID)
			if !found || strings.TrimSpace(project.Key) == "" {
				return "", fmt.Errorf("缺少项目标识，无法生成工作分支")
			}
			vars.ProjectKey = project.Key
		}
		if strings.Contains(template, "{slug}") {
			issue, found := getIssue()
			if !found || (ec.ProjectID != "" && issue.ProjectID != ec.ProjectID) || (ec.IssueNumber > 0 && issue.Number != ec.IssueNumber) {
				return "", fmt.Errorf("未找到匹配的需求，无法提取工作分支短描述")
			}
			vars.SlugSource = issue.Description
		}
		if strings.Contains(template, "{user}") {
			user, found := e.repo.User(ec.ResponsibleUserID)
			if !found || strings.TrimSpace(user.LoginName) == "" {
				return "", fmt.Errorf("缺少责任人登录名，无法生成工作分支")
			}
			vars.UserLogin = user.LoginName
		}
		return domain.FormatWorkBranchTemplate(template, vars)
	})
	var templateTargets []int
	var templateTargetBranch string
	for i := range repositories {
		repository := &repositories[i]
		if repository.ReadOnly || repository.AlignOnly || repository.RequireExistingWorkBranch ||
			repository.CreateNewWorkBranch || strings.TrimSpace(repository.WorkBranch) != "" {
			continue
		}
		definition, ok := e.repo.Repository(repository.RepositoryID)
		if !ok || ec.ProjectID != "" && ec.ProjectID != definition.ProjectID {
			if template != "" {
				return fmt.Errorf("无法为未绑定到项目的仓库应用工作分支模板")
			}
			continue
		}
		if template != "" {
			branch, err := templateBranch()
			if err != nil {
				return err
			}
			if err := validateSOPWorkBranch(branch, *repository, definition); err != nil {
				return fmt.Errorf("仓库 %q 的工作分支生成失败：%w", definition.Name, err)
			}
			templateTargetBranch = branch
			templateTargets = append(templateTargets, i)
			continue
		}
		rule := definition.WorkBranchNaming
		if rule == nil {
			continue
		}
		naming, err := repo.NormalizeRepositoryWorkBranchNaming(*rule)
		if err != nil {
			return fmt.Errorf("仓库 %q 的工作分支命名配置无效：%w", definition.Name, err)
		}
		var branch string
		if naming.Mode == domain.WorkBranchNamingAI {
			executor, _ := repo.BuiltInExecutor(naming.ExecutorID)
			task := input
			if issue, found := getIssue(); found {
				task = strings.Join([]string{issue.Title, issue.Description, issue.Clarification.Summary, issue.IdentityBlockFor(locale.Language(ec.Language))}, "\n\n")
			}
			branch, err = e.generateSOPWorkBranch(ctx, SOPWorkBranchRequest{
				Execution: e.sopWorkBranchExecution(ec, candidates, executor.Kind),
				Executor:  domain.AssistantDefaults{Executor: executor.Kind, Model: naming.Model}, Repository: definition.Name,
				Task: task, IssueNumber: ec.IssueNumber, Prompt: naming.Prompt,
			}, func(ctx context.Context, branch string) error {
				if err := validateSOPWorkBranch(branch, *repository, definition); err != nil {
					return err
				}
				return e.checkSOPWorkBranchCollision(ctx, ec.ResponsibleUserID, *repository, branch)
			})
		} else {
			branch = naming.Prefix + strings.TrimPrefix(generateDefault(), domain.DefaultWorkBranchPrefix)
			err = validateSOPWorkBranch(branch, *repository, definition)
		}
		if err != nil {
			return fmt.Errorf("仓库 %q 的工作分支生成失败：%w", definition.Name, err)
		}
		repository.WorkBranch = branch
		repository.CreateNewWorkBranch = naming.Mode == domain.WorkBranchNamingAI || naming.Prefix != domain.DefaultWorkBranchPrefix
	}
	if len(templateTargets) > 0 {
		if err := e.checkTemplateWorkBranchCollisions(ctx, ec.ResponsibleUserID, repositories, templateTargets, templateTargetBranch); err != nil {
			return err
		}
		for _, idx := range templateTargets {
			repositories[idx].WorkBranch = templateTargetBranch
			repositories[idx].CreateNewWorkBranch = true
		}
	}
	assignWorkBranches(repositories, generateDefault)
	for i := range repositories {
		repository := &repositories[i]
		if repository.ExplicitBaseBranch {
			if !existingDevelopmentBranch(*repository) {
				return fmt.Errorf("仓库 %s 的工作分支 %q 与基线冲突", repository.Name, repository.WorkBranch)
			}
			repository.CreateNewWorkBranch = true
		}
	}
	return nil
}

func (e *Engine) checkTemplateWorkBranchCollisions(ctx context.Context, userID int64, repositories []domain.RepositoryContext, targets []int, branch string) error {
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for pos, idx := range targets {
		pos, rc := pos, repositories[idx]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.checkSOPWorkBranchCollision(ctx, userID, rc, branch); err != nil {
				name := strings.TrimSpace(rc.Name)
				if name == "" {
					name = rc.RepositoryID
				}
				errs[pos] = fmt.Errorf("仓库 %q：%w", name, err)
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) checkSOPWorkBranchCollision(ctx context.Context, userID int64, repository domain.RepositoryContext, branch string) error {
	remote := repositoryCheckoutRemote(repository)
	if remote == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ctx, allowed := e.sopRepositoryProbeContext(ctx, userID, repository, remote)
	if !allowed {
		return nil
	}
	err := gitwork.RequireNewWorkBranchOnRemote(ctx, remote, branch)
	if errors.Is(err, gitwork.ErrWorkBranchExists) {
		return err
	}
	// A remote may only be reachable from the execution machine. Checkout
	// still enforces new-branch semantics using that machine's connection.
	return nil
}

func (e *Engine) sopRepositoryProbeContext(ctx context.Context, userID int64, repository domain.RepositoryContext, remote string) (context.Context, bool) {
	ctx = withRepositoryGit(ctx, repository)
	if gitwork.UsesSSH(ctx) {
		ctx = gitwork.WithSSHKeys(e.withSSHKnownHosts(ctx), e.repo.GitSSHKeysForRemotes(userID, []string{remote}))
	} else if endpoint, ok := gitwork.GitHTTPRemoteEndpoint(remote); ok {
		if endpoint.Scheme == "http" {
			if allowed, err := e.repo.PlatformGitHTTPHostAuthorized(ctx, endpoint.Authority); err != nil || !allowed {
				return ctx, false
			}
		}
		if credential, ok := e.repo.GitHTTPCredentialForHost(ctx, userID, endpoint.Scope()); ok {
			ctx = gitwork.WithHTTPCredentials(ctx, map[string]gitwork.HTTPCredential{
				endpoint.Scope(): {Username: credential.GitUsername(), Token: credential.Token},
			})
		}
	}
	return ctx, true
}

func (e *Engine) sopWorkBranchExecution(ec domain.TelemetryContext, candidates []autoAssignCandidate, executor string) domain.TelemetryContext {
	// A helper can use a compatible machine before the run reserves a slot.
	for _, candidate := range candidates {
		runner := candidate.runner
		if !runner.SupportsConversationCLI() || !runner.SupportsCLISettings() {
			continue
		}
		target := candidate.bind(ec)
		if e.sopExecutorAccess(target).configured(executor) {
			return target
		}
	}
	return ec
}

func validateSOPWorkBranch(branch string, repository domain.RepositoryContext, definition domain.Repository) error {
	if !domain.ValidNewWorkBranchName(branch) {
		return fmt.Errorf("请提供合法的 Git 分支名")
	}
	repository.WorkBranch = branch
	if !existingDevelopmentBranch(repository) || branch == "agentflow-base" ||
		domain.SameGitBranch(branch, definition.DefaultBranch) || domain.SameGitBranch(branch, definition.IntegrateBranch) {
		return fmt.Errorf("分支名与主分支、集成分支或工作区基线冲突")
	}
	return nil
}

func (e *Engine) generateSOPWorkBranch(ctx context.Context, request SOPWorkBranchRequest, validate func(context.Context, string) error) (string, error) {
	if e.GenerateSOPWorkBranch == nil {
		return "", fmt.Errorf("AI 分支命名不可用，请检查 LOOP 执行器")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var invalid error
	for range 2 {
		branch, err := e.GenerateSOPWorkBranch(ctx, request)
		if err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		branch = strings.TrimSpace(branch)
		invalid = validate(ctx, branch)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if invalid == nil {
			return branch, nil
		}
		request.Feedback = invalid.Error()
	}
	return "", invalid
}
