package skl

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ===========================================================================
// #2779: Refuse to rewrite an unreadable global lock & atomic/symlink writes

func TestV191_GlobalLock_IntegrityAndAtomicWrites(t *testing.T) {
	setup := func(t *testing.T) (stateDir, lockPath string) {
		t.Helper()
		home := t.TempDir()
		v190HermeticEnv(t, home)
		stateDir = filepath.Join(home, ".state")
		lockPath = GetSkillLockPath()
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		return stateDir, lockPath
	}
	entry := SkillLockEntry{Source: "x/gamma", SourceType: "github"}

	t.Run("missing lock reads as empty and old version wipes", func(t *testing.T) {
		_, lockPath := setup(t)
		got, err := ReadSkillLock()
		if err != nil {
			t.Fatalf("missing lock err = %v", err)
		}
		if got.Version != GlobalLockVer || len(got.Skills) != 0 {
			t.Fatalf("missing lock = %+v", got)
		}
		if err := os.WriteFile(lockPath, []byte(`{"version":2,"skills":{"alpha":{"source":"x/alpha"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err = ReadSkillLock()
		if err != nil {
			t.Fatalf("old version err = %v", err)
		}
		if len(got.Skills) != 0 {
			t.Fatalf("expected old version wiped, got %+v", got.Skills)
		}
	})

	invalidCases := []struct {
		name    string
		content string
	}{
		{"truncated JSON", `{"version":3,"skills":{"alpha":{"source":"x/alpha"},"beta":{"source":"x/be`},
		{"empty file", ``},
		{"null", `null`},
		{"array", `[]`},
		{"string version", `{"version":"3","skills":{}}`},
		{"no skills map", `{"version":3}`},
	}
	for _, tc := range invalidCases {
		t.Run("refuses to rewrite "+tc.name, func(t *testing.T) {
			_, lockPath := setup(t)
			if err := os.WriteFile(lockPath, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			err := AddSkillToLock("gamma", entry)
			if !IsDiagnostic(err, CodeInvalidGlobalLock) {
				t.Fatalf("AddSkillToLock err = %v, want %s", err, CodeInvalidGlobalLock)
			}
			raw, _ := os.ReadFile(lockPath)
			if string(raw) != tc.content {
				t.Fatalf("corrupt lock was overwritten: got %q want %q", string(raw), tc.content)
			}
		})
	}

	t.Run("rethrows non-ENOENT read errors without wrapping as invalid lock", func(t *testing.T) {
		_, lockPath := setup(t)
		if err := os.MkdirAll(lockPath, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := ReadSkillLock()
		if err == nil {
			t.Fatal("expected error reading directory as lock file")
		}
		if IsDiagnostic(err, CodeInvalidGlobalLock) {
			t.Fatalf("directory read error should not be %s: %v", CodeInvalidGlobalLock, err)
		}
	})

	t.Run("skips preference writes on invalid lock and warns", func(t *testing.T) {
		_, lockPath := setup(t)
		const bad = `{"version":3,"skills":{"alpha":`
		if err := os.WriteFile(lockPath, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		var warnBuf bytes.Buffer
		origWarn := globalLockWarnWriter
		globalLockWarnWriter = &warnBuf
		t.Cleanup(func() { globalLockWarnWriter = origWarn })

		if err := SaveSelectedAgents([]string{"cursor"}); err != nil {
			t.Fatalf("SaveSelectedAgents err = %v", err)
		}
		if err := DismissPrompt("findSkillsPrompt"); err != nil {
			t.Fatalf("DismissPrompt err = %v", err)
		}
		raw, _ := os.ReadFile(lockPath)
		if string(raw) != bad {
			t.Fatalf("invalid lock modified: %q", string(raw))
		}
		if strings.Count(warnBuf.String(), CodeInvalidGlobalLock) != 2 {
			t.Fatalf("expected 2 warnings, got %q", warnBuf.String())
		}
	})

	t.Run("atomic replace leaves no temp files behind", func(t *testing.T) {
		_, lockPath := setup(t)
		if err := os.WriteFile(lockPath, []byte(`{"version":3,"skills":{"alpha":{"source":"x/alpha","sourceType":"github"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := AddSkillToLock("gamma", entry); err != nil {
			t.Fatalf("AddSkillToLock: %v", err)
		}
		lock, err := ReadSkillLock()
		if err != nil || len(lock.Skills) != 2 {
			t.Fatalf("lock = %+v, err = %v", lock.Skills, err)
		}
		entries, err := os.ReadDir(filepath.Dir(lockPath))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != ".skill-lock.json" {
			t.Fatalf("unexpected files in lock dir: %v", entries)
		}
	})

	t.Run("writes through symlinked global lock", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinked lock test requires POSIX symlinks")
		}
		stateDir, lockPath := setup(t)
		target := filepath.Join(stateDir, "dotfiles-lock.json")
		if err := os.WriteFile(target, []byte(`{"version":3,"skills":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, lockPath); err != nil {
			t.Fatal(err)
		}
		if err := AddSkillToLock("gamma", entry); err != nil {
			t.Fatalf("AddSkillToLock: %v", err)
		}
		st, err := os.Lstat(lockPath)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected lockPath to remain a symlink, st=%v err=%v", st, err)
		}
		raw, _ := os.ReadFile(target)
		if !strings.Contains(string(raw), `"gamma"`) {
			t.Fatalf("target file missing gamma: %s", string(raw))
		}
	})

	t.Run("list warns on invalid global lock while update and remove fail", func(t *testing.T) {
		_, lockPath := setup(t)
		project := t.TempDir()
		if err := os.WriteFile(lockPath, []byte(`{"version":3,"skills":`), 0o644); err != nil {
			t.Fatal(err)
		}

		var out, errb bytes.Buffer
		if code := runList([]string{"-g"}, project, &out, &errb); code != 0 || !strings.Contains(errb.String(), CodeInvalidGlobalLock) {
			t.Fatalf("list -g: code=%d out=%q err=%q", code, out.String(), errb.String())
		}

		out.Reset()
		errb.Reset()
		if code := runUpdate([]string{"-g"}, UpdateModeCheck, project, &out, &errb, strings.NewReader("")); code != 1 || !strings.Contains(errb.String(), CodeInvalidGlobalLock) {
			t.Fatalf("check -g: code=%d out=%q err=%q", code, out.String(), errb.String())
		}

		out.Reset()
		errb.Reset()
		if code := runRemove([]string{"alpha"}, RemoveOptions{Global: true, Yes: true}, project, &out, &errb, strings.NewReader("")); code != 1 || !strings.Contains(errb.String(), CodeInvalidGlobalLock) {
			t.Fatalf("remove -g: code=%d out=%q err=%q", code, out.String(), errb.String())
		}
	})
}

// ===========================================================================
// #2846: Versioned Claude Code AI_AGENT

func TestV191_DetectAgent_VersionedClaudeCode(t *testing.T) {
	for _, name := range []string{"claude-code_2-1-326_agent", "claude-code", "claude"} {
		got, ok := GetAgentType(name)
		if !ok || got != "claude-code" {
			t.Errorf("GetAgentType(%q) = (%q, %v), want (claude-code, true)", name, got, ok)
		}
	}
	for _, name := range []string{"unknown-agent", "unknown-agent_1-0-0_agent", ""} {
		if got, ok := GetAgentType(name); ok {
			t.Errorf("GetAgentType(%q) = (%q, true), want false", name, got)
		}
	}

	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	source := filepath.Join(root, "source")
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".augment"), 0o755)
	_ = os.MkdirAll(filepath.Join(project, ".claude"), 0o755)
	_ = os.MkdirAll(filepath.Join(source, "skills", "ver-skill"), 0o755)
	_ = os.WriteFile(filepath.Join(source, "skills", "ver-skill", "SKILL.md"),
		[]byte("---\nname: ver-skill\ndescription: versioned AI_AGENT skill\n---\n"), 0o644)

	v190HermeticEnv(t, home)
	t.Setenv("AI_AGENT", "claude-code_2-1-326_agent")

	var out, errb bytes.Buffer
	nonInt := false
	code := RunAddWithIO([]string{source, "-y"}, AddIO{Stdout: &out, Stderr: &errb, Cwd: project, Interactive: &nonInt})
	if code != 0 {
		t.Fatalf("add exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(project, ".claude", "skills", "ver-skill", "SKILL.md")); err != nil {
		t.Fatalf("expected skill installed for claude-code: %v", err)
	}
	if strings.Contains(out.String(), "Augment") {
		t.Errorf("expected Augment not targeted, got:\n%s", out.String())
	}
}

// ===========================================================================
// #2787: GitHub compare links in project skill update checks

func TestV191_BuildGitHubCompareURL_AndCheckOutput(t *testing.T) {
	oldCommit := strings.Repeat("a", 40)
	newCommit := strings.Repeat("b", 40)
	repo := "https://github.com/example/skills.git"

	if got := BuildGitHubCompareURL(repo, oldCommit, newCommit); got != "https://github.com/example/skills/compare/"+oldCommit+".."+newCommit {
		t.Fatalf("BuildGitHubCompareURL = %q", got)
	}
	for _, got := range []string{
		BuildGitHubCompareURL(repo, "", newCommit),
		BuildGitHubCompareURL(repo, oldCommit, "main"),
		BuildGitHubCompareURL(repo, newCommit, newCommit),
		BuildGitHubCompareURL("https://gitlab.com/org/repo", oldCommit, newCommit),
		BuildGitHubCompareURL("https://github.com/example/..", oldCommit, newCommit),
	} {
		if got != "" {
			t.Errorf("expected empty compare URL, got %q", got)
		}
	}

	if !IsGitInstalled() {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	upstream := filepath.Join(root, "upstream")
	_ = os.MkdirAll(home, 0o755)
	_ = os.MkdirAll(project, 0o755)
	_ = os.MkdirAll(filepath.Join(upstream, "skills", "alpha"), 0o755)
	v190HermeticEnv(t, home)

	const ghURL = "https://github.com/example/skills.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+v190FileURL(upstream)+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", ghURL)

	v190Git(t, upstream, "init", "-q", "-b", "main")
	publish := func(body string) string {
		_ = os.WriteFile(filepath.Join(upstream, "skills", "alpha", "SKILL.md"),
			[]byte("---\nname: alpha\ndescription: alpha\n---\n"+body+"\n"), 0o644)
		v190Git(t, upstream, "add", ".")
		v190Git(t, upstream, "commit", "-q", "-m", body)
		return v190Git(t, upstream, "rev-parse", "HEAD")
	}
	c1 := publish("v1")
	h1, err := ComputeSkillFolderHash(filepath.Join(upstream, "skills", "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CopySkillDirectory(filepath.Join(upstream, "skills", "alpha"), filepath.Join(project, ".agents", "skills", "alpha"), "", false); err != nil {
		t.Fatal(err)
	}
	if err := WriteLocalLock(LocalSkillLockFile{
		Version: LocalLockVer,
		Skills: map[string]LocalSkillLockEntry{
			"alpha": {
				Source:       "example/skills",
				SourceType:   "github",
				SkillPath:    "skills/alpha/SKILL.md",
				ComputedHash: h1,
				Commit:       c1,
			},
		},
	}, project); err != nil {
		t.Fatal(err)
	}

	// Missing on disk with unchanged upstream -> reports update WITHOUT compare link.
	_ = os.RemoveAll(filepath.Join(project, ".agents", "skills", "alpha"))
	var out, errb bytes.Buffer
	if code := runUpdate([]string{"-p"}, UpdateModeCheck, project, &out, &errb, strings.NewReader("")); code != 1 {
		t.Fatalf("check missing exit=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if strings.Contains(out.String(), "Repository changes:") {
		t.Errorf("missing-on-disk skill should not print compare URL:\n%s", out.String())
	}

	// Upstream advances -> prints compare link between c1 and c2.
	c2 := publish("v2")
	out.Reset()
	errb.Reset()
	if code := runUpdate([]string{"-p"}, UpdateModeCheck, project, &out, &errb, strings.NewReader("")); code != 1 {
		t.Fatalf("check outdated exit=%d out=%q err=%q", code, out.String(), errb.String())
	}
	wantLink := "  Repository changes: https://github.com/example/skills/compare/" + c1 + ".." + c2
	if !strings.Contains(out.String(), wantLink) {
		t.Fatalf("expected %q in check output:\n%s", wantLink, out.String())
	}
}

// ===========================================================================
// #2776: sync --frozen-lockfile fetches remote skills at their locked commit

func TestV191_SyncFrozenLockfile_RestoresLockedCommit(t *testing.T) {
	if !IsGitInstalled() {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	repo := filepath.Join(root, "repo")
	_ = os.MkdirAll(home, 0o755)
	_ = os.MkdirAll(project, 0o755)
	_ = os.MkdirAll(filepath.Join(repo, "skills", "alpha"), 0o755)
	v190HermeticEnv(t, home)

	const remoteURL = "https://git.example.test/owner/remote-skills.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+v190FileURL(repo)+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", remoteURL)

	v190Git(t, repo, "init", "-q", "-b", "main")
	publish := func(body string) string {
		_ = os.WriteFile(filepath.Join(repo, "skills", "alpha", "SKILL.md"),
			[]byte("---\nname: alpha\ndescription: alpha\n---\n"+body+"\n"), 0o644)
		v190Git(t, repo, "add", ".")
		v190Git(t, repo, "commit", "-q", "-m", body)
		return v190Git(t, repo, "rev-parse", "HEAD")
	}
	c1 := publish("v1-pinned")
	h1, err := ComputeSkillFolderHash(filepath.Join(repo, "skills", "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	// Upstream moves forward to v2 after lock was written.
	publish("v2-upstream")

	pkgJSON := `{"name":"app","skills":[{"source":"` + remoteURL + `","skills":["alpha"]}]}`
	if err := os.WriteFile(filepath.Join(project, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteLocalLock(LocalSkillLockFile{
		Version: LocalLockVer,
		Skills: map[string]LocalSkillLockEntry{
			"alpha": {
				Source:       remoteURL,
				SourceType:   "git",
				SourceUrl:    remoteURL,
				SkillPath:    "skills/alpha/SKILL.md",
				ComputedHash: h1,
				Commit:       c1,
				Via:          "package.json",
			},
		},
	}, project); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	frozen := true
	code := runSync(SyncOptions{Yes: true, FrozenLockfile: &frozen, Agent: []AgentType{"codex"}}, project, &out, &errb)
	if code != 0 {
		t.Fatalf("sync --frozen-lockfile exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	body, err := os.ReadFile(filepath.Join(project, ".agents", "skills", "alpha", "SKILL.md"))
	if err != nil || !strings.Contains(string(body), "v1-pinned") {
		t.Fatalf("expected pinned v1 content, got %q (err=%v)", string(body), err)
	}
}

// ===========================================================================
// #2821: ShortenPath matches whole path segments only

func TestV191_ShortenPath_WholeSegmentsOnly(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "hb")
	project := filepath.Join(root, "hbx")
	_ = os.MkdirAll(home, 0o755)
	_ = os.MkdirAll(project, 0o755)
	v190HermeticEnv(t, home)

	skillPath := filepath.Join(project, ".agents", "skills", "demo")
	got := ShortenPath(skillPath, project)
	if strings.HasPrefix(got, "~") {
		t.Fatalf("ShortenPath(%q, %q) = %q, must not match partial HOME prefix", skillPath, project, got)
	}
	want := "." + string(filepath.Separator) + filepath.Join(".agents", "skills", "demo")
	if got != want {
		t.Fatalf("ShortenPath = %q, want %q", got, want)
	}
	// Exact home and child of home still shorten to ~.
	if got := ShortenPath(home, project); got != "~" {
		t.Errorf("ShortenPath(home) = %q, want ~", got)
	}
	inHome := filepath.Join(home, ".agents", "skills", "demo")
	wantHome := "~" + string(filepath.Separator) + filepath.Join(".agents", "skills", "demo")
	if got := ShortenPath(inHome, project); got != wantHome {
		t.Errorf("ShortenPath(inHome) = %q, want %q", got, wantHome)
	}
}

// ===========================================================================
// #2822: Well-known skill file downloads time out instead of hanging

func TestV191_WellKnownFileFetch_Timeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/skills/index.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"skills":[{"name":"slow","description":"slow skill","files":["SKILL.md"]}]}`))
		case "/.well-known/skills/slow/SKILL.md":
			select {
			case <-release:
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	orig := wellKnownFileFetchTimeout
	wellKnownFileFetchTimeout = 100 * time.Millisecond
	t.Cleanup(func() { wellKnownFileFetchTimeout = orig })

	start := time.Now()
	skills, err := DiscoverWellKnownSkills(srv.URL, false)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DiscoverWellKnownSkills err = %v", err)
	}
	if len(skills) != 0 {
		t.Fatalf("expected 0 skills on hung SKILL.md, got %d", len(skills))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected timeout quickly, took %v", elapsed)
	}
}

// ===========================================================================
// #2671: Collapse symlinked skill paths to one discovery entry

func TestV191_DiscoverSkills_CollapsesSymlinkedPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink discovery test requires POSIX symlinks")
	}
	repo := t.TempDir()
	skillDir := filepath.Join(repo, ".agents", "skills", "alpha")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: alpha\ndescription: symlinked alias test\n---\n"), 0o644)
	if err := os.Symlink(filepath.Join(repo, ".agents"), filepath.Join(repo, ".claude")); err != nil {
		t.Fatal(err)
	}

	found, err := DiscoverSkills(repo, "", DiscoverSkillsOptions{FullDepth: true, IncludeDuplicateNames: true})
	if err != nil {
		t.Fatalf("DiscoverSkills: %v", err)
	}
	if len(found) != 1 || found[0].Name != "alpha" {
		t.Fatalf("expected 1 collapsed alpha skill, got %+v", found)
	}
}

// ===========================================================================
// #2801 & #2804: Global removal scope filtering & symlinked agent dir safety

func TestV191_RemoveGlobal_PreservesProjectAndSymlinkedCanonical(t *testing.T) {
	t.Run("global removal preserves Eve project skill and rejects unsupported-only target (#2801)", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		project := filepath.Join(root, "project")
		_ = os.MkdirAll(filepath.Join(home, ".claude", "skills", "shared-skill"), 0o755)
		_ = os.MkdirAll(filepath.Join(home, ".agents", "skills", "shared-skill"), 0o755)
		_ = os.MkdirAll(filepath.Join(project, "agent", "skills", "shared-skill"), 0o755)
		_ = os.WriteFile(filepath.Join(project, "package.json"), []byte(`{"dependencies":{"eve":"1.0.0"}}`), 0o644)
		for _, d := range []string{
			filepath.Join(home, ".claude", "skills", "shared-skill"),
			filepath.Join(home, ".agents", "skills", "shared-skill"),
			filepath.Join(project, "agent", "skills", "shared-skill"),
		} {
			_ = os.WriteFile(filepath.Join(d, "SKILL.md"), []byte("---\nname: shared-skill\ndescription: test\n---\n"), 0o644)
		}
		v190HermeticEnv(t, home)

		// Explicit global removal for an agent without globalSkillsDir fails with SKILLS_NO_TARGET_AGENTS.
		res := RemoveInstalledSkills([]string{"shared-skill"}, RemoveInstalledOptions{
			Global: true, Cwd: project, TargetAgents: []AgentType{"eve"},
		})
		if len(res) != 1 || res[0].Success || !strings.Contains(res[0].Error, CodeNoTargetAgents) {
			t.Fatalf("expected %s error, got %+v", CodeNoTargetAgents, res)
		}

		// Global removal of claude-code removes global canonical (eve is ignored for global scope)
		// while leaving project's agent/skills/shared-skill untouched.
		res = RemoveInstalledSkills([]string{"shared-skill"}, RemoveInstalledOptions{
			Global: true, Cwd: project, TargetAgents: []AgentType{"claude-code"},
		})
		if len(res) != 1 || !res[0].Success {
			t.Fatalf("global remove failed: %+v", res)
		}
		if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "shared-skill")); !os.IsNotExist(err) {
			t.Errorf("expected global canonical skill removed, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(project, "agent", "skills", "shared-skill", "SKILL.md")); err != nil {
			t.Errorf("expected project eve skill preserved, err=%v", err)
		}
	})

	t.Run("does not delete canonical skill through symlinked agent skills dir (#2804)", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinked agent skills dir test requires POSIX symlinks")
		}
		root := t.TempDir()
		home := filepath.Join(root, "home")
		_ = os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755)
		_ = os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755)
		_ = os.MkdirAll(filepath.Join(home, ".claude", "skills", "mirrored"), 0o755)
		canonicalSkills := filepath.Join(home, ".agents", "skills")
		canonical := filepath.Join(canonicalSkills, "mirrored")
		_ = os.MkdirAll(canonical, 0o755)
		if err := os.Symlink(canonicalSkills, filepath.Join(home, ".gemini", "config", "skills")); err != nil {
			t.Fatal(err)
		}
		md := []byte("---\nname: mirrored\ndescription: mirrored skill\n---\n")
		_ = os.WriteFile(filepath.Join(canonical, "SKILL.md"), md, 0o644)
		_ = os.WriteFile(filepath.Join(home, ".claude", "skills", "mirrored", "SKILL.md"), md, 0o644)
		v190HermeticEnv(t, home)

		var out, errb bytes.Buffer
		code := runRemove([]string{"mirrored"}, RemoveOptions{Global: true, Agent: []AgentType{"antigravity"}, Yes: true}, home, &out, &errb, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("remove -g -a antigravity exit=%d out=%s err=%s", code, out.String(), errb.String())
		}
		if _, err := os.Stat(filepath.Join(canonical, "SKILL.md")); err != nil {
			t.Fatalf("canonical skill was deleted through symlinked agent dir: %v", err)
		}

		// Per-skill symlink in ~/.claude/skills/mirrored is still removed without touching canonical.
		claudeLink := filepath.Join(home, ".claude", "skills", "mirrored")
		_ = os.RemoveAll(claudeLink)
		if err := os.Symlink(canonical, claudeLink); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errb.Reset()
		code = runRemove([]string{"mirrored"}, RemoveOptions{Global: true, Agent: []AgentType{"claude-code"}, Yes: true}, home, &out, &errb, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("remove -g -a claude-code exit=%d out=%s err=%s", code, out.String(), errb.String())
		}
		if _, err := os.Lstat(claudeLink); !os.IsNotExist(err) {
			t.Errorf("expected per-skill symlink removed, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(canonical, "SKILL.md")); err != nil {
			t.Fatalf("canonical skill should remain while antigravity still uses it: %v", err)
		}
	})
}

// ===========================================================================
// #2792: update -g lists skipped global skills instead of saying all up to date

func TestV191_UpdateGlobal_ListsSkippedSkillsWhenCheckableUpToDate(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	v190HermeticEnv(t, home)

	const hash = "abc123"
	_ = os.MkdirAll(filepath.Join(home, ".agents", "skills", "up-to-date"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".agents", "skills", "up-to-date", "SKILL.md"),
		[]byte("---\nname: up-to-date\ndescription: d\n---\n"), 0o644)

	if err := WriteSkillLock(SkillLockFile{
		Version: GlobalLockVer,
		Skills: map[string]SkillLockEntry{
			"up-to-date": {
				Source:          "owner/repo",
				SourceType:      "github",
				SourceUrl:       "https://github.com/owner/repo",
				SkillPath:       "skills/up-to-date/SKILL.md",
				SkillFolderHash: hash,
			},
			"local-only": {
				Source:     "/tmp/local",
				SourceType: "local",
				SourceUrl:  "/tmp/local",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	origFetch := updateFetch
	updateFetch = func(req SourceRequest) (*FetchedSource, error) {
		dir := t.TempDir()
		sdir := filepath.Join(dir, "skills", "up-to-date")
		_ = os.MkdirAll(sdir, 0o755)
		_ = os.WriteFile(filepath.Join(sdir, "SKILL.md"), []byte("---\nname: up-to-date\ndescription: d\n---\n"), 0o644)
		return &FetchedSource{
			RootDir: dir,
			Skills: []FetchedSkill{{
				Skill:      Skill{Name: "up-to-date", Description: "d", Path: sdir},
				SkillPath:  "skills/up-to-date/SKILL.md",
				FolderHash: hash,
			}},
		}, nil
	}
	t.Cleanup(func() { updateFetch = origFetch })

	var out, errb bytes.Buffer
	code := runUpdate([]string{"-g", "-y"}, UpdateModeUpdate, project, &out, &errb, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("update -g exit=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if strings.Contains(out.String(), "All global skills are up to date") {
		t.Errorf("should not report all up to date when skipped skills exist:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "local-only") || !strings.Contains(out.String(), "cannot be checked automatically") {
		t.Errorf("expected skipped local-only skill listed:\n%s", out.String())
	}
}

// ===========================================================================
// #2847: Copy mode skips missing project agent dirs (with all-skipped fallback)

func TestV191_CopyMode_SkipsMissingProjectAgentDirs(t *testing.T) {
	makeSource := func(t *testing.T, name string) string {
		t.Helper()
		src := t.TempDir()
		dir := filepath.Join(src, "skills", name)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "SKILL.md"),
			[]byte("---\nname: "+name+"\ndescription: copy mode test\n---\n"), 0o644)
		return src
	}

	t.Run("skips missing project dir in copy mode and reports written path in JSON", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		project := filepath.Join(root, "project")
		_ = os.MkdirAll(filepath.Join(home, ".augment"), 0o755)
		_ = os.MkdirAll(project, 0o755)
		v190HermeticEnv(t, home)
		t.Setenv("AUGMENT_AGENT", "1")
		src := makeSource(t, "augment-copy")

		var out, errb bytes.Buffer
		nonInt := false
		code := RunAddWithIO([]string{src, "-y", "--copy"}, AddIO{Stdout: &out, Stderr: &errb, Cwd: project, Interactive: &nonInt})
		if code != 0 {
			t.Fatalf("add --copy exit=%d out=%s err=%s", code, out.String(), errb.String())
		}
		if _, err := os.Stat(filepath.Join(project, ".augment")); !os.IsNotExist(err) {
			t.Errorf("expected .augment not created, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(project, ".agents", "skills", "augment-copy", "SKILL.md")); err != nil {
			t.Fatalf("expected universal copy written: %v", err)
		}
		if !strings.Contains(out.String(), "skipped: Augment (project directory not found)") {
			t.Errorf("expected skipped Augment message, got:\n%s", out.String())
		}

		// JSON output reports the written path, not the skipped .augment path.
		project2 := filepath.Join(root, "project2")
		_ = os.MkdirAll(project2, 0o755)
		out.Reset()
		errb.Reset()
		code = RunAddWithIO([]string{src, "-y", "--copy", "--json"}, AddIO{Stdout: &out, Stderr: &errb, Cwd: project2, Interactive: &nonInt})
		if code != 0 {
			t.Fatalf("add --copy --json exit=%d out=%s err=%s", code, out.String(), errb.String())
		}
		var results []AddJSONResult
		if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 {
			t.Fatalf("json parse err=%v out=%s", err, out.String())
		}
		if strings.Contains(results[0].Path, ".augment") {
			t.Errorf("JSON path should be written path, got %q", results[0].Path)
		}
		if _, err := os.Stat(results[0].Path); err != nil {
			t.Errorf("JSON path %q does not exist: %v", results[0].Path, err)
		}
	})

	t.Run("creates missing agent dir when all non-conflicted copy targets would be skipped", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		project := filepath.Join(root, "project")
		_ = os.MkdirAll(filepath.Join(home, ".augment"), 0o755)
		inner := filepath.Join(project, ".agents", "skills", "cat-copy", "inner")
		_ = os.MkdirAll(inner, 0o755)
		_ = os.WriteFile(filepath.Join(inner, "SKILL.md"), []byte("---\nname: inner\ndescription: inner\n---\n"), 0o644)
		v190HermeticEnv(t, home)
		t.Setenv("AUGMENT_AGENT", "1")
		src := makeSource(t, "cat-copy")

		var out, errb bytes.Buffer
		nonInt := false
		code := RunAddWithIO([]string{src, "-y", "--copy"}, AddIO{Stdout: &out, Stderr: &errb, Cwd: project, Interactive: &nonInt})
		if code != 0 {
			t.Fatalf("add --copy fallback exit=%d out=%s err=%s", code, out.String(), errb.String())
		}
		if _, err := os.Stat(filepath.Join(project, ".augment", "skills", "cat-copy", "SKILL.md")); err != nil {
			t.Fatalf("expected fallback copy into .augment/skills/cat-copy: %v", err)
		}
	})

	t.Run("InstallBlobSkillForAgent skips missing project agent dir in copy mode", func(t *testing.T) {
		home, cwd := instTestEnv(t)
		_ = home
		res := InstallBlobSkillForAgent("blob-skip", []InstallFile{
			{Path: "SKILL.md", Contents: []byte("---\nname: blob-skip\ndescription: d\n---\n")},
		}, "augment", InstallOptions{Cwd: cwd, Mode: InstallModeCopy})
		if !res.Success || !res.Skipped || res.SkipReason != SkipReasonMissingAgentProjectDirectory {
			t.Fatalf("unexpected blob copy result: %+v", res)
		}
		if _, err := os.Stat(filepath.Join(cwd, ".augment")); !os.IsNotExist(err) {
			t.Errorf("expected .augment not created, err=%v", err)
		}
	})
}
