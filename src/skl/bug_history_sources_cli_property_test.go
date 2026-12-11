package skl

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Property 8 (#2079, #2082, #2527, #2565, #2636, 2214543):
// ParseSource must:
//   - never misclassify mirrored/proxy URLs containing github.com or gitlab.com in their path as GitHub/GitLab,
//   - preserve GitHubHost, Ref, and SkillFilter across github:/gitlab: prefixes,
//   - support /tree/<branch>[/<subpath>] in GitHub SSH URLs,
//   - classify multi-segment semver/date/SHA pins as version pins while leaving single-number tags like "v2" as skill names.
func TestProperty_BugHistory_ParseSourceInvariants(t *testing.T) {
	t.Setenv("GH_HOST", "")
	rng := newPropRNG(2026121108)

	owners := []string{"acme", "vercel-labs", "my-org", "sub/group"}
	repos := []string{"skills", "agent-skills", "my.repo_1"}
	branches := []string{"main", "dev", "release-v1", "feature_branch"}
	subpaths := []string{"skills/alpha", "a/b/c", "tools"}
	mirrorHosts := []string{"mirror.corp.example", "proxy.internal:8443", "git-cache.local"}

	for i := 0; i < 120; i++ {
		host := mirrorHosts[rng.Intn(len(mirrorHosts))]
		owner := owners[rng.Intn(2)] // single segment for GH
		repo := repos[rng.Intn(len(repos))]
		branch := branches[rng.Intn(len(branches))]
		sub := subpaths[rng.Intn(len(subpaths))]

		// Mirrored GitHub/GitLab URLs must stay SourceTypeGit on the mirror host.
		forge := "github.com"
		if i%2 == 1 {
			forge = "gitlab.com"
		}
		sep := "/tree/"
		if forge == "gitlab.com" {
			sep = "/-/tree/"
		}
		mirrorURL := fmt.Sprintf("https://%s/mirrors/%s/%s/%s%s%s/%s", host, forge, owner, repo, sep, branch, sub)
		parsed, err := ParseSource(mirrorURL)
		if err != nil {
			t.Fatalf("ParseSource(%q) failed: %v", mirrorURL, err)
		}
		if parsed.Type != SourceTypeGit {
			t.Fatalf("mirrored URL %q classified as %q, want %q", mirrorURL, parsed.Type, SourceTypeGit)
		}
		if !strings.HasPrefix(parsed.URL, "https://"+host+"/") {
			t.Fatalf("mirrored URL %q rewrote host to %q", mirrorURL, parsed.URL)
		}
		if parsed.Ref != branch || parsed.Subpath != sub {
			t.Fatalf("mirrored URL %q got Ref=%q Subpath=%q, want %q %q", mirrorURL, parsed.Ref, parsed.Subpath, branch, sub)
		}

		// GitHub SSH /tree/<branch>[/<subpath>] (#2636).
		sshURL := fmt.Sprintf("git@github.com:%s/%s/tree/%s/%s", owner, repo, branch, sub)
		sshParsed, err := ParseSource(sshURL)
		if err != nil {
			t.Fatalf("ParseSource(%q) failed: %v", sshURL, err)
		}
		if sshParsed.Type != SourceTypeGit || sshParsed.Ref != branch || sshParsed.Subpath != sub {
			t.Fatalf("SSH tree %q = %+v", sshURL, sshParsed)
		}

		// github: prefix preserves GitHubHost and fragment ref/skillFilter (#2565, 2214543).
		frag := fmt.Sprintf("#%s@my-skill", branch)
		ghPrefixed, err1 := ParseSource("github:"+owner+"/"+repo+frag, ParseSourceOptions{GitHubHost: "ghe.example.com"})
		ghBare, err2 := ParseSource(owner+"/"+repo+frag, ParseSourceOptions{GitHubHost: "ghe.example.com"})
		if err1 != nil || err2 != nil || !reflect.DeepEqual(ghPrefixed, ghBare) {
			t.Fatalf("github: prefix mismatch: %+v (%v) vs %+v (%v)", ghPrefixed, err1, ghBare, err2)
		}

		// gitlab: prefix preserves fragment ref (#2565).
		glOwner := owners[rng.Intn(len(owners))]
		glPrefixed, err1 := ParseSource("gitlab:" + glOwner + "/" + repo + "#" + branch)
		glURL, err2 := ParseSource("https://gitlab.com/" + glOwner + "/" + repo + "#" + branch)
		if err1 != nil || err2 != nil || !reflect.DeepEqual(glPrefixed, glURL) {
			t.Fatalf("gitlab: prefix mismatch: %+v (%v) vs %+v (%v)", glPrefixed, err1, glURL, err2)
		}
	}

	// IsVersionPin (#2527): multi-dot versions & 40-hex SHAs are pins; single tokens like v2 are skill names.
	for i := 0; i < 60; i++ {
		v := fmt.Sprintf("v%d.%d.%d", rng.Intn(20), rng.Intn(20), rng.Intn(20))
		if !IsVersionPin(v) || !IsVersionPin(strings.TrimPrefix(v, "v")) {
			t.Fatalf("IsVersionPin(%q) = false, want true", v)
		}
		single := fmt.Sprintf("v%d", rng.Intn(100))
		if IsVersionPin(single) {
			t.Fatalf("IsVersionPin(%q) = true, want false (skill name)", single)
		}
		sha := strings.Repeat(fmt.Sprintf("%x", rng.Intn(16)), 40)
		if !IsVersionPin(sha) {
			t.Fatalf("IsVersionPin(%q) = false, want true", sha)
		}
	}

	// GetGitHubHost rejects port/path/query/userinfo/empty inputs and falls back to github.com.
	for _, badHost := range []string{"", "github.com:8443", "user@ghe.internal", "ghe.internal/path", "ghe.internal?x=1", "ghe.internal#frag"} {
		t.Setenv("GH_HOST", badHost)
		if got := GetGitHubHost(); got != "github.com" {
			t.Fatalf("GetGitHubHost(%q) = %q, want github.com", badHost, got)
		}
	}
}

// Property 9 (#2787, #2595, 2f1ac98, 6387121):
// BuildGitHubCompareURL returns non-empty iff cloneSource is an HTTPS github.com
// valid owner/repo and installed/upstream are distinct 40-hex SHAs.
// BuildLocalCloneSource / BuildLocalUpdateSource fail closed for legacy git/gitlab
// entries without SourceURL (never redirecting them to GitHub).
func TestProperty_BugHistory_UpdateSourceInvariants(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121109)

	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)

	validRepos := []string{
		"https://github.com/vercel-labs/skills",
		"https://github.com/vercel-labs/skills.git",
		"https://github.com/a/b.c_d",
	}
	for _, src := range validRepos {
		got := BuildGitHubCompareURL(src, shaA, shaB)
		if !strings.HasPrefix(got, "https://github.com/") || !strings.HasSuffix(got, "/compare/"+shaA+".."+shaB) {
			t.Fatalf("BuildGitHubCompareURL(%q) = %q", src, got)
		}
		if same := BuildGitHubCompareURL(src, shaA, shaA); same != "" {
			t.Fatalf("BuildGitHubCompareURL with identical SHAs returned %q", same)
		}
	}

	nonCompare := []string{
		"git@github.com:owner/repo.git",
		"https://gitlab.com/owner/repo.git",
		"https://ghe.example.com/owner/repo.git",
		"https://github.com/owner/..",
		"https://github.com/owner/.",
		"https://github.com/owner/repo/extra",
		"",
	}
	for _, src := range nonCompare {
		if got := BuildGitHubCompareURL(src, shaA, shaB); got != "" {
			t.Fatalf("BuildGitHubCompareURL(%q) = %q, want empty", src, got)
		}
	}

	// Legacy git/gitlab bare shorthand without SourceURL must fail closed.
	for i := 0; i < 40; i++ {
		st := "git"
		if i%2 == 1 {
			st = "gitlab"
		}
		bare := fmt.Sprintf("org%d/repo%d", rng.Intn(100), rng.Intn(100))
		e := UpdateSourceEntry{Source: bare, SourceType: st}
		if got := BuildLocalCloneSource(e); got != "" {
			t.Fatalf("BuildLocalCloneSource(%+v) = %q, want empty (fail closed)", e, got)
		}
		if got := BuildLocalUpdateSource(e); got != "" {
			t.Fatalf("BuildLocalUpdateSource(%+v) = %q, want empty (fail closed)", e, got)
		}
	}
}

// Property 10 (#2712, #2885, 2214543):
// ParseCLIArgs equivalence across --flag=val, --flag val, -f=val, -fval;
// `--` sentinel stops option parsing; ParseAddCLIOptions never reclaims a single
// unknown `-a <bogus>` value as a source.
func TestProperty_BugHistory_CLIArgsAndAddReclaim(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121110)

	spec := map[string]CLIOptionSpec{
		"global":  {Type: CLIOptionBoolean, Short: "g"},
		"yes":     {Type: CLIOptionBoolean, Short: "y"},
		"agent":   {Type: CLIOptionList, Short: "a", Value: "an agent name"},
		"rename":  {Type: CLIOptionString, Short: "r", Value: "a skill name"},
		"unknown": {Type: CLIOptionBoolean},
	}

	vals := []string{"claude-code", "codex", "alpha.1", "my_skill"}
	for i := 0; i < 100; i++ {
		v := vals[rng.Intn(len(vals))]
		forms := [][]string{
			{"-gy", "--rename=" + v, "--agent=" + v},
			{"-g", "-y", "--rename", v, "--agent", v},
			{"-yg", "-r=" + v, "-a=" + v},
			{"-g", "-y", "-r" + v, "-a" + v},
		}
		base := ParseCLIArgs(forms[0], spec)
		for k, f := range forms[1:] {
			got := ParseCLIArgs(f, spec)
			if !reflect.DeepEqual(got.Bools, base.Bools) ||
				!reflect.DeepEqual(got.Strings, base.Strings) ||
				len(got.Errors) != 0 || len(got.Unknown) != 0 {
				t.Fatalf("form %d %v mismatch: %+v vs %+v", k, f, got, base)
			}
		}

		// Tokens after `--` must always stay positional (never parsed as flags or short groups).
		after := []string{"--global", "-gy", "--bogus", "-a=" + v}
		withTerm := append([]string{"-g", "--"}, after...)
		parsed := ParseCLIArgs(withTerm, spec)
		if !parsed.SawTerminator || !reflect.DeepEqual(parsed.Positionals, after) || len(parsed.Unknown) != 0 {
			t.Fatalf("terminator handling failed for %v: %+v", withTerm, parsed)
		}
	}

	// Single unknown `-a <bogus>` must NEVER reclaim <bogus> as a source (#2214543).
	for _, bogus := range []string{"bogus-agent", "not-real", "foo_bar", "123"} {
		res := ParseAddCLIOptions([]string{"-a", bogus})
		if len(res.Sources) != 0 {
			t.Fatalf("ParseAddCLIOptions([-a %q]) reclaimed single arg as source: %+v", bogus, res.Sources)
		}
	}
	// Two values where the last is unknown (`-a claude-code owner/repo`) reclaims the trailing source.
	reclaimed := ParseAddCLIOptions([]string{"-a", "claude-code", "owner/repo"})
	if len(reclaimed.Sources) != 1 || reclaimed.Sources[0] != "owner/repo" ||
		len(reclaimed.Options.Agent) != 1 || reclaimed.Options.Agent[0] != "claude-code" {
		t.Fatalf("expected trailing source reclaim, got %+v", reclaimed)
	}
}

// Property 11 (07d55c1, #2473, #2507, #2702, #2722):
// Frontmatter parsing is BOM- and CRLF-invariant, rejects whitespace/escape-only
// metadata, honors string/bool internal flags, escapes arbitrary skill names in
// InitSkill, and SetFrontmatterName preserves body & other keys verbatim.
func TestProperty_BugHistory_FrontmatterAndInit(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121111)

	names := []string{"alpha", "beta-1", "my_skill.v2", "code-review"}
	descs := []string{"Handles tasks", "Multi word: with colon # hash", "Runs builds cleanly"}

	for i := 0; i < 80; i++ {
		name := names[rng.Intn(len(names))]
		desc := descs[rng.Intn(len(descs))]
		body := fmt.Sprintf("# Heading %d\n\nParagraph line 1.\n\n- bullet\n", i)
		lfDoc := fmt.Sprintf("---\nname: %s\ndescription: %q\nauthor: tester\n---\n%s", name, desc, body)
		crlfDoc := strings.ReplaceAll(lfDoc, "\n", "\r\n")
		bomCrlfDoc := "\uFEFF" + crlfDoc

		d1, b1, err1 := ParseFrontmatter(lfDoc)
		d2, b2, err2 := ParseFrontmatter(crlfDoc)
		d3, b3, err3 := ParseFrontmatter(bomCrlfDoc)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("ParseFrontmatter errors: %v / %v / %v", err1, err2, err3)
		}
		if !reflect.DeepEqual(d1, d2) || !reflect.DeepEqual(d1, d3) {
			t.Fatalf("BOM/CRLF frontmatter mismatch: %v vs %v vs %v", d1, d2, d3)
		}
		if strings.ReplaceAll(b2, "\r\n", "\n") != b1 || strings.ReplaceAll(b3, "\r\n", "\n") != b1 {
			t.Fatalf("BOM/CRLF body mismatch")
		}

		// SetFrontmatterName preserves everything outside the name line byte for byte
		// and round-trips through ParseFrontmatter + ValidateSkillMetadata.
		newName := fmt.Sprintf("renamed-%d", i)
		updated := SetFrontmatterName(lfDoc, newName)
		du, bu, erru := ParseFrontmatter(updated)
		if erru != nil {
			t.Fatalf("ParseFrontmatter(SetFrontmatterName) err: %v", erru)
		}
		gotName, gotDesc, valErr := ValidateSkillMetadata(du)
		if valErr != nil || gotName != newName || gotDesc != desc || bu != body || du["author"] != "tester" {
			t.Fatalf("rename round-trip failed: name=%q desc=%q body=%q author=%v err=%v", gotName, gotDesc, bu, du["author"], valErr)
		}
	}

	// Empty-after-normalization metadata (#2473) must always fail ValidateSkillMetadata.
	empties := []string{"", "   ", "\t\n", "\x1b[31m\x1b[0m", "\x1b]0;title\x07   "}
	for _, e := range empties {
		if _, _, err := ValidateSkillMetadata(map[string]interface{}{"name": e, "description": "ok"}); err == nil {
			t.Fatalf("ValidateSkillMetadata accepted empty-after-normalization name %q", e)
		}
		if _, _, err := ValidateSkillMetadata(map[string]interface{}{"name": "ok", "description": e}); err == nil {
			t.Fatalf("ValidateSkillMetadata accepted empty-after-normalization description %q", e)
		}
	}

	// IsInternalSkill (#2702) supports bool true and string "true" / "1", rejects false / "false" / "0".
	for _, truthy := range []interface{}{true, "true", "1"} {
		if !IsInternalSkill(map[string]interface{}{"internal": truthy}) ||
			!IsInternalSkill(map[string]string{"internal": fmt.Sprintf("%v", truthy)}) && fmt.Sprintf("%T", truthy) == "string" {
			t.Fatalf("IsInternalSkill(%v) = false, want true", truthy)
		}
	}
	for _, falsy := range []interface{}{false, "false", "0", "", 1, 0, nil} {
		if IsInternalSkill(map[string]interface{}{"internal": falsy}) {
			t.Fatalf("IsInternalSkill(%#v) = true, want false", falsy)
		}
	}

	// InitSkill YAML escaping (#2507): tricky YAML names round-trip with exact Name.
	trickyNames := []string{
		"colon:skill", "hash#comment", "true", "false", "null", "123",
		"quote'single", "both: #1", "dash - space",
	}
	for idx, nm := range trickyNames {
		dir := filepath.Join(t.TempDir(), fmt.Sprintf("case-%d", idx))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Safe subdir name for filesystem, tricky name via subdir or base dir where allowed.
		fm, err := formatSkillFrontmatter(nm, "desc: #1")
		if err != nil {
			t.Fatalf("formatSkillFrontmatter(%q) err: %v", nm, err)
		}
		raw := "---\n" + fm + "\n---\n# body\n"
		data, _, err := ParseFrontmatter(raw)
		if err != nil {
			t.Fatalf("ParseFrontmatter(%q) err: %v", nm, err)
		}
		gotName, _, err := ValidateSkillMetadata(data)
		if err != nil || gotName != nm {
			t.Fatalf("Init frontmatter round-trip for %q got %q (err=%v)", nm, gotName, err)
		}
	}
}

// Property 12 (#2846, f291869, types.go):
// Versioned AI_AGENT values (e.g. claude-code_<ver>) map to the base AgentType;
// weak CURSOR_TRACE_ID alone never triggers cursor detection; AllAgentTypes and
// Agents are in strict 1:1 bijection; Antigravity detects both 1.x and 2.x dirs.
func TestProperty_BugHistory_DetectAgentAndRegistry(t *testing.T) {
	rng := newPropRNG(2026121112)

	// Bijection & global/universal invariant across all 79 agents.
	if len(AllAgentTypes) != len(Agents) {
		t.Fatalf("len(AllAgentTypes)=%d != len(Agents)=%d", len(AllAgentTypes), len(Agents))
	}
	seen := map[AgentType]bool{}
	for _, a := range AllAgentTypes {
		if seen[a] {
			t.Fatalf("duplicate agent in AllAgentTypes: %s", a)
		}
		seen[a] = true
		cfg, ok := Agents[a]
		if !ok {
			t.Fatalf("AllAgentTypes entry %s missing from Agents map", a)
		}
		if AgentType(cfg.Name) != a || cfg.SkillsDir == "" {
			t.Fatalf("invalid config for %s: %+v", a, cfg)
		}
		if ReadsCanonicalGlobally(a) && !IsUniversalAgent(a) {
			t.Fatalf("agent %s has ReadsCanonicalGlobally=true without IsUniversalAgent=true", a)
		}
	}

	// Versioned AI_AGENT mapping (#2846).
	for baseName, wantType := range agentNameToType {
		for i := 0; i < 5; i++ {
			ver := fmt.Sprintf("%s_%d-%d-%d_agent", baseName, rng.Intn(9)+1, rng.Intn(20), rng.Intn(999))
			got, ok := GetAgentType(ver)
			if !ok || got != wantType {
				t.Fatalf("GetAgentType(%q) = (%q, %v), want (%q, true)", ver, got, ok, wantType)
			}
		}
	}

	// Weak CURSOR_TRACE_ID without CURSOR_AGENT or CURSOR_EXTENSION_HOST_ROLE=agent-exec must NOT detect agent.
	for i := 0; i < 20; i++ {
		trace := fmt.Sprintf("trace-%d", i)
		res := DetectAgentWithEnv(func(k string) string {
			if k == "CURSOR_TRACE_ID" {
				return trace
			}
			return ""
		}, func(string) bool { return false })
		if res.IsAgent {
			t.Fatalf("DetectAgentWithEnv with only CURSOR_TRACE_ID=%q reported IsAgent=true: %+v", trace, res)
		}
	}

	// Antigravity 1.x (.gemini/antigravity) and 2.x (.gemini/config) detection (f291869).
	for _, rel := range []string{filepath.Join(".gemini", "antigravity"), filepath.Join(".gemini", "config")} {
		home, cwd := instTestEnv(t)
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatal(err)
		}
		RefreshAgents()
		detected := DetectInstalledAgents(cwd)
		if !containsAgent(detected, AgentAntigravity) {
			t.Fatalf("antigravity not detected with %s present; got %v", rel, detected)
		}
	}
}

// Property 13 (#2716, 10d2a27, #2821):
// NO_COLOR != "" or --no-color always disables ANSI output regardless of FORCE_COLOR,
// CI, --color, or TTY; ShortenPath only replaces HOME or cwd on whole path segments.
func TestProperty_BugHistory_ColorAndShortenPath(t *testing.T) {
	rng := newPropRNG(2026121113)

	// Color precedence (#2716).
	for i := 0; i < 64; i++ {
		force := ""
		if i&1 != 0 {
			force = "1"
		}
		ci := ""
		if i&2 != 0 {
			ci = "true"
		}
		tty := i&4 != 0
		term := "xterm-256color"
		if i&8 != 0 {
			term = "dumb"
		}
		var argv []string
		if i&16 != 0 {
			argv = append(argv, "--color")
		}
		env := func(noColor string) func(string) string {
			return func(k string) string {
				switch k {
				case "NO_COLOR":
					return noColor
				case "FORCE_COLOR":
					return force
				case "CI":
					return ci
				case "TERM":
					return term
				}
				return ""
			}
		}
		if ColorEnabledWith(env("1"), argv, tty) {
			t.Fatalf("NO_COLOR=1 did not suppress color (case %d)", i)
		}
		if ColorEnabledWith(env(""), append(argv, "--no-color"), tty) {
			t.Fatalf("--no-color did not suppress color (case %d)", i)
		}
	}

	// ShortenPath whole-segment boundary (#2821).
	home := filepath.Join(t.TempDir(), "al")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cwd := filepath.Join(filepath.Dir(home), "proj")
	for i := 0; i < 60; i++ {
		suffix := fmt.Sprintf("sub%d", rng.Intn(100))
		// Exact or child inside home -> starts with "~"
		insideHome := filepath.Join(home, suffix)
		if got := ShortenPath(insideHome, cwd); got != "~"+string(filepath.Separator)+suffix {
			t.Fatalf("ShortenPath(%q) = %q, want ~/%s", insideHome, got, suffix)
		}
		// Partial prefix sibling (e.g. .../alice when HOME=.../al) -> MUST NOT shorten!
		siblingHome := home + "ice"
		siblingChild := filepath.Join(siblingHome, suffix)
		if got := ShortenPath(siblingChild, cwd); got != siblingChild {
			t.Fatalf("ShortenPath shortened sibling prefix %q to %q", siblingChild, got)
		}
		// Same for cwd.
		insideCwd := filepath.Join(cwd, suffix)
		if got := ShortenPath(insideCwd, cwd); got != "."+string(filepath.Separator)+suffix {
			t.Fatalf("ShortenPath(%q, %q) = %q", insideCwd, cwd, got)
		}
		siblingCwd := filepath.Join(cwd+"2", suffix)
		if got := ShortenPath(siblingCwd, cwd); got != siblingCwd {
			t.Fatalf("ShortenPath shortened cwd sibling %q to %q", siblingCwd, got)
		}
	}
}
