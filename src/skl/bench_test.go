package skl

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupBenchEnv(b *testing.B) (home, configHome, stateHome, cwd string) {
	b.Helper()
	root := b.TempDir()
	home = filepath.Join(root, "home")
	configHome = filepath.Join(root, "config")
	stateHome = filepath.Join(root, "state")
	cwd = filepath.Join(root, "project")
	for _, d := range []string{home, configHome, stateHome, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			b.Fatal(err)
		}
	}
	// Register RefreshAgents before b.Setenv so LIFO cleanup restores env vars first.
	b.Cleanup(RefreshAgents)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("XDG_CONFIG_HOME", configHome)
	b.Setenv("XDG_STATE_HOME", stateHome)
	b.Setenv("GH_HOST", "")
	b.Setenv("INSTALL_INTERNAL_SKILLS", "")
	for _, k := range []string{
		"AI_AGENT", "CURSOR_TRACE_ID", "CURSOR_AGENT", "CURSOR_EXTENSION_HOST_ROLE",
		"GEMINI_CLI", "CODEX_SANDBOX", "CODEX_CI", "CODEX_THREAD_ID",
		"ANTIGRAVITY_AGENT", "AUGMENT_AGENT", "OPENCODE_CLIENT",
		"CLAUDECODE", "CLAUDE_CODE", "CLAUDE_CODE_IS_COWORK", "REPL_ID",
		"COPILOT_MODEL", "COPILOT_ALLOW_ALL", "COPILOT_GITHUB_TOKEN",
		"CI", "GITHUB_ACTIONS", "GITLAB_CI", "CIRCLECI", "TRAVIS",
		"BUILDKITE", "JENKINS_URL", "TEAMCITY_VERSION",
	} {
		b.Setenv(k, "")
	}
	RefreshAgents()
	return home, configHome, stateHome, cwd
}

func makeBenchSkillDir(b *testing.B, dir, name string, extraFiles int, bodyBytes int) {
	b.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		b.Fatal(err)
	}
	body := strings.Repeat("Use idiomatic patterns, measure before changing code, and keep diffs small.\n", max(1, bodyBytes/76))
	skillMd := fmt.Sprintf("---\nname: %s\ndescription: Representative skill %s for benchmarking frontmatter parsing, discovery, hashing, and installation workflows.\nlicense: MIT\nmetadata:\n  author: bench\n  version: \"1.2.3\"\n---\n\n# %s\n\n%s", name, name, name, body)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skillMd), 0o644); err != nil {
		b.Fatal(err)
	}
	refContent := []byte(strings.Repeat("Reference documentation paragraph covering configuration, flags, and edge cases.\n", 40))
	for i := 0; i < extraFiles; i++ {
		p := filepath.Join(dir, "references", fmt.Sprintf("ref-%02d.md", i))
		if err := os.WriteFile(p, refContent, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	scriptContent := []byte("#!/usr/bin/env bash\nset -euo pipefail\necho ok\n")
	if err := os.WriteFile(filepath.Join(dir, "scripts", "check.sh"), scriptContent, 0o755); err != nil {
		b.Fatal(err)
	}
}

func makeBenchLocalLock(n int) LocalSkillLockFile {
	lock := LocalSkillLockFile{
		Version: LocalLockVer,
		Skills:  make(map[string]LocalSkillLockEntry, n),
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("golang-skill-%02d", i)
		lock.Skills[name] = LocalSkillLockEntry{
			Source:       "samber/cc-skills-golang",
			SourceType:   "github",
			Ref:          "main",
			Commit:       "0123456789abcdef0123456789abcdef01234567",
			SkillPath:    fmt.Sprintf("skills/%s/SKILL.md", name),
			ComputedHash: fmt.Sprintf("%064x", i+1),
		}
	}
	return lock
}

func makeBenchGlobalLock(n int) SkillLockFile {
	lock := SkillLockFile{
		Version:            GlobalLockVer,
		Skills:             make(map[string]SkillLockEntry, n),
		Dismissed:          &DismissedPrompts{FindSkillsPrompt: true},
		LastSelectedAgents: []string{"claude-code", "cursor", "antigravity", "codex"},
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("golang-skill-%02d", i)
		lock.Skills[name] = SkillLockEntry{
			Source:          "samber/cc-skills-golang",
			SourceType:      "github",
			SourceUrl:       "https://github.com/samber/cc-skills-golang.git",
			Ref:             "main",
			Commit:          "0123456789abcdef0123456789abcdef01234567",
			SkillPath:       fmt.Sprintf("skills/%s/SKILL.md", name),
			SkillFolderHash: fmt.Sprintf("%040x", i+1),
			InstalledAt:     "2026-01-01T00:00:00.000Z",
			UpdatedAt:       "2026-01-02T00:00:00.000Z",
		}
	}
	return lock
}

// --- frontmatter.go ---

func BenchmarkParseFrontmatter(b *testing.B) {
	simple := "---\nname: golang-benchmark\ndescription: Golang benchmarking, profiling, and performance measurement.\nlicense: MIT\n---\n\n" +
		strings.Repeat("# Heading\nSome markdown body text.\n", 200)
	nested := "---\nname: golang-benchmark\ndescription: \"Golang benchmarking, profiling, and performance measurement.\"\nuser-invocable: true\nlicense: MIT\nmetadata:\n  author: samber\n  version: \"1.2.3\"\n---\n\n" +
		strings.Repeat("# Heading\nSome markdown body text.\n", 200)
	b.Run("simple", func(b *testing.B) {
		for b.Loop() {
			_, _, _ = ParseFrontmatter(simple)
		}
	})
	b.Run("nested", func(b *testing.B) {
		for b.Loop() {
			_, _, _ = ParseFrontmatter(nested)
		}
	})
}

func BenchmarkParseSkillMd(b *testing.B) {
	dir := b.TempDir()
	makeBenchSkillDir(b, dir, "golang-benchmark", 0, 16384)
	mdPath := filepath.Join(dir, "SKILL.md")
	b.ResetTimer()
	for b.Loop() {
		_, _ = ParseSkillMd(mdPath, false)
	}
}

func BenchmarkSetFrontmatterName(b *testing.B) {
	raw := "---\nname: old-skill-name\ndescription: Some description line.\nlicense: MIT\n---\n\n" +
		strings.Repeat("Body text line.\n", 100)
	for b.Loop() {
		_ = SetFrontmatterName(raw, "new-skill-name")
	}
}

func BenchmarkValidateSkillMetadata(b *testing.B) {
	data := map[string]interface{}{
		"name":        "golang-benchmark",
		"description": "Golang benchmarking, profiling, and performance measurement.",
	}
	for b.Loop() {
		_, _, _ = ValidateSkillMetadata(data)
	}
}

// --- types.go sanitization & agent discovery ---

func BenchmarkSanitizeName(b *testing.B) {
	b.Run("clean", func(b *testing.B) {
		for b.Loop() {
			_ = SanitizeName("golang-benchmark")
		}
	})
	b.Run("dirty", func(b *testing.B) {
		for b.Loop() {
			_ = SanitizeName("..My Skill: Name / v2.0!..")
		}
	})
}

func BenchmarkStripTerminalEscapes(b *testing.B) {
	clean := "Golang benchmarking, profiling, and performance measurement for production CLIs."
	dirty := "\x1b[31mDanger\x1b[0m \x1b]0;title\x07 normal text\x08\x7f café"
	b.Run("clean_ascii", func(b *testing.B) {
		for b.Loop() {
			_ = StripTerminalEscapes(clean)
		}
	})
	b.Run("dirty_ansi", func(b *testing.B) {
		for b.Loop() {
			_ = StripTerminalEscapes(dirty)
		}
	})
}

func BenchmarkSanitizeMetadata(b *testing.B) {
	clean := "Golang benchmarking, profiling, and performance measurement for production CLIs."
	for b.Loop() {
		_ = SanitizeMetadata(clean)
	}
}

func BenchmarkDetectInstalledAgents(b *testing.B) {
	home, _, _, cwd := setupBenchEnv(b)
	for _, d := range []string{".claude", ".cursor", ".gemini/config", ".codex", ".windsurf"} {
		_ = os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	b.ResetTimer()
	for b.Loop() {
		_ = DetectInstalledAgents(cwd)
	}
}

// --- detect_agent.go ---

func BenchmarkDetectAgent(b *testing.B) {
	setupBenchEnv(b)
	b.Run("none", func(b *testing.B) {
		for b.Loop() {
			_ = DetectAgent()
		}
	})
	b.Run("env_hit", func(b *testing.B) {
		b.Setenv("ANTIGRAVITY_AGENT", "1")
		for b.Loop() {
			_ = DetectAgent()
		}
	})
}

func BenchmarkIsCI(b *testing.B) {
	setupBenchEnv(b)
	for b.Loop() {
		_ = IsCI()
	}
}

// --- source_parser.go ---

func BenchmarkParseSource(b *testing.B) {
	_, _, _, cwd := setupBenchEnv(b)
	cases := []struct {
		name  string
		input string
	}{
		{"shorthand", "vercel-labs/agent-skills"},
		{"shorthand_at_skill", "vercel-labs/agent-skills@vercel-optimize"},
		{"shorthand_version", "vercel-labs/agent-skills@v1.2.3"},
		{"shorthand_subpath", "samber/cc-skills-golang/skills/golang-benchmark"},
		{"github_url", "https://github.com/vercel-labs/agent-skills"},
		{"github_tree_url", "https://github.com/vercel-labs/agent-skills/tree/main/skills/react"},
		{"gitlab_tree_url", "https://gitlab.com/org/sub/repo/-/tree/main/skills/foo"},
		{"ssh_tree_url", "git@github.com:vercel-labs/agent-skills.git/tree/main/skills/foo"},
		{"fragment_ref", "vercel-labs/agent-skills#v1.2.3@react"},
		{"hosted_artifact", "https://github.com/vercel-labs/agent-skills/archive/refs/tags/v1.0.0.tar.gz"},
		{"well_known", "https://example.com/skills"},
		{"local_rel", "./skills/my-skill"},
	}
	opts := ParseSourceOptions{Cwd: cwd}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				_, _ = ParseSource(tc.input, opts)
			}
		})
	}
}

func BenchmarkGetOwnerRepo(b *testing.B) {
	ps := ParsedSource{Type: SourceTypeGitHub, URL: "https://github.com/vercel-labs/agent-skills.git"}
	for b.Loop() {
		_ = GetOwnerRepo(ps)
	}
}

// --- lock.go ---

func BenchmarkReadLocalLock(b *testing.B) {
	_, _, _, cwd := setupBenchEnv(b)
	if err := WriteLocalLock(makeBenchLocalLock(45), cwd); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		_, _ = ReadLocalLock(cwd)
	}
}

func BenchmarkWriteLocalLock(b *testing.B) {
	_, _, _, cwd := setupBenchEnv(b)
	lock := makeBenchLocalLock(45)
	b.ResetTimer()
	for b.Loop() {
		if err := WriteLocalLock(lock, cwd); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMarshalPrettyJSON_LocalLock45(b *testing.B) {
	lock := makeBenchLocalLock(45)
	for b.Loop() {
		_, _ = marshalPrettyJSON(lock, true)
	}
}

func BenchmarkReadSkillLock(b *testing.B) {
	setupBenchEnv(b)
	if err := WriteSkillLock(makeBenchGlobalLock(45)); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		_, _ = ReadSkillLock()
	}
}

func BenchmarkWriteSkillLock_RoundTrip(b *testing.B) {
	setupBenchEnv(b)
	if err := WriteSkillLock(makeBenchGlobalLock(45)); err != nil {
		b.Fatal(err)
	}
	lock, err := ReadSkillLock()
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		if err := WriteSkillLock(lock); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComputeSkillFolderHash(b *testing.B) {
	dir := b.TempDir()
	makeBenchSkillDir(b, dir, "golang-benchmark", 12, 8192)
	b.ResetTimer()
	for b.Loop() {
		_, _ = ComputeSkillFolderHash(dir)
	}
}

func BenchmarkHashSkillFiles(b *testing.B) {
	files := make([]HashedFile, 20)
	crlf := []byte(strings.Repeat("line one\r\nline two\r\nline three\r\n", 100))
	lf := []byte(strings.Repeat("line one\nline two\nline three\n", 100))
	for i := range files {
		c := lf
		if i%3 == 0 {
			c = crlf
		}
		files[i] = HashedFile{
			Path:    fmt.Sprintf("references/doc-%02d.md", 19-i),
			Content: c,
		}
	}
	for b.Loop() {
		_ = HashSkillFiles(files)
	}
}

func BenchmarkComputeSkillsShTreeHash(b *testing.B) {
	dir := b.TempDir()
	makeBenchSkillDir(b, dir, "golang-benchmark", 12, 8192)
	b.ResetTimer()
	for b.Loop() {
		_, _ = ComputeSkillsShTreeHash(dir)
	}
}

func BenchmarkComputeGitTreeHash(b *testing.B) {
	dir := b.TempDir()
	makeBenchSkillDir(b, dir, "golang-benchmark", 12, 8192)
	b.ResetTimer()
	for b.Loop() {
		_, _ = ComputeGitTreeHash(dir)
	}
}

// --- installer.go & add.go ---

func BenchmarkCopySkillDirectory(b *testing.B) {
	src := b.TempDir()
	makeBenchSkillDir(b, src, "golang-benchmark", 8, 8192)
	dstRoot := b.TempDir()
	dst := filepath.Join(dstRoot, "skill")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = os.RemoveAll(dst)
		b.StartTimer()
		if err := CopySkillDirectory(src, dst, "", false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInstallSkillToTargets_Symlink(b *testing.B) {
	for _, nAgents := range []int{10, 40, 78} {
		b.Run(fmt.Sprintf("agents=%d", nAgents), func(b *testing.B) {
			_, _, _, cwd := setupBenchEnv(b)
			src := filepath.Join(b.TempDir(), "golang-benchmark")
			makeBenchSkillDir(b, src, "golang-benchmark", 6, 8192)
			all := orderedAgentTypes(Agents)
			var targets []InstallTarget
			for _, a := range all {
				if a == AgentUniversal {
					continue
				}
				targets = append(targets, InstallTarget{Agent: a})
				if len(targets) == nAgents {
					break
				}
			}
			// Create a realistic subset of non-universal agent project dirs.
			for _, d := range []string{".claude", ".windsurf", ".roo", ".zed", ".kilocode", ".trae"} {
				_ = os.MkdirAll(filepath.Join(cwd, d), 0o755)
			}
			skill := Skill{Name: "golang-benchmark", Path: src}
			opts := InstallOptions{Cwd: cwd, Mode: InstallModeSymlink}
			b.ResetTimer()
			for b.Loop() {
				if _, err := InstallSkillToTargets(skill, targets, opts); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRunAdd_LocalRepo25SkillsAllAgents(b *testing.B) {
	setupBenchEnv(b)
	repo := filepath.Join(b.TempDir(), "repo")
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("golang-skill-%02d", i)
		makeBenchSkillDir(b, filepath.Join(repo, "skills", name), name, 4, 4096)
	}
	nonInteractive := false
	projBase := b.TempDir()
	proj := filepath.Join(projBase, "proj")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = os.RemoveAll(proj)
		for _, d := range []string{".claude", ".windsurf", ".roo", ".trae"} {
			_ = os.MkdirAll(filepath.Join(proj, d), 0o755)
		}
		b.StartTimer()
		code := RunAddWithIO([]string{repo, "--all"}, AddIO{
			Stdout:      io.Discard,
			Stderr:      io.Discard,
			Stdin:       strings.NewReader(""),
			Cwd:         proj,
			Interactive: &nonInteractive,
		})
		if code != 0 {
			b.Fatalf("RunAddWithIO exited %d", code)
		}
	}
}

// --- list.go & find.go ---

func populateInstalledSkillsDir(b *testing.B, cwd string, nSkills int) {
	b.Helper()
	canon := filepath.Join(cwd, ".agents", "skills")
	claudeDir := filepath.Join(cwd, ".claude", "skills")
	windsurfDir := filepath.Join(cwd, ".windsurf", "skills")
	rooDir := filepath.Join(cwd, ".roo", "skills")
	for _, d := range []string{canon, claudeDir, windsurfDir, rooDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			b.Fatal(err)
		}
	}
	lock := LocalSkillLockFile{Version: LocalLockVer, Skills: make(map[string]LocalSkillLockEntry, nSkills)}
	for i := 0; i < nSkills; i++ {
		name := fmt.Sprintf("golang-skill-%02d", i)
		sdir := filepath.Join(canon, name)
		makeBenchSkillDir(b, sdir, name, 3, 4096)
		// Half symlinked into claude, quarter into windsurf, third in roo
		// to mirror real partial linking across non-universal agents.
		if i%2 == 0 {
			_ = os.Symlink(filepath.Join("..", "..", ".agents", "skills", name), filepath.Join(claudeDir, name))
		}
		if i%4 == 0 {
			_ = os.Symlink(filepath.Join("..", "..", ".agents", "skills", name), filepath.Join(windsurfDir, name))
		}
		if i%3 == 0 {
			_ = os.Symlink(filepath.Join("..", "..", ".agents", "skills", name), filepath.Join(rooDir, name))
		}
		h, err := ComputeSkillFolderHash(sdir)
		if err != nil {
			b.Fatal(err)
		}
		lock.Skills[name] = LocalSkillLockEntry{
			Source:       "samber/cc-skills-golang",
			SourceType:   "github",
			ComputedHash: h,
		}
	}
	if err := WriteLocalLock(lock, cwd); err != nil {
		b.Fatal(err)
	}
}

func setupInstalledSkillsProject(b *testing.B, nSkills int) string {
	b.Helper()
	home, _, _, cwd := setupBenchEnv(b)
	for _, d := range []string{".claude", ".cursor", ".gemini/config", ".codex", ".windsurf", ".roo", ".trae", ".kilocode"} {
		_ = os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	populateInstalledSkillsDir(b, cwd, nSkills)
	return cwd
}

func BenchmarkListInstalledSkills_45(b *testing.B) {
	cwd := setupInstalledSkillsProject(b, 45)
	opts := ListOptions{Cwd: cwd}
	b.ResetTimer()
	for b.Loop() {
		res, err := ListInstalledSkills(opts)
		if err != nil || len(res) != 45 {
			b.Fatalf("got %d, err=%v", len(res), err)
		}
	}
}

func BenchmarkRunList_Project45(b *testing.B) {
	cwd := setupInstalledSkillsProject(b, 45)
	b.ResetTimer()
	for b.Loop() {
		code := runList([]string{"--json"}, cwd, io.Discard, io.Discard)
		if code != 0 {
			b.Fatalf("runList exited %d", code)
		}
	}
}

func BenchmarkFindSkills_Local45(b *testing.B) {
	cwd := setupInstalledSkillsProject(b, 45)
	opts := FindOptions{Query: "benchmark", Cwd: cwd, Local: true}
	b.ResetTimer()
	for b.Loop() {
		_, _ = FindSkills(opts)
	}
}

func BenchmarkSearchSkills_FallbackMerge(b *testing.B) {
	orig := findSearchFn
	b.Cleanup(func() { findSearchFn = orig })
	mockHits := make([]FoundSkill, 30)
	for i := range mockHits {
		mockHits[i] = FoundSkill{
			Name:     fmt.Sprintf("skill-%02d", i),
			Slug:     fmt.Sprintf("owner/repo/skill-%02d", i),
			Source:   "owner/repo",
			Scope:    "remote",
			Installs: 1000 - i*10,
		}
	}
	findSearchFn = func(query, owner string) ([]FoundSkill, error) {
		if strings.Count(query, " ") == 3 {
			return mockHits[:3], nil
		}
		return mockHits[2:], nil
	}
	b.ResetTimer()
	for b.Loop() {
		_, _ = SearchSkills("golang performance pprof benchmark", "")
	}
}

func BenchmarkParseFindOptions(b *testing.B) {
	args := []string{"golang", "benchmark", "--owner", "samber", "--json"}
	for b.Loop() {
		_, _, _ = ParseFindOptions(args)
	}
}

// --- remove.go ---

func BenchmarkRemoveInstalledSkills_25(b *testing.B) {
	home, _, _, cwd := setupBenchEnv(b)
	for _, d := range []string{".claude", ".cursor", ".gemini/config", ".codex", ".windsurf", ".roo", ".trae", ".kilocode"} {
		_ = os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	names := make([]string, 25)
	for i := range names {
		names[i] = fmt.Sprintf("golang-skill-%02d", i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = os.RemoveAll(cwd)
		populateInstalledSkillsDir(b, cwd, 25)
		b.StartTimer()
		res := RemoveInstalledSkills(names, RemoveInstalledOptions{Cwd: cwd})
		if len(res) != 25 {
			b.Fatalf("got %d results", len(res))
		}
	}
}

// --- providers.go ---

func BenchmarkDiscoverSkills_45(b *testing.B) {
	repo := filepath.Join(b.TempDir(), "repo")
	for i := 0; i < 45; i++ {
		name := fmt.Sprintf("golang-skill-%02d", i)
		makeBenchSkillDir(b, filepath.Join(repo, "skills", name), name, 2, 4096)
	}
	b.ResetTimer()
	for b.Loop() {
		got, err := DiscoverSkills(repo, "", DiscoverSkillsOptions{})
		if err != nil || len(got) != 45 {
			b.Fatalf("got %d, err=%v", len(got), err)
		}
	}
}

func BenchmarkFilterSkills_45(b *testing.B) {
	skills := make([]Skill, 45)
	for i := range skills {
		skills[i] = Skill{Name: fmt.Sprintf("golang-skill-%02d", i)}
	}
	want := []string{"golang-skill-01", "Golang Skill 15", "golang_skill_33", "golang-skill-44", "missing-one"}
	for b.Loop() {
		_ = FilterSkills(skills, want)
	}
}

func BenchmarkReadZipArchive(b *testing.B) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	payload := bytes.Repeat([]byte("Representative skill markdown content for zip extraction.\n"), 120)
	for i := 0; i < 50; i++ {
		w, err := zw.Create(fmt.Sprintf("repo-main/skills/skill-%02d/SKILL.md", i))
		if err != nil {
			b.Fatal(err)
		}
		_, _ = w.Write(payload)
	}
	_ = zw.Close()
	data := buf.Bytes()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ReadZipArchive(data, 25<<20, 1000); err != nil {
			b.Fatal(err)
		}
	}
}
