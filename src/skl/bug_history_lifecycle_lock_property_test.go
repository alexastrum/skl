package skl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"unicode/utf8"
)

// Property 14 (f53878f, c73ced6):
// decodeUTF8WHATWG never panics on any arbitrary byte slice, always emits valid
// UTF-8 (replacing invalid byte sequences with U+FFFD per WHATWG), and acts as
// identity on any already-valid UTF-8 input.
func TestProperty_BugHistory_DecodeUTF8WHATWG(t *testing.T) {
	t.Parallel()

	if err := quick.Check(func(raw []byte) bool {
		out := decodeUTF8WHATWG(raw)
		if !utf8.ValidString(out) {
			return false
		}
		if utf8.Valid(raw) && out != string(raw) {
			return false
		}
		return true
	}, &quick.Config{MaxCount: 1000, Rand: newPropRNG(2026121114)}); err != nil {
		t.Fatalf("quick.Check failed: %v", err)
	}
}

// Property 15 (#2685, 2bf0f45, f53878f):
// HashSkillFiles and ComputeSkillsShTreeHashFromFiles are permutation-invariant
// on unique NUL-free paths; HashSkillFiles normalizes CRLF to LF iff content has
// no NUL byte; jsLocaleCompare induces a strict weak ordering.
func TestProperty_BugHistory_HashingAndCollation(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121115)

	for iter := 0; iter < 100; iter++ {
		n := 2 + rng.Intn(6)
		files := make([]HashedFile, n)
		treeFiles := make([]SkillTreeFile, n)
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("dir%d/file_%d.md", rng.Intn(3), i)
			body := fmt.Sprintf("line1-%d\nline2-%d\n", iter, i)
			files[i] = HashedFile{Path: p, Content: []byte(body)}
			treeFiles[i] = SkillTreeFile{Path: p, Contents: body}
		}

		baseHash := HashSkillFiles(files)
		baseTreeHash := ComputeSkillsShTreeHashFromFiles(treeFiles)

		// Permutation invariance.
		perm := rng.Perm(n)
		shuffled := make([]HashedFile, n)
		shuffledTree := make([]SkillTreeFile, n)
		for i, pi := range perm {
			shuffled[i] = files[pi]
			shuffledTree[i] = treeFiles[pi]
		}
		if got := HashSkillFiles(shuffled); got != baseHash {
			t.Fatalf("HashSkillFiles changed under permutation: %s vs %s", got, baseHash)
		}
		if got := ComputeSkillsShTreeHashFromFiles(shuffledTree); got != baseTreeHash {
			t.Fatalf("ComputeSkillsShTreeHashFromFiles changed under permutation: %s vs %s", got, baseTreeHash)
		}

		// CRLF vs LF equivalence on text files (no NUL byte), and backslash path equivalence.
		crlfFiles := make([]HashedFile, n)
		for i, f := range files {
			crlfFiles[i] = HashedFile{
				Path:    strings.ReplaceAll(f.Path, "/", `\`),
				Content: []byte(strings.ReplaceAll(string(f.Content), "\n", "\r\n")),
			}
		}
		if got := HashSkillFiles(crlfFiles); got != baseHash {
			t.Fatalf("HashSkillFiles CRLF/backslash normalization mismatch: %s vs %s", got, baseHash)
		}

		// Binary files (containing NUL) must NOT normalize CRLF -> LF.
		binLF := []HashedFile{{Path: "bin.dat", Content: []byte("a\x00b\nc")}}
		binCRLF := []HashedFile{{Path: "bin.dat", Content: []byte("a\x00b\r\nc")}}
		if HashSkillFiles(binLF) == HashSkillFiles(binCRLF) {
			t.Fatalf("HashSkillFiles normalized CRLF inside binary NUL-containing file")
		}
	}

	// localePathCompare strict weak ordering across Unicode + ASCII strings.
	coll := newLocaleCollator()
	samples := []string{
		"a", "A", "b", "SKILL.md", "scripts/a.sh", "Scripts/a.sh",
		"assets/9.txt", "assets/10.txt", "~notes.md", "café", "cafe\u0301", "🦀", "z",
	}
	for _, a := range samples {
		if localePathCompare(coll, a, a) != 0 {
			t.Fatalf("localePathCompare(%q, %q) != 0", a, a)
		}
		for _, b := range samples {
			ab := localePathCompare(coll, a, b)
			ba := localePathCompare(coll, b, a)
			if ab != -ba {
				t.Fatalf("localePathCompare antisymmetry violated for (%q, %q): %d vs %d", a, b, ab, ba)
			}
		}
	}
	for i := 0; i < 200; i++ {
		a := samples[rng.Intn(len(samples))]
		b := samples[rng.Intn(len(samples))]
		c := samples[rng.Intn(len(samples))]
		if localePathCompare(coll, a, b) < 0 && localePathCompare(coll, b, c) < 0 && localePathCompare(coll, a, c) >= 0 {
			t.Fatalf("localePathCompare transitivity violated for %q < %q < %q", a, b, c)
		}
	}
}

// Property 16 (#2779, #2879, #2881, #2750, #2562):
//   - Corrupt/unreadable global or local lockfiles return diagnostic errors and are
//     NEVER silently overwritten by preference updates or readers.
//   - WriteSkillLock writes atomically through a symlink without replacing the symlink.
//   - WriteLocalLock sorts keys deterministically.
//   - Concurrent AddSkillToLocalLock / RemoveSkillFromLocalLock calls via withLocalLock
//     never lose updates or corrupt JSON under -race.
func TestProperty_BugHistory_LockSafetyAndConcurrency(t *testing.T) {
	home, cwd := instTestEnv(t)

	// Unreadable/corrupt global lockfile refusal (#2779).
	corruptPayloads := []string{
		"{not json",
		"null",
		"[]",
		`{"version": "3", "skills": {}}`,
		`{"version": 3, "skills": []}`,
		"<<<<<<< HEAD\n{}\n=======\n{}\n>>>>>>> branch\n",
	}
	lockPath := GetSkillLockPath()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, payload := range corruptPayloads {
		if err := os.WriteFile(lockPath, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSkillLock(); !IsDiagnostic(err, CodeInvalidGlobalLock) {
			t.Fatalf("ReadSkillLock(%q) = %v, want %s", payload, err, CodeInvalidGlobalLock)
		}
		var warnBuf strings.Builder
		oldWarn := globalLockWarnWriter
		globalLockWarnWriter = &warnBuf
		err := DismissPrompt("findSkillsPrompt")
		globalLockWarnWriter = oldWarn
		if err != nil {
			t.Fatalf("DismissPrompt on invalid global lock returned err: %v", err)
		}
		after, _ := os.ReadFile(lockPath)
		if string(after) != payload {
			t.Fatalf("DismissPrompt overwrote corrupt global lockfile! got %q, want %q", string(after), payload)
		}
	}
	_ = os.Remove(lockPath)

	// Corrupt local lockfile refusal (#2562).
	localLockPath := GetLocalLockPath(cwd)
	for _, payload := range corruptPayloads {
		if err := os.WriteFile(localLockPath, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLocalLock(cwd); !IsDiagnostic(err, CodeInvalidLocalLock) {
			t.Fatalf("ReadLocalLock(%q) = %v, want %s", payload, err, CodeInvalidLocalLock)
		}
	}
	_ = os.Remove(localLockPath)

	// WriteSkillLock through a symlink preserves the symlink (#2779, #2879).
	if runtime.GOOS != "windows" {
		realTarget := filepath.Join(home, "dotfiles-skill-lock.json")
		if err := os.WriteFile(realTarget, []byte(`{"version":3,"skills":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, lockPath); err != nil {
			t.Fatal(err)
		}
		if err := AddSkillToLock("alpha", SkillLockEntry{
			Source: "acme/skills", SourceType: "github", SourceUrl: "https://github.com/acme/skills.git", SkillFolderHash: "h1",
		}); err != nil {
			t.Fatalf("AddSkillToLock through symlink failed: %v", err)
		}
		st, err := os.Lstat(lockPath)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("WriteSkillLock replaced symlink with regular file (mode=%v, err=%v)", st.Mode(), err)
		}
		got, err := ReadSkillLock()
		if err != nil || got.Skills["alpha"].Source != "acme/skills" {
			t.Fatalf("ReadSkillLock after symlink write = %+v, err=%v", got, err)
		}
		_ = os.Remove(lockPath)
	}

	// Deterministic sorted keys (#2881).
	local := createEmptyLocalLock()
	for _, k := range []string{"zebra", "alpha", "middle", "beta"} {
		local.Skills[k] = LocalSkillLockEntry{Source: "acme/skills", SourceType: "github", ComputedHash: "h-" + k}
	}
	if err := WriteLocalLock(local, cwd); err != nil {
		t.Fatal(err)
	}
	rawLocal, err := os.ReadFile(localLockPath)
	if err != nil {
		t.Fatal(err)
	}
	iA := strings.Index(string(rawLocal), `"alpha"`)
	iB := strings.Index(string(rawLocal), `"beta"`)
	iM := strings.Index(string(rawLocal), `"middle"`)
	iZ := strings.Index(string(rawLocal), `"zebra"`)
	if !(iA < iB && iB < iM && iM < iZ) {
		t.Fatalf("local lock keys not sorted: %s", string(rawLocal))
	}

	// Concurrent AddSkillToLocalLock / RemoveSkillFromLocalLock under -race (#2750).
	_ = os.Remove(localLockPath)
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			keep := fmt.Sprintf("keep-%02d", id)
			temp := fmt.Sprintf("temp-%02d", id)
			if err := AddSkillToLocalLock(temp, LocalSkillLockEntry{
				Source: "acme/skills", SourceType: "github", ComputedHash: "tmp",
			}, cwd); err != nil {
				errs <- err
				return
			}
			if err := AddSkillToLocalLock(keep, LocalSkillLockEntry{
				Source: "acme/skills", SourceType: "github", ComputedHash: fmt.Sprintf("hash-%02d", id),
			}, cwd); err != nil {
				errs <- err
				return
			}
			if _, err := RemoveSkillFromLocalLock(temp, cwd); err != nil {
				errs <- err
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent local lock error: %v", err)
	}
	finalLock, err := ReadLocalLock(cwd)
	if err != nil {
		t.Fatalf("ReadLocalLock after concurrent writes failed: %v", err)
	}
	if len(finalLock.Skills) != workers {
		t.Fatalf("expected %d surviving skills after concurrent add/remove, got %d (%v)", workers, len(finalLock.Skills), finalLock.Skills)
	}
	for i := 0; i < workers; i++ {
		k := fmt.Sprintf("keep-%02d", i)
		if finalLock.Skills[k].ComputedHash != fmt.Sprintf("hash-%02d", i) {
			t.Fatalf("lost or corrupted concurrent update for %s: %+v", k, finalLock.Skills[k])
		}
	}
	// Verify JSON validity directly.
	var rawCheck map[string]interface{}
	data, _ := os.ReadFile(localLockPath)
	if err := json.Unmarshal(data, &rawCheck); err != nil {
		t.Fatalf("corrupt JSON after concurrent lock writes: %v", err)
	}
}

// Property 17 (#2283, #2723, #2724, #2801, #2804, #2847, #2858, #1771, #2073, #2715, 2214543):
//   - Symlinked agent skills dirs resolve relative symlinks via realpath(linkDir) and
//     removing one agent never deletes the canonical skill while another uses it.
//   - Category directories are never overwritten during install.
//   - Project remove --all never deletes unmanaged non-dot project agent dirs (e.g. OpenClaw).
//   - Global remove filters targets/remaining agents by GlobalSkillsDir != "" and keeps project skills.
//   - lcRemoveSkillDir refuses every unsafe single-element escape attempt.
func TestProperty_BugHistory_InstallerAndRemoverInvariants(t *testing.T) {
	// 1. lcRemoveSkillDir refuses unsafe names (#2214543).
	base := t.TempDir()
	sentinel := filepath.Join(base, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	unsafeElems := []string{"", ".", "..", "a/b", `a\b`, "../x"}
	if runtime.GOOS == "windows" {
		unsafeElems = append(unsafeElems, "C:", "C:/foo")
	}
	for _, unsafe := range unsafeElems {
		if err := lcRemoveSkillDir(base, unsafe); err == nil {
			t.Fatalf("lcRemoveSkillDir(%q, %q) succeeded, want error", base, unsafe)
		}
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("lcRemoveSkillDir touched base dir: %v", err)
	}

	// 2. Category directory conflict guard (#2723, #2724).
	{
		_, cwd := instTestEnv(t)
		src := instWriteSkill(t, filepath.Join(t.TempDir(), "src-skill"), "tools")
		// Create a category dir at .claude/skills/tools/sub/SKILL.md (no tools/SKILL.md).
		catSub := filepath.Join(cwd, ".claude", "skills", "tools", "sub")
		instWriteSkill(t, catSub, "sub")
		res := InstallSkillForAgent(Skill{Name: "tools", Path: src}, "claude-code", InstallOptions{
			Cwd: cwd, Mode: InstallModeSymlink, CreateMissingAgentRoot: true,
		})
		if res.Success {
			t.Fatalf("InstallSkillForAgent overwrote category dir: %+v", res)
		}
		if _, err := os.Stat(filepath.Join(catSub, "SKILL.md")); err != nil {
			t.Fatalf("category subdir skill was deleted: %v", err)
		}
	}

	// 3. Symlinked agent dir (#2283) + reference-counted remove without deleting canonical (#2804, #2858).
	if runtime.GOOS != "windows" {
		home, cwd := instTestEnv(t)
		dotClaude := filepath.Join(home, "dotfiles", "claude-skills")
		if err := os.MkdirAll(dotClaude, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cwd, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dotClaude, filepath.Join(cwd, ".claude", "skills")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".codeium", "windsurf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cwd, ".windsurf"), 0o755); err != nil {
			t.Fatal(err)
		}
		src := instWriteSkill(t, filepath.Join(t.TempDir(), "my-skill"), "my-skill")
		skill := Skill{Name: "my-skill", Path: src}

		r1 := InstallSkillForAgent(skill, "claude-code", InstallOptions{Cwd: cwd, Mode: InstallModeSymlink})
		r2 := InstallSkillForAgent(skill, "cursor", InstallOptions{Cwd: cwd, Mode: InstallModeSymlink})
		if !r1.Success || !r2.Success {
			t.Fatalf("install through symlinked agent dir failed: r1=%+v r2=%+v", r1, r2)
		}
		// Both agent paths must read SKILL.md!
		if _, err := os.ReadFile(filepath.Join(r1.Path, "SKILL.md")); err != nil {
			t.Fatalf("symlinked agent dir skill broken (%s): %v", r1.Path, err)
		}
		// Symlink .windsurf/skills -> canonical .agents/skills (#2804/#2858): removing windsurf must NOT delete canonical!
		canonSkillsBase := GetCanonicalSkillsDir(false, cwd)
		if err := os.Symlink(canonSkillsBase, filepath.Join(cwd, ".windsurf", "skills")); err != nil {
			t.Fatal(err)
		}
		rem := RemoveInstalledSkills([]string{"my-skill"}, RemoveInstalledOptions{
			Cwd: cwd, TargetAgents: []AgentType{"claude-code", "windsurf"}, SkipLockfile: true,
		})
		if len(rem) != 1 || !rem[0].Success {
			t.Fatalf("RemoveInstalledSkills failed: %+v", rem)
		}
		if _, err := os.Stat(filepath.Join(GetCanonicalPath("my-skill", false, cwd), "SKILL.md")); err != nil {
			t.Fatalf("canonical skill deleted while cursor still installed: %v", err)
		}
	}

	// 4. Unmanaged collision-prone non-dot project dir protection (#1771, #2073, #2715).
	{
		_, cwd := instTestEnv(t)
		// OpenClaw uses project dir "skills/<name>" (non-dot dir).
		unmanaged := filepath.Join(cwd, "skills", "custom-user-skill")
		instWriteSkill(t, unmanaged, "custom-user-skill")
		// Also create .openclaw or remove explicitly targeting openclaw without lock entry.
		_ = RemoveInstalledSkills([]string{"custom-user-skill"}, RemoveInstalledOptions{
			Cwd: cwd, TargetAgents: []AgentType{"openclaw"}, SkipLockfile: true,
		})
		if _, err := os.Stat(filepath.Join(unmanaged, "SKILL.md")); err != nil {
			t.Fatalf("unmanaged collision-prone project dir was deleted: %v", err)
		}
	}

	// 5. Global remove preserves project skills (#2801) and filters out non-global agents.
	{
		home, cwd := instTestEnv(t)
		_ = home
		projDir := filepath.Join(cwd, ".agents", "skills", "shared-name")
		instWriteSkill(t, projDir, "shared-name")
		if err := os.MkdirAll(filepath.Join(cwd, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		src := instWriteSkill(t, filepath.Join(t.TempDir(), "gsrc"), "shared-name")
		if r := InstallSkillForAgent(Skill{Name: "shared-name", Path: src}, "claude-code", InstallOptions{
			Global: true, Cwd: cwd, Mode: InstallModeSymlink,
		}); !r.Success {
			t.Fatalf("global install failed: %+v", r)
		}
		rem := RemoveInstalledSkills([]string{"shared-name"}, RemoveInstalledOptions{
			Global: true, Cwd: cwd, TargetAgents: []AgentType{"claude-code"}, SkipLockfile: true,
		})
		if len(rem) != 1 || !rem[0].Success {
			t.Fatalf("global remove failed: %+v", rem)
		}
		if _, err := os.Stat(filepath.Join(projDir, "SKILL.md")); err != nil {
			t.Fatalf("global remove deleted project-scoped skill: %v", err)
		}
	}
}

// Property 18 (#2731, #2789, 2214543, providers.go):
//   - FilterSkills preserves source order, deduplicates across aliases/slugs, and matches MissingRequestedSkill.
//   - SearchSkills falls back to N-1 subqueries for 2..6 unique terms when <10 exact matches, deduplicates
//     by slug/name, and never exceeds maxMergedResults (25).
//   - matchesGlob handles *, **, and ? safely without panics.
func TestProperty_BugHistory_FilterSearchAndGlob(t *testing.T) {
	rng := newPropRNG(2026121118)

	// FilterSkills order, dedupe, and slug matching (#2508).
	skills := []Skill{
		{Name: "Web Design"},
		{Name: "pr-review"},
		{Name: "Code Audit"},
		{Name: "alpha_beta"},
	}
	for i := 0; i < 40; i++ {
		queries := []string{"web-design", "WEB DESIGN", "pr_review", "alpha-beta"}
		q := []string{queries[rng.Intn(len(queries))], queries[rng.Intn(len(queries))]}
		got := FilterSkills(skills, q)
		seen := map[string]bool{}
		for _, g := range got {
			if seen[g.Name] {
				t.Fatalf("FilterSkills(%v) returned duplicate %q", q, g.Name)
			}
			seen[g.Name] = true
		}
		if MissingRequestedSkill(skills, q) {
			t.Fatalf("MissingRequestedSkill(%v) = true for matching queries", q)
		}
		if !MissingRequestedSkill(skills, append(q, "definitely-missing-skill")) {
			t.Fatalf("MissingRequestedSkill failed to report missing skill")
		}
	}

	// SearchSkills multi-term partial fallback (#2731).
	origSearchFn := findSearchFn
	t.Cleanup(func() { findSearchFn = origSearchFn })

	for nTerms := 1; nTerms <= 7; nTerms++ {
		terms := make([]string, nTerms)
		for i := 0; i < nTerms; i++ {
			terms[i] = fmt.Sprintf("t%d", i)
		}
		query := strings.Join(terms, " ")
		var mu sync.Mutex
		var calls []string
		findSearchFn = func(q, owner string) ([]FoundSkill, error) {
			mu.Lock()
			calls = append(calls, q)
			mu.Unlock()
			if q == query {
				return []FoundSkill{{Name: "Exact", Slug: "exact/1", Installs: 100}}, nil
			}
			return []FoundSkill{
				{Name: "Exact", Slug: "exact/1", Installs: 100}, // duplicate of exact must not appear twice
				{Name: "Sub-" + q, Slug: "sub/" + q, Installs: 50},
			}, nil
		}
		res, err := SearchSkills(query, "")
		if err != nil {
			t.Fatalf("SearchSkills(%q) err: %v", query, err)
		}
		if res.ExactCount != 1 {
			t.Fatalf("ExactCount = %d, want 1", res.ExactCount)
		}
		seen := map[string]bool{}
		for _, s := range res.Skills {
			if seen[s.Slug] {
				t.Fatalf("duplicate slug %q in SearchSkills(%q)", s.Slug, query)
			}
			seen[s.Slug] = true
		}
		if len(res.Skills) > maxMergedResults {
			t.Fatalf("SearchSkills returned %d > %d results", len(res.Skills), maxMergedResults)
		}
		if nTerms >= 2 && nTerms <= maxFallbackTerms && len(res.Skills) <= 1 {
			t.Fatalf("SearchSkills(%q) did not run N-1 fallback subqueries", query)
		}
		if (nTerms < 2 || nTerms > maxFallbackTerms) && len(calls) != 1 {
			t.Fatalf("SearchSkills(%q) ran %d queries, want 1", query, len(calls))
		}
	}

	// matchesGlob safety & consistency (#2891, sync).
	globs := []string{"*", "**", "skills/*", "a/**/b", "pkg-?", "exact.name"}
	targets := []string{"skills/foo", "a/b", "a/x/y/b", "pkg-1", "pkg-12", "exact.name", "exactXname"}
	for _, g := range globs {
		for _, tgt := range targets {
			_ = matchesGlob(tgt, g)
		}
	}
	if !matchesGlob("a/x/y/b", "a/**/b") || !matchesGlob("a/b", "a/**/b") || matchesGlob("exactXname", "exact.name") {
		t.Fatalf("matchesGlob regression on ** or literal dot")
	}
	// Verify DeepEqual sanity helper import used cleanly.
	_ = reflect.DeepEqual(1, 1)
}

// Property 19 (2214543 / #2750 / #2789 / #2776):
//   - InstallFromSource with FrozenLock refuses drifted well-known and local skills
//     BEFORE writing anything to disk.
//   - PruneStaleSkills preserves explicit `skl add` skills and foreign destinations.
func TestProperty_BugHistory_SyncFrozenAndPruneSafety(t *testing.T) {
	_, cwd := instTestEnv(t)

	// 1. FrozenLock rejects well-known drift before touching disk (2214543).
	wkSrc := instWriteSkill(t, filepath.Join(t.TempDir(), "wk-skill"), "wk-skill")
	if err := os.WriteFile(filepath.Join(wkSrc, "extra.txt"), []byte("updated-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	frozen := LocalSkillLockFile{
		Version: LocalLockVer,
		Skills: map[string]LocalSkillLockEntry{
			"wk-skill": {
				Source:       "https://example.com/.well-known/skills/index.json",
				SourceType:   SourceTypeWellKnown,
				ComputedHash: strings.Repeat("0", 64), // drifted
			},
		},
	}
	fetched := &FetchedSource{
		SourceType: SourceTypeWellKnown,
		SourceURL:  "https://example.com/.well-known/skills/index.json",
		RootDir:    filepath.Dir(wkSrc),
		Skills: []FetchedSkill{
			{Skill: Skill{Name: "wk-skill", Description: "d", Path: wkSrc}, InstallName: "wk-skill"},
		},
	}
	res := InstallFromSource(fetched, InstallFromSourceOptions{
		Agents:     []AgentType{"claude-code"},
		FrozenLock: &frozen,
		Cwd:        cwd,
	})
	if res.Error == "" || !strings.Contains(res.Error, "--frozen-lockfile") {
		t.Fatalf("InstallFromSource(FrozenLock) did not reject drift: %+v", res)
	}
	if _, err := os.Stat(GetCanonicalPath("wk-skill", false, cwd)); !os.IsNotExist(err) {
		t.Fatalf("InstallFromSource(FrozenLock) wrote files to disk before failing!")
	}

	// 2. PruneStaleSkills never removes skills installed via `skl add` (no Via) or unknown foreign dirs (#2789).
	addSkillDir := instWriteSkill(t, GetCanonicalPath("user-added", false, cwd), "user-added")
	syncLock := createEmptyLocalLock()
	syncLock.Skills["user-added"] = LocalSkillLockEntry{
		Source:       "acme/skills",
		SourceType:   "github",
		ComputedHash: "h-user",
	}
	if err := WriteLocalLock(syncLock, cwd); err != nil {
		t.Fatal(err)
	}
	stale, err := PruneStaleSkills(cwd, map[string]bool{}, nil, &syncLock, false)
	if err != nil {
		t.Fatalf("PruneStaleSkills failed: %v", err)
	}
	if len(stale) != 0 {
		t.Fatalf("PruneStaleSkills flagged user-added skill as stale: %v", stale)
	}
	if _, err := os.Stat(filepath.Join(addSkillDir, "SKILL.md")); err != nil {
		t.Fatalf("PruneStaleSkills deleted user-added skill: %v", err)
	}
}

// Property 20 (#2705, #2682, #2923, #2722):
//   - addEnsureUniversal never injects global-excluded antigravity into target lists.
//   - isLockableDownloadURL rejects query strings and userinfo; addRedactURL strips credentials/query.
//   - ApplyRename fails with CodeRenameMultipleSkills unless len(skills)==1; RenameSkill back to
//     source name clears RenamedFrom.
func TestProperty_BugHistory_AddRenameAndURLSafety(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121121)

	// 1. addEnsureUniversal never injects antigravity globally (#2705).
	withUniv := addEnsureUniversal([]AgentType{"claude-code"})
	for _, a := range withUniv {
		if a == AgentAntigravity || a == AgentAntigravityCLI {
			t.Fatalf("addEnsureUniversal injected %s into %v", a, withUniv)
		}
	}

	// 2. Download URL lockability & credential redaction (#2682, #2923).
	for i := 0; i < 40; i++ {
		tok := fmt.Sprintf("tok%d", rng.Intn(10000))
		credURL := fmt.Sprintf("https://user:%s@example.com/skills/a.zip?token=%s", tok, tok)
		if isLockableDownloadURL(credURL) {
			t.Fatalf("isLockableDownloadURL accepted credential/query URL %q", credURL)
		}
		redacted := addRedactURL(credURL)
		if strings.Contains(redacted, tok) || strings.Contains(redacted, "?") || strings.Contains(redacted, "@") {
			t.Fatalf("addRedactURL(%q) leaked credentials/query: %q", credURL, redacted)
		}
		cleanURL := fmt.Sprintf("https://example.com/skills/%d/archive.zip", i)
		if !isLockableDownloadURL(cleanURL) {
			t.Fatalf("isLockableDownloadURL rejected clean URL %q", cleanURL)
		}
	}

	// 3. ApplyRename & RenameSkill round-trip (#2722).
	s1 := FetchedSkill{Skill: Skill{Name: "orig-a", Path: "/tmp/a"}}
	s2 := FetchedSkill{Skill: Skill{Name: "orig-b", Path: "/tmp/b"}}
	if _, err := ApplyRename(nil, "new-name"); !IsDiagnostic(err, CodeRenameMultipleSkills) {
		t.Fatalf("ApplyRename(0 skills) = %v, want %s", err, CodeRenameMultipleSkills)
	}
	if _, err := ApplyRename([]FetchedSkill{s1, s2}, "new-name"); !IsDiagnostic(err, CodeRenameMultipleSkills) {
		t.Fatalf("ApplyRename(2 skills) = %v, want %s", err, CodeRenameMultipleSkills)
	}
	renamed, err := ApplyRename([]FetchedSkill{s1}, "custom-name")
	if err != nil || len(renamed) != 1 || renamed[0].Name != "custom-name" || renamed[0].RenamedFrom != "orig-a" {
		t.Fatalf("ApplyRename(1 skill) = %+v, err=%v", renamed, err)
	}
	back := RenameSkill(renamed[0].Skill, "orig-a")
	if back.Name != "orig-a" || back.RenamedFrom != "" {
		t.Fatalf("RenameSkill back to source did not clear RenamedFrom: %+v", back)
	}
}
