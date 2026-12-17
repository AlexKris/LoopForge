package domain

import (
	"strings"
	"testing"
	"time"
)

func TestWorkBranchTemplateValidationAndFormatting(t *testing.T) {
	now := time.Date(2026, 12, 16, 16, 50, 30, 0, time.Local)
	vars := WorkBranchTemplateVars{
		ProjectKey:  "PRJA",
		IssueNumber: 26,
		SlugSource:  "\uFEFF\n  \r\nbranch-slug: fix-export-dates \r\n\n# Details",
		UserLogin:   "yanglingxiao",
		Now:         now,
	}

	cases := []struct {
		template string
		want     string
	}{
		{"loop-autodev/{number}-{timestamp}-{user}", "loop-autodev/26-202612161650-yanglingxiao"},
		{"loop-autofix/{number}-{slug}-{timestamp}-{user}", "loop-autofix/27-fix-export-dates-202612161650-yanglingxiao"},
		{"loop-autoclear/{issue}-{slug}-{timestamp}", "loop-autoclear/PRJA-26-fix-export-dates-202612161650"},
		{"dev/{project}/{number}-{timestamp}", "dev/PRJA/26-202612161650"},
		{"feat/{issue}-{slug}", "feat/PRJA-26-fix-export-dates"},
	}
	for _, tc := range cases {
		if err := ValidateWorkBranchTemplate(tc.template); err != nil {
			t.Fatalf("ValidateWorkBranchTemplate(%q): %v", tc.template, err)
		}
		v := vars
		if strings.HasPrefix(tc.template, "loop-autofix/") {
			v.IssueNumber = 27
		}
		got, err := FormatWorkBranchTemplate(tc.template, v)
		if err != nil {
			t.Fatalf("FormatWorkBranchTemplate(%q): %v", tc.template, err)
		}
		if got != tc.want {
			t.Fatalf("template %q = %q, want %q", tc.template, got, tc.want)
		}
	}

	// User login sanitization (dots/spaces/uppercase -> lowercase hyphenated segment).
	v := vars
	v.UserLogin = "John.Doe"
	got, err := FormatWorkBranchTemplate("task/{number}-{timestamp}-{user}", v)
	if err != nil || got != "task/26-202612161650-john-doe" {
		t.Fatalf("user sanitization got=%q err=%v", got, err)
	}

	// Invalid templates.
	invalidTemplates := []struct {
		tmpl        string
		wantContain string
	}{
		{"main", "至少须包含"},
		{"dev/{project}-{user}", "至少须包含"},
		{"task/{number}-{unknown}-{timestamp}", "{unknown}"},
		{"task/{issue}-{designSlug}-{timestamp}", "{designSlug}"},
		{"task/{number-{timestamp}", "未闭合"},
		{"../{number}-{timestamp}", "无效"},
		{"task/{number}-$foo-{timestamp}", "无效"},
	}
	for _, tc := range invalidTemplates {
		err := ValidateWorkBranchTemplate(tc.tmpl)
		if err == nil || !strings.Contains(err.Error(), tc.wantContain) {
			t.Fatalf("ValidateWorkBranchTemplate(%q) err=%v, want containing %q", tc.tmpl, err, tc.wantContain)
		}
	}

	// Invalid Branch-Slug sources.
	for _, bad := range []string{
		"",
		"Details\nBranch-Slug: second-line",
		"Branch-Slug: bad/path",
		"Branch-Slug: bad--slug",
		"Branch-Slug: UpperCase",
		"Branch-Slug: 1starts-digit",
		"Branch-Slug: " + strings.Repeat("a", 49),
	} {
		if _, err := ExtractBranchSlug(bad); err == nil {
			t.Fatalf("ExtractBranchSlug(%q) unexpectedly succeeded", bad)
		}
	}

	// Missing required runtime fields.
	if _, err := FormatWorkBranchTemplate("loop-autodev/{number}-{timestamp}", WorkBranchTemplateVars{Now: now}); err == nil {
		t.Fatal("expected error for missing IssueNumber")
	}
	if _, err := FormatWorkBranchTemplate("loop-autodev/{issue}-{timestamp}", WorkBranchTemplateVars{IssueNumber: 1, Now: now}); err == nil {
		t.Fatal("expected error for missing ProjectKey")
	}
	if _, err := FormatWorkBranchTemplate("loop-autodev/{number}-{user}", WorkBranchTemplateVars{IssueNumber: 1, UserLogin: "中文名", Now: now}); err == nil {
		t.Fatal("expected error for non-ASCII-only UserLogin")
	}
}

func TestNormalizeGitRemoteKey(t *testing.T) {
	want := "gitlab.example.com/risk/caxs-athena"
	for _, raw := range []string{
		"https://gitlab.example.com/risk/caxs-athena.git",
		"https://user:token@GITLAB.EXAMPLE.COM/risk/caxs-athena",
		"ssh://git@gitlab.example.com:6622/risk/caxs-athena.git",
		"git@gitlab.example.com:risk/caxs-athena.git",
	} {
		if got := NormalizeGitRemoteKey(raw); got != want {
			t.Fatalf("NormalizeGitRemoteKey(%q) = %q, want %q", raw, got, want)
		}
	}
}
