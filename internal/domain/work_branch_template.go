package domain

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxBranchSlugLen = 48

var (
	workBranchTemplateCharPattern = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
	branchSlugPattern             = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	templatePlaceholderPattern    = regexp.MustCompile(`\{[^{}]*\}`)
)

var allowedWorkBranchPlaceholders = map[string]bool{
	"{project}":   true,
	"{number}":    true,
	"{issue}":     true,
	"{slug}":      true,
	"{timestamp}": true,
	"{user}":      true,
}

// WorkBranchTemplateVars holds structured values resolved when a LOOP starts.
type WorkBranchTemplateVars struct {
	ProjectKey  string
	IssueNumber int
	SlugSource  string
	UserLogin   string
	Now         time.Time
}

// ValidateWorkBranchTemplate checks syntax, placeholder names, uniqueness
// requirement, and Git ref validity using representative sample values.
func ValidateWorkBranchTemplate(template string) error {
	template = strings.TrimSpace(template)
	if template == "" {
		return nil
	}
	if err := validateWorkBranchTemplateTokens(template); err != nil {
		return err
	}
	sample := WorkBranchTemplateVars{
		ProjectKey:  "DEMO",
		IssueNumber: 1,
		SlugSource:  "Branch-Slug: example",
		UserLogin:   "alice",
		Now:         time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local),
	}
	branch, err := FormatWorkBranchTemplate(template, sample)
	if err != nil {
		return err
	}
	for _, reserved := range []string{"main", "master", "agentflow-base"} {
		if SameGitBranch(branch, reserved) {
			return fmt.Errorf("工作分支模板不能生成受保护分支 %s", reserved)
		}
	}
	return nil
}

func validateWorkBranchTemplateTokens(template string) error {
	if template == "" {
		return fmt.Errorf("工作分支模板不能为空")
	}
	matches := templatePlaceholderPattern.FindAllString(template, -1)
	stripped := templatePlaceholderPattern.ReplaceAllString(template, "")
	if strings.ContainsAny(stripped, "{}") {
		return fmt.Errorf("工作分支模板存在未闭合的大括号占位符")
	}
	hasDistinguisher := false
	for _, token := range matches {
		if !allowedWorkBranchPlaceholders[token] {
			return fmt.Errorf("工作分支模板包含未知占位符 %s（支持：{project}、{number}、{issue}、{slug}、{timestamp}、{user}）", token)
		}
		if token == "{timestamp}" || token == "{number}" || token == "{issue}" {
			hasDistinguisher = true
		}
	}
	if !hasDistinguisher {
		return fmt.Errorf("工作分支模板至少须包含 {timestamp}、{number} 或 {issue} 之一，避免生成固定分支名")
	}
	return nil
}

// ExtractBranchSlug reads a strict English slug from the first non-empty line
// of source (tolerating a leading UTF-8 BOM and case-insensitive key name).
func ExtractBranchSlug(source string) (string, error) {
	source = strings.TrimPrefix(source, "\uFEFF")
	first := ""
	for _, raw := range strings.Split(source, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			first = trimmed
			break
		}
	}
	const prefix = "Branch-Slug:"
	if len(first) < len(prefix) || !strings.EqualFold(first[:len(prefix)], prefix) {
		return "", fmt.Errorf("请在需求描述首行填写 Branch-Slug: fix-example，限 48 位小写英文、数字和连字符，以字母开头")
	}
	slug := strings.TrimSpace(first[len(prefix):])
	if slug == "" || len(slug) > maxBranchSlugLen || !branchSlugPattern.MatchString(slug) {
		return "", fmt.Errorf("请在需求描述首行填写 Branch-Slug: fix-example，限 48 位小写英文、数字和连字符，以字母开头")
	}
	return slug, nil
}

// FormatWorkBranchTemplate renders a LOOP work branch template using structured
// run context and validates the resulting Git branch name.
func FormatWorkBranchTemplate(template string, vars WorkBranchTemplateVars) (string, error) {
	template = strings.TrimSpace(template)
	if err := validateWorkBranchTemplateTokens(template); err != nil {
		return "", err
	}
	projectKey := strings.TrimSpace(vars.ProjectKey)
	needsProject := strings.Contains(template, "{project}") || strings.Contains(template, "{issue}")
	needsNumber := strings.Contains(template, "{number}") || strings.Contains(template, "{issue}")
	if needsProject && projectKey == "" {
		return "", fmt.Errorf("缺少项目标识，无法渲染工作分支模板")
	}
	if needsNumber && vars.IssueNumber <= 0 {
		return "", fmt.Errorf("缺少需求编号，无法渲染工作分支模板")
	}
	issue := ""
	if needsProject && needsNumber {
		issue = fmt.Sprintf("%s-%d", projectKey, vars.IssueNumber)
	}
	number := ""
	if vars.IssueNumber > 0 {
		number = strconv.Itoa(vars.IssueNumber)
	}
	slug := ""
	if strings.Contains(template, "{slug}") {
		var err error
		slug, err = ExtractBranchSlug(vars.SlugSource)
		if err != nil {
			return "", err
		}
	}
	user := ""
	if strings.Contains(template, "{user}") {
		var err error
		user, err = sanitizeUserBranchSegment(vars.UserLogin)
		if err != nil {
			return "", err
		}
	}
	now := vars.Now
	if now.IsZero() {
		now = time.Now()
	}
	stamp := now.In(time.Local).Format("200601021504")
	branch := strings.NewReplacer(
		"{project}", projectKey,
		"{number}", number,
		"{issue}", issue,
		"{slug}", slug,
		"{timestamp}", stamp,
		"{user}", user,
	).Replace(template)
	if len(branch) > 255 || !workBranchTemplateCharPattern.MatchString(branch) || !ValidNewWorkBranchName(branch) {
		return "", fmt.Errorf("工作分支模板渲染结果无效，请检查占位符、长度和 Git 分支名规范")
	}
	return branch, nil
}

func sanitizeUserBranchSegment(login string) (string, error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return "", fmt.Errorf("缺少责任人登录名，无法渲染 {user} 占位符")
	}
	var b strings.Builder
	for _, r := range strings.ToLower(login) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	segment := strings.Trim(b.String(), "-.")
	if segment == "" {
		return "", fmt.Errorf("责任人登录名 %q 无法生成合法的 Git 分支片段", login)
	}
	return segment, nil
}

// NormalizeGitRemoteKey maps HTTP(S), SSH, SCP-style, and local remote paths
// referring to the same Git repository to one canonical comparison key.
func NormalizeGitRemoteKey(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	if filepath.IsAbs(remote) {
		return "path:" + strings.TrimSuffix(filepath.Clean(remote), ".git")
	}
	// SCP-style syntax: [user@]host:org/repo.git
	if !strings.Contains(remote, "://") {
		if hostPart, pathPart, ok := strings.Cut(remote, ":"); ok && hostPart != "" && !strings.Contains(hostPart, "/") {
			if _, afterAt, hasAt := strings.Cut(hostPart, "@"); hasAt {
				hostPart = afterAt
			}
			host := strings.ToLower(strings.TrimSpace(hostPart))
			p := strings.TrimSuffix(strings.Trim(strings.TrimSpace(pathPart), "/"), ".git")
			if host != "" && p != "" {
				return host + "/" + p
			}
		}
		return strings.ToLower(strings.TrimSuffix(strings.TrimRight(remote, "/"), ".git"))
	}
	parsed, err := url.Parse(remote)
	if err != nil {
		return strings.ToLower(strings.TrimSuffix(strings.TrimRight(remote, "/"), ".git"))
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	p := strings.TrimSuffix(strings.Trim(strings.TrimSpace(parsed.Path), "/"), ".git")
	if host == "" {
		return "path:" + p
	}
	return host + "/" + p
}
