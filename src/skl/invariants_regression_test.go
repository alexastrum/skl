package skl

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ===========================================================================
// Minimal, deterministic counterexample tests for implicit invariant violations
// discovered across source_parser.go, installer.go, lock.go, frontmatter.go,
// and cli_args.go.
// ===========================================================================

// INV-SP-07: RunNtnAPI must not data-race when stdout and stderr emit concurrently.
func TestCounterexample_RunNtnAPI_ConcurrentStdoutStderrRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script helper")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "ntn")
	script := "#!/bin/sh\n" +
		"(i=0; while [ $i -lt 40 ]; do printf 'stdout-chunk-0123456789\\n'; i=$((i+1)); done) &\n" +
		"(i=0; while [ $i -lt 40 ]; do printf 'stderr-chunk-0123456789\\n' >&2; i=$((i+1)); done) &\n" +
		"wait\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := fpNtnBinary
	fpNtnBinary = bin
	t.Cleanup(func() { fpNtnBinary = orig })

	for i := 0; i < 3; i++ {
		if _, err := RunNtnAPI([]string{"api", "/v1/ai/plugins"}); err != nil {
			t.Fatalf("RunNtnAPI iteration %d failed: %v", i, err)
		}
	}
}

// INV-SP-08: GitEnv must never panic on malformed extra entries lacking '='.
func TestCounterexample_GitEnv_MissingEqualsPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("GitEnv panicked on entry without '=': %v", r)
		}
	}()
	env := GitEnv("NO_EQUALS", "=emptykey", "CUSTOM_OK=1")
	found := false
	for _, kv := range env {
		if kv == "CUSTOM_OK=1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected CUSTOM_OK=1 in GitEnv output")
	}
}

// INV-SP-03a: GetGitHubHost must reject option-like hostnames and bare IPv6 forms
// whose stripped hostname produces an invalid URL.
func TestCounterexample_GetGitHubHost_OptionAndIPv6(t *testing.T) {
	for _, bad := range []string{"-flag", "--evil", "[::1]", "ghe.example.com:"} {
		t.Setenv("GH_HOST", bad)
		if got := GetGitHubHost(); got != "github.com" {
			t.Errorf("GetGitHubHost() with GH_HOST=%q = %q, want %q", bad, got, "github.com")
		}
	}
}

// INV-SP-03b: fpTryGhClone must never pass a leading-dash repo slug or host as a
// positional argument to `gh` where it can be interpreted as a CLI option.
func TestCounterexample_TryGhClone_LeadingDashOwnerFlagInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script helper")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh.log")
	ghBin := filepath.Join(dir, "gh")
	gitBin := filepath.Join(dir, "git")
	ghScript := fmt.Sprintf("#!/bin/sh\necho \"gh $*\" >> %q\nif [ \"$1\" = \"auth\" ]; then echo 'Git operations protocol: https'; exit 0; fi\nexit 1\n", logFile)
	gitScript := "#!/bin/sh\necho 'Authentication failed' >&2\nexit 128\n"
	if err := os.WriteFile(ghBin, []byte(ghScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitBin, []byte(gitScript), 0o755); err != nil {
		t.Fatal(err)
	}
	origGit, origGh := fpGitBinary, fpGhBinary
	fpGitBinary, fpGhBinary = gitBin, ghBin
	t.Cleanup(func() { fpGitBinary, fpGhBinary = origGit, origGh })

	_, _ = CloneRepo("https://github.com/-evil/repo.git", "")
	raw, _ := os.ReadFile(logFile)
	if strings.Contains(string(raw), "repo clone -evil/repo") {
		t.Fatalf("gh invoked with leading-dash slug without option protection:\n%s", string(raw))
	}
}

// INV-SP-04a: GitHub /tree/ URLs with a .git repo suffix must not double-append .git.
func TestCounterexample_ParseSource_GitHubTreeDoubleGitSuffix(t *testing.T) {
	t.Setenv("GH_HOST", "")
	got, err := ParseSource("https://github.com/owner/repo.git/tree/main/skills/a")
	if err != nil {
		t.Fatal(err)
	}
	wantURL := "https://github.com/owner/repo.git"
	if got.URL != wantURL || got.Ref != "main" || got.Subpath != "skills/a" {
		t.Fatalf("got %+v, want URL=%q Ref=main Subpath=skills/a", got, wantURL)
	}
}

// INV-SP-04b: #ref@skill fragment SkillFilter must be preserved across all git-like URLs.
func TestCounterexample_ParseSource_FragmentSkillFilterDroppedOnURLs(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.example.com")
	cases := []string{
		"https://github.com/owner/repo#main@review",
		"https://github.com/owner/repo/tree/main#ignored@review",
		"https://gitlab.com/owner/repo#main@review",
		"gitlab:owner/repo#main@review",
		"https://gitlab.com/owner/repo/-/tree/main#ignored@review",
		"https://gitlab.com/owner/repo/-/tree/main/sub#ignored@review",
		"https://ghe.example.com/owner/repo#main@review",
		"git@github.com:owner/repo/tree/main#ignored@review",
		"git@github.com:owner/repo.git#main@review",
		"https://git.example.com/owner/repo.git#main@review",
	}
	for _, in := range cases {
		got, err := ParseSource(in)
		if err != nil {
			t.Errorf("ParseSource(%q) err = %v", in, err)
			continue
		}
		if got.SkillFilter != "review" {
			t.Errorf("ParseSource(%q).SkillFilter = %q, want %q", in, got.SkillFilter, "review")
		}
	}
}

// INV-SP-04c: GitHub URLs with explicit port must still parse #ref fragments.
func TestCounterexample_ParseSource_GitHubPortDropsFragment(t *testing.T) {
	t.Setenv("GH_HOST", "")
	got, err := ParseSource("https://github.com:443/owner/repo#v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != "v1.2.3" {
		t.Fatalf("ParseSource with :443 dropped fragment ref: %+v", got)
	}
}

// INV-SP-09: FilterNotionPacks must match exact IDs containing underscores and
// must not let punctuation-only selectors wildcard-match non-ASCII pack names.
func TestCounterexample_FilterNotionPacks_UnderscoreIDAndEmptySelector(t *testing.T) {
	packs := []NotionPack{
		{ID: "pack_123", Name: "Alpha Pack", VersionID: "v1"},
		{ID: "pack_jp", Name: "日本語", VersionID: "v1"},
	}
	if got := FilterNotionPacks(packs, []string{"pack_123"}); len(got) != 1 || got[0].ID != "pack_123" {
		t.Errorf("exact ID with underscore failed to match: got %+v", got)
	}
	if got := FilterNotionPacks(packs, []string{"---"}); len(got) != 0 {
		t.Errorf("punctuation-only selector '---' falsely matched %+v", got)
	}
}

// INV-INST-03: InstallSkillForAgent must NEVER delete the user's source directory
// when the destination's parent directory is a symlink aliasing the source's parent.
func TestCounterexample_InstallSkillForAgent_SymlinkAliasedSourceDeleted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks required")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	realSkills := filepath.Join(root, "dotfiles-skills")
	srcSkill := filepath.Join(realSkills, "my-skill")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	RefreshAgents()

	const wantContent = "---\nname: my-skill\ndescription: precious source\n---\nkeep me\n"
	srcFile := filepath.Join(srcSkill, "SKILL.md")
	if err := os.WriteFile(srcFile, []byte(wantContent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink project/.agents/skills -> realSkills (common dotfiles setup).
	if err := os.Symlink(realSkills, filepath.Join(project, ".agents", "skills")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Symlink mode targeting claude-code (canonicalDir resolves to srcSkill via .agents/skills symlink).
	res := InstallSkillForAgent(Skill{Name: "my-skill", Path: srcSkill}, "claude-code", InstallOptions{
		Cwd:  project,
		Mode: InstallModeSymlink,
	})
	if !res.Success {
		t.Fatalf("unexpected failure: %+v", res)
	}
	got, err := os.ReadFile(srcFile)
	if err != nil || string(got) != wantContent {
		t.Fatalf("SOURCE SKILL WIPED via symlinked .agents/skills! err=%v got=%q", err, string(got))
	}

	// Copy mode when .claude/skills itself aliases realSkills.
	_ = os.RemoveAll(filepath.Join(project, ".claude", "skills"))
	if err := os.Symlink(realSkills, filepath.Join(project, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	_ = InstallSkillForAgent(Skill{Name: "my-skill", Path: srcSkill}, "claude-code", InstallOptions{
		Cwd:  project,
		Mode: InstallModeCopy,
	})
	got, err = os.ReadFile(srcFile)
	if err != nil || string(got) != wantContent {
		t.Fatalf("SOURCE SKILL WIPED in copy mode via symlinked .claude/skills! err=%v got=%q", err, string(got))
	}
}

// INV-INST-04: IsSkillInstalled must return true immediately after a successful
// InstallSkillForAgent for global canonical-reading agents (e.g. cursor) and
// when canonicalDir.project is customized via skl config.
func TestCounterexample_IsSkillInstalled_GlobalCanonicalAndCustomDir(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	src := filepath.Join(root, "src")
	_ = os.MkdirAll(home, 0o755)
	_ = os.MkdirAll(project, 0o755)
	_ = os.MkdirAll(src, 0o755)
	_ = os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: alpha\ndescription: d\n---\n"), 0o644)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	RefreshAgents()

	// cursor has GlobalReadsCanonical=true, GlobalSkillsDir=~/.cursor/skills.
	res := InstallSkillForAgent(Skill{Name: "alpha", Path: src}, "cursor", InstallOptions{
		Global: true,
		Cwd:    project,
		Mode:   InstallModeSymlink,
	})
	if !res.Success {
		t.Fatalf("global cursor install failed: %+v", res)
	}
	if !IsSkillInstalled("alpha", "cursor", true, project, "") {
		t.Errorf("IsSkillInstalled(alpha, cursor, global=true) = false right after successful install to %s", res.Path)
	}

	// Custom canonicalDir.project for universal agent codex.
	if err := SetConfigKey("canonicalDir.project", "custom-skills"); err != nil {
		t.Fatal(err)
	}
	res2 := InstallSkillForAgent(Skill{Name: "alpha", Path: src}, "codex", InstallOptions{
		Global: false,
		Cwd:    project,
		Mode:   InstallModeSymlink,
	})
	if !res2.Success {
		t.Fatalf("custom canonicalDir install failed: %+v", res2)
	}
	if !IsSkillInstalled("alpha", "codex", false, project, "") {
		t.Errorf("IsSkillInstalled(alpha, codex, global=false) = false with custom canonicalDir.project (installed at %s)", res2.Path)
	}
}

// INV-INST-05: ComputeSkillFolderHash(src) must equal ComputeSkillFolderHash(dest)
// immediately after CopySkillDirectory(src, dest), even with a directory named
// metadata.json/ or an internal directory symlink whose name starts with '_'.
func TestCounterexample_CopyVsHash_MetadataDirAndUnderscoreDirSymlink(t *testing.T) {
	t.Run("directory named metadata.json", func(t *testing.T) {
		root := t.TempDir()
		src := filepath.Join(root, "src")
		dest := filepath.Join(root, "dest")
		_ = os.MkdirAll(filepath.Join(src, "metadata.json"), 0o755)
		_ = os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: a\ndescription: d\n---\n"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "metadata.json", "note.txt"), []byte("keep"), 0o644)

		hSrc, err := ComputeSkillFolderHash(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := CopySkillDirectory(src, dest, "", false); err != nil {
			t.Fatal(err)
		}
		hDest, err := ComputeSkillFolderHash(dest)
		if err != nil {
			t.Fatal(err)
		}
		if hSrc != hDest {
			t.Fatalf("hash drift after clean copy with metadata.json/ dir: src=%s dest=%s", hSrc, hDest)
		}
	})

	t.Run("symlink named _sub pointing to internal directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX symlinks required")
		}
		root := t.TempDir()
		src := filepath.Join(root, "src")
		dest := filepath.Join(root, "dest")
		_ = os.MkdirAll(filepath.Join(src, "real"), 0o755)
		_ = os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: a\ndescription: d\n---\n"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "real", "item.txt"), []byte("hello"), 0o644)
		if err := os.Symlink("real", filepath.Join(src, "_sub")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		hSrc, err := ComputeSkillFolderHash(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := CopySkillDirectory(src, dest, "", false); err != nil {
			t.Fatal(err)
		}
		hDest, err := ComputeSkillFolderHash(dest)
		if err != nil {
			t.Fatal(err)
		}
		if hSrc != hDest {
			t.Fatalf("hash drift after clean copy with _sub dir symlink: src=%s dest=%s", hSrc, hDest)
		}
	})
}

// INV-INST-06: CopySkillDirectory for eve must not write through a pre-existing
// symlink at dest/SKILL.md, and both CollectSkillFolderFiles and CopySkillDirectory
// must skip symlinks pointing to non-regular files (e.g. FIFOs) without blocking.
func TestCounterexample_CopyAndHash_EveSymlinkDestAndFIFOSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks and mkfifo required")
	}
	t.Run("eve SKILL.md does not write through dest symlink", func(t *testing.T) {
		root := t.TempDir()
		src := filepath.Join(root, "src")
		dest := filepath.Join(root, "dest")
		victim := filepath.Join(root, "outside.txt")
		_ = os.MkdirAll(src, 0o755)
		_ = os.MkdirAll(dest, 0o755)
		_ = os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: a\ndescription: d\n---\nnew\n"), 0o644)
		_ = os.WriteFile(victim, []byte("untouched"), 0o644)
		if err := os.Symlink(victim, filepath.Join(dest, "SKILL.md")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := CopySkillDirectory(src, dest, "eve", false); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(victim)
		if string(got) != "untouched" {
			t.Fatalf("eve copy wrote through dest symlink! victim=%q", string(got))
		}
	})

	t.Run("symlink to FIFO skipped without hanging", func(t *testing.T) {
		if _, err := exec.LookPath("mkfifo"); err != nil {
			t.Skip("mkfifo unavailable")
		}
		root := t.TempDir()
		src := filepath.Join(root, "src")
		dest := filepath.Join(root, "dest")
		_ = os.MkdirAll(src, 0o755)
		_ = os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: a\ndescription: d\n---\n"), 0o644)
		fifo := filepath.Join(src, "pipe")
		if err := exec.Command("mkfifo", fifo).Run(); err != nil {
			t.Skipf("mkfifo failed: %v", err)
		}
		if err := os.Symlink("pipe", filepath.Join(src, "pipe-link")); err != nil {
			t.Fatal(err)
		}
		unblock := func() {
			if f, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
			}
		}

		doneHash := make(chan error, 1)
		go func() {
			_, err := CollectSkillFolderFiles(src)
			doneHash <- err
		}()
		select {
		case err := <-doneHash:
			if err != nil {
				t.Fatalf("CollectSkillFolderFiles err = %v", err)
			}
		case <-time.After(300 * time.Millisecond):
			go unblock()
			<-doneHash
			t.Fatal("CollectSkillFolderFiles hung reading symlink to FIFO")
		}

		doneCopy := make(chan error, 1)
		go func() {
			doneCopy <- CopySkillDirectory(src, dest, "", false)
		}()
		select {
		case err := <-doneCopy:
			if err != nil {
				t.Fatalf("CopySkillDirectory err = %v", err)
			}
		case <-time.After(300 * time.Millisecond):
			go unblock()
			<-doneCopy
			t.Fatal("CopySkillDirectory hung reading FIFO / symlink to FIFO")
		}
	})
}

// INV-LOCK-05: IsExcludedPath must treat backslashes as separators on all OSes,
// consistent with HashSkillFiles and isExcludedInstallPath.
func TestCounterexample_IsExcludedPath_BackslashOnPOSIX(t *testing.T) {
	for _, p := range []string{`.git\config`, `sub\metadata.json`, `sub\_private.md`, `__pycache__\a.pyc`} {
		if !IsExcludedPath(p) {
			t.Errorf("IsExcludedPath(%q) = false, want true", p)
		}
	}
}

// INV-LOCK-03: Lock readers must ignore case-shadowed uppercase keys ("VERSION"),
// report "version": null as non-numeric, and honor configured canonicalDir.project.
func TestCounterexample_LocalAndGlobalLock_ShadowCaseKeysAndCanonicalDir(t *testing.T) {
	t.Run("local lock VERSION shadow key does not trigger v1 migration", func(t *testing.T) {
		cwd := t.TempDir()
		raw := `{"version":2,"skills":{"alpha":{"source":"o/r","sourceType":"github","computedHash":"deadbeef"}},"VERSION":1}`
		if err := os.WriteFile(filepath.Join(cwd, LocalLockFile), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		lock, err := ReadLocalLock(cwd)
		if err != nil {
			t.Fatal(err)
		}
		if lock.Skills["alpha"].ComputedHash != "deadbeef" {
			t.Fatalf("VERSION shadow key wiped computedHash: got %q, want %q", lock.Skills["alpha"].ComputedHash, "deadbeef")
		}
	})

	t.Run("local lock null version reports numeric version error", func(t *testing.T) {
		cwd := t.TempDir()
		if err := os.WriteFile(filepath.Join(cwd, LocalLockFile), []byte(`{"version":null,"skills":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := ReadLocalLock(cwd)
		if err == nil || !strings.Contains(err.Error(), `expected numeric "version"`) {
			t.Fatalf("ReadLocalLock(version:null) err = %v, want expected numeric \"version\"", err)
		}
	})

	t.Run("global lock VERSION shadow key does not corrupt version", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
		lp := GetSkillLockPath()
		_ = os.MkdirAll(filepath.Dir(lp), 0o755)
		if err := os.WriteFile(lp, []byte(`{"version":3,"skills":{},"VERSION":99}`), 0o644); err != nil {
			t.Fatal(err)
		}
		lock, err := ReadSkillLock()
		if err != nil {
			t.Fatal(err)
		}
		if lock.Version != 3 {
			t.Fatalf("global lock.Version = %d, want 3 (VERSION shadowed version)", lock.Version)
		}
	})

	t.Run("v1 migration and GetLockedSkillState honor canonicalDir.project", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		cwd := filepath.Join(root, "proj")
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		if err := SetConfigKey("canonicalDir.project", "custom-skills"); err != nil {
			t.Fatal(err)
		}
		skillDir := filepath.Join(cwd, "custom-skills", "alpha")
		_ = os.MkdirAll(skillDir, 0o755)
		_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\ndescription: d\n---\n"), 0o644)
		v1Hash, _ := ComputeLegacySkillFolderHash(skillDir)
		v2Hash, _ := ComputeSkillFolderHash(skillDir)
		raw := fmt.Sprintf(`{"version":1,"skills":{"alpha":{"source":"o/r","sourceType":"github","computedHash":%q}}}`, v1Hash)
		_ = os.WriteFile(filepath.Join(cwd, LocalLockFile), []byte(raw), 0o644)

		lock, err := ReadLocalLock(cwd)
		if err != nil {
			t.Fatal(err)
		}
		if lock.Skills["alpha"].ComputedHash != v2Hash {
			t.Fatalf("v1 migration ignored canonicalDir.project: got %q, want %q", lock.Skills["alpha"].ComputedHash, v2Hash)
		}
		if st := GetLockedSkillState("alpha", lock.Skills["alpha"], cwd, ""); st != "tracked" {
			t.Fatalf("GetLockedSkillState ignored canonicalDir.project: got %q, want tracked", st)
		}
	})
}

// INV-LOCK-04b: withLocalLock must not unlink a different holder's live lock file
// on exit, and breakStaleLock must not delete a new inode sharing the stale mtime.
func TestCounterexample_WithLocalLock_UnconditionalUnlockDeletesLiveLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, LocalLockFile)
	mutexPath := lockPath + ".lock"

	// Part A: slow holder exiting after its lock was replaced must leave new lock intact,
	// even if the filesystem immediately reuses the freed inode number.
	for iter := 0; iter < 20; iter++ {
		var replacementInfo os.FileInfo
		err := withLocalLock(lockPath, func() error {
			if err := os.Remove(mutexPath); err != nil {
				return err
			}
			f, err := os.OpenFile(mutexPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
			if err != nil {
				return err
			}
			_, _ = f.WriteString("other-holder")
			replacementInfo, err = f.Stat()
			_ = f.Close()
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		afterInfo, err := os.Stat(mutexPath)
		if err != nil || !os.SameFile(afterInfo, replacementInfo) {
			t.Fatalf("iter %d: withLocalLock deleted another holder's live lock file! err=%v", iter, err)
		}
		_ = os.Remove(mutexPath)
	}

	// Part B: breakStaleLock must preserve a brand-new inode with identical mtime.
	ts := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	_ = os.WriteFile(mutexPath, []byte("old"), 0o666)
	_ = os.Chtimes(mutexPath, ts, ts)
	staleInfo, err := statWithFileID(mutexPath)
	if err != nil {
		t.Fatal(err)
	}
	// Replace mutexPath with a distinct inode carrying the exact same mtime.
	tmpNew := filepath.Join(dir, "new-live-lock")
	_ = os.WriteFile(tmpNew, []byte("live"), 0o666)
	_ = os.Chtimes(tmpNew, ts, ts)
	if err := os.Rename(tmpNew, mutexPath); err != nil {
		t.Fatal(err)
	}
	liveInfo, _ := statWithFileID(mutexPath)
	if os.SameFile(staleInfo, liveInfo) {
		t.Skip("filesystem reused inode immediately")
	}
	breakStaleLock(mutexPath, staleInfo)
	curInfo, err := os.Stat(mutexPath)
	if err != nil || !os.SameFile(curInfo, liveInfo) {
		t.Fatalf("breakStaleLock deleted a distinct live inode sharing mtime! err=%v", err)
	}
}

// INV-LOCK-11: skillsShExtname must treat dotfiles like ".png" as having no
// extension, matching Node.js path.extname(".png") === "".
func TestCounterexample_SkillsShExtname_DotfileParity(t *testing.T) {
	for _, p := range []string{".png", "dir/.png", "a/.gz"} {
		if got := skillsShExtname(p); got != "" {
			t.Errorf("skillsShExtname(%q) = %q, want \"\"", p, got)
		}
	}
}

// INV-FM-01, INV-FM-02, INV-FM-03: YAML 1.2 Core Schema round-trip after
// SetFrontmatterName, multiline block scalar with blank line, and relative
// skillMdPath with an absolute in-directory symlink.
func TestCounterexample_Frontmatter_YAML12RoundTripMultilineBlankAndRelSymlink(t *testing.T) {
	t.Run("YAML 1.2 plain names round-trip as strings", func(t *testing.T) {
		for _, name := range []string{"2024-01-01", "1_000", "0b101", "0o-7", "1.0_0", "0x1_0", "1_2.3_4"} {
			if err := ValidateRename(name, "--rename"); err != nil {
				t.Fatalf("ValidateRename(%q) unexpectedly failed: %v", name, err)
			}
			renamed := SetFrontmatterName("---\nname: old\ndescription: valid desc\n---\n# Body\n", name)
			data, _, err := ParseFrontmatter(renamed)
			if err != nil {
				t.Fatalf("ParseFrontmatter(%q) err = %v", name, err)
			}
			gotName, _, err := ValidateSkillMetadata(data)
			if err != nil || gotName != name {
				t.Errorf("round-trip %q failed: got=(%q, %v), raw type=%T", name, gotName, err, data["name"])
			}
		}
	})

	t.Run("multiline block scalar with blank line stays valid YAML", func(t *testing.T) {
		raw := "---\nname: |\n  alpha\n\n  beta\ndescription: ok\n---\n# Body\n"
		renamed := SetFrontmatterName(raw, "gamma")
		data, _, err := ParseFrontmatter(renamed)
		if err != nil {
			t.Fatalf("SetFrontmatterName produced invalid YAML: %v\n%s", err, renamed)
		}
		if data["name"] != "gamma" || data["description"] != "ok" {
			t.Fatalf("unexpected parsed data: %+v\nraw:\n%s", data, renamed)
		}
	})

	t.Run("relative skillMdPath with absolute in-dir symlink is accepted", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX symlinks required")
		}
		dir := t.TempDir()
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			realDir = dir
		}
		docs := filepath.Join(realDir, "docs")
		_ = os.MkdirAll(docs, 0o755)
		target := filepath.Join(docs, "real.md")
		_ = os.WriteFile(target, []byte("---\nname: ok\ndescription: inside\n---\n"), 0o644)
		if err := os.Symlink(target, filepath.Join(realDir, "SKILL.md")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(realDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		sk, err := ParseSkillMd("SKILL.md", true)
		if err != nil || sk == nil || sk.Name != "ok" {
			t.Fatalf("ParseSkillMd(\"SKILL.md\") = (%+v, %v), want confined skill \"ok\"", sk, err)
		}
	})
}

// INV-CLI-01 & INV-CLI-02: Missing option values must not swallow the following
// flag or `--` terminator; grouped short flags must preserve attached values on
// value-taking options and reject inline `=` on booleans; non-ASCII short flags
// must not split UTF-8 code points in res.Unknown.
func TestCounterexample_CLIArgs_SwallowedFlagsGroupedValueAndUTF8(t *testing.T) {
	spec := map[string]CLIOptionSpec{
		"global": {Type: CLIOptionBoolean, Short: "g"},
		"yes":    {Type: CLIOptionBoolean, Short: "y"},
		"agent":  {Type: CLIOptionList, Short: "a", Value: "an agent name"},
		"skill":  {Type: CLIOptionList, Short: "s", Value: "a skill name"},
	}

	t.Run("missing value does not swallow -- terminator", func(t *testing.T) {
		res := ParseCLIArgs([]string{"--agent", "--", "--not-a-flag"}, spec)
		if !res.SawTerminator || !reflect.DeepEqual(res.Positionals, []string{"--not-a-flag"}) {
			t.Fatalf("swallowed -- terminator: SawTerminator=%v Positionals=%v Unknown=%v", res.SawTerminator, res.Positionals, res.Unknown)
		}
		if len(res.Errors) != 1 || res.Errors[0].Code != CodeOptionRequiresValue {
			t.Fatalf("expected 1 missing-value error, got %v", res.Errors)
		}
	})

	t.Run("missing value does not swallow next missing-value flag", func(t *testing.T) {
		res := ParseCLIArgs([]string{"--agent", "-s"}, spec)
		if len(res.Errors) != 2 {
			t.Fatalf("expected 2 missing-value errors (--agent and -s), got %v", res.Errors)
		}
	})

	t.Run("grouped short boolean + attached value flag (-gacursor)", func(t *testing.T) {
		res := ParseCLIArgs([]string{"-gacursor"}, spec)
		if len(res.Errors) != 0 || !res.Bools["global"] || !reflect.DeepEqual(res.Strings["agent"], []string{"cursor"}) {
			t.Fatalf("-gacursor parsed wrongly: bools=%v strings=%v unknown=%v errs=%v", res.Bools, res.Strings, res.Unknown, res.Errors)
		}
	})

	t.Run("grouped short boolean + alphanumeric value flag (-ga1)", func(t *testing.T) {
		res := ParseCLIArgs([]string{"-ga1"}, spec)
		if len(res.Errors) != 0 || !res.Bools["global"] || !reflect.DeepEqual(res.Strings["agent"], []string{"1"}) || len(res.Unknown) != 0 {
			t.Fatalf("-ga1 parsed wrongly: bools=%v strings=%v unknown=%v errs=%v", res.Bools, res.Strings, res.Unknown, res.Errors)
		}
	})

	t.Run("grouped short booleans with inline value (-gy=true)", func(t *testing.T) {
		res := ParseCLIArgs([]string{"-gy=true"}, spec)
		if len(res.Errors) != 1 || res.Errors[0].Code != CodeOptionTakesNoValue {
			t.Fatalf("-gy=true expected ErrOptionTakesNoValue, got errs=%v unknown=%v", res.Errors, res.Unknown)
		}
	})

	t.Run("non-ASCII short flags remain valid UTF-8 in Unknown", func(t *testing.T) {
		for _, args := range [][]string{{"-é"}, {"-gé"}} {
			res := ParseCLIArgs(args, spec)
			for _, u := range res.Unknown {
				if !utf8.ValidString(u) {
					t.Errorf("ParseCLIArgs(%v) emitted invalid UTF-8 unknown flag %x", args, []byte(u))
				}
			}
			if !reflect.DeepEqual(res.Unknown, []string{"-é"}) {
				t.Errorf("ParseCLIArgs(%v).Unknown = %q, want [\"-é\"]", args, res.Unknown)
			}
		}
	})
}
