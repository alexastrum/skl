package skl

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RemoveOptions contains options for the remove command.
type RemoveOptions struct {
	Global bool
	Agent  []AgentType
	Yes    bool
	All    bool
	Errors []*DiagnosticError
}

var removeOptionSpec = map[string]CLIOptionSpec{
	"global":  {Type: CLIOptionBoolean, Short: "g"},
	"project": {Type: CLIOptionBoolean, Short: "p"},
	"yes":     {Type: CLIOptionBoolean, Short: "y"},
	"all":     {Type: CLIOptionBoolean},
	"skill":   {Type: CLIOptionList, Short: "s", Value: "a skill name"},
	"agent":   {Type: CLIOptionList, Short: "a", Value: "an agent name"},
}

// ParseRemoveOptions parses `skl remove` arguments into skill names and options (#2712).
// `-s/--skill` and `-a/--agent` consume every following non-flag token (or inline =values
// and comma-separated lists); `--all` implies `-y`; unknown flags are ignored rather than
// treated as skill names.
func ParseRemoveOptions(args []string) ([]string, RemoveOptions) {
	var opts RemoveOptions
	skills := []string{}
	cli := ParseCLIArgs(args, removeOptionSpec)
	opts.Errors = cli.Errors
	for _, flag := range cli.FlagOrder {
		switch flag {
		case "global":
			opts.Global = true
		case "project":
			opts.Global = false
		}
	}
	opts.Yes = cli.Bools["yes"]
	if cli.Bools["all"] {
		opts.All = true
		opts.Yes = true
	}
	for _, tok := range cli.Strings["skill"] {
		for _, part := range strings.Split(tok, ",") {
			if p := strings.TrimSpace(part); p != "" {
				skills = append(skills, p)
			}
		}
	}
	for _, tok := range cli.Strings["agent"] {
		opts.Agent = append(opts.Agent, splitAgentList(tok)...)
	}
	skills = append(skills, cli.Positionals...)
	return skills, opts
}

// FindUntrackedSkills returns installed folder names whose sanitized name is not in lockKeys (#2715).
func FindUntrackedSkills(folderNames, lockKeys []string) []string {
	tracked := make(map[string]bool, len(lockKeys))
	for _, k := range lockKeys {
		tracked[SanitizeName(k)] = true
	}
	var out []string
	for _, f := range folderNames {
		if !tracked[SanitizeName(f)] {
			out = append(out, f)
		}
	}
	return out
}

// ResolveSkillsToRemove maps requested names onto removal targets. Folder names and
// lock keys are indexed by sanitized name (lock keys win, so "ce:review" stays exact
// for lock removal); a request that matches nothing is tried as an exact lock source.
func ResolveSkillsToRemove(requested, folderNames, lockKeys []string, sourceByKey map[string]string) []string {
	identity := map[string]string{}
	for _, f := range folderNames {
		identity[SanitizeName(f)] = f
	}
	for _, k := range lockKeys {
		identity[SanitizeName(k)] = k
	}
	seen := map[string]bool{}
	matched := []string{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			matched = append(matched, s)
		}
	}
	for _, name := range requested {
		if hit, ok := identity[SanitizeName(name)]; ok {
			add(hit)
			continue
		}
		for _, k := range lockKeys {
			if sourceByKey != nil && sourceByKey[k] == name {
				add(k)
			}
		}
	}
	return matched
}

// ScanInstalledSkillNames returns sorted folder names (holding a SKILL.md) in the
// canonical dir and every agent dir for the scope. Dot-directories are skipped.
func ScanInstalledSkillNames(isGlobal bool, cwd string, onWarn func(string)) []string {
	set := map[string]bool{}
	scanned := map[string]bool{}
	scan := func(dir string) {
		if scanned[dir] {
			return
		}
		scanned[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) && onWarn != nil {
				onWarn(fmt.Sprintf("Could not scan directory %s: %v", dir, err))
			}
			return
		}
		for _, e := range entries {
			full := filepath.Join(dir, e.Name())
			if strings.HasPrefix(e.Name(), ".") || !isDirOrSymlinkToDir(e, full) || !lcHasSkillMd(full) {
				continue
			}
			set[e.Name()] = true
		}
	}
	scan(GetCanonicalSkillsDir(isGlobal, cwd))
	for _, k := range sortedAgentKeys() {
		cfg := Agents[AgentType(k)]
		if isGlobal {
			if cfg.GlobalSkillsDir != "" {
				scan(ResolvePath(cfg.GlobalSkillsDir, cwd))
			}
		} else if cfg.SkillsDir != "" {
			scan(filepath.Join(cwd, cfg.SkillsDir))
		}
	}
	if !isGlobal {
		for _, sub := range GetEveSubagents(cwd) {
			scan(GetEveSubagentSkillsDir(sub, cwd))
		}
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func isSameDir(a, b string) bool {
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return filepath.Clean(ra) == filepath.Clean(rb)
}

// lcIsStrictlyWithin reports whether target is inside base (and not base itself).
func lcIsStrictlyWithin(base, target string) bool {
	b, t := filepath.Clean(base), filepath.Clean(target)
	return b != t && lcIsPathSafe(b, t)
}

// lcRemoveSkillDir deletes dir/name, where name must be a single path element.
// Every lifecycle deletion goes through it, so a crafted lock key, skill name
// or directory entry can never make RemoveAll touch anything outside dir.
func lcRemoveSkillDir(dir, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || filepath.Base(name) != name || filepath.VolumeName(name) != "" {
		return fmt.Errorf("refusing to remove unsafe skill path %q in %s", name, dir)
	}
	target := filepath.Join(dir, name)
	if !lcIsStrictlyWithin(dir, target) {
		return fmt.Errorf("refusing to remove %s: outside %s", target, dir)
	}
	return os.RemoveAll(target)
}

// FindGloballyTrackedSkills returns the selected skills a project-scoped remove must
// refuse: when cwd's skills dir is the global one (cwd is $HOME), removing would
// delete a globally tracked skill and orphan its global lock entry (#2592, #2469).
func FindGloballyTrackedSkills(selected []string, cwd string) ([]string, error) {
	if !isSameDir(GetCanonicalSkillsDir(false, cwd), GetCanonicalSkillsDir(true, cwd)) {
		return nil, nil
	}
	local, err := ReadLocalLock(cwd)
	if err != nil {
		return nil, err
	}
	global, err := ReadSkillLock()
	if err != nil {
		return nil, err
	}
	globalNames := map[string]bool{}
	for k := range global.Skills {
		globalNames[SanitizeName(k)] = true
	}
	var out []string
	for _, s := range selected {
		if _, inLocal := local.Skills[s]; !inLocal && globalNames[SanitizeName(s)] {
			out = append(out, s)
		}
	}
	return out, nil
}

// RemoveSkillResult reports the outcome of removing one skill.
type RemoveSkillResult struct {
	Skill      string
	Success    bool
	Source     string
	SourceType string
	// SkillName is the name of the skill in its source when installed with `--rename` (#2722).
	SkillName string
	Error     string
}

// RemoveInstalledOptions configures RemoveInstalledSkills.
type RemoveInstalledOptions struct {
	Global       bool
	Cwd          string
	TargetAgents []AgentType
	// SkipLockfile leaves lock files untouched (upstream lockfile: false).
	SkipLockfile bool
	OnWarn       func(string)
}

// isUnmanagedProjectDir reports whether skillPath is a collision-prone project agent
// directory (one whose first path segment under cwd is not a hidden dot-directory, such
// as OpenClaw's `skills/<name>`) that is NOT an unmodified copy recorded in skills-lock.json
// (#1771, #2073). Symlinks are checked by the caller before calling this helper.
func isUnmanagedProjectDir(skillPath, cwd string, entry *LocalSkillLockEntry) bool {
	rel, err := filepath.Rel(cwd, skillPath)
	if err != nil {
		return false
	}
	firstSeg := strings.Split(rel, string(filepath.Separator))[0]
	if strings.HasPrefix(firstSeg, ".") {
		return false
	}
	if entry == nil {
		return true
	}
	if entry.SourceType == "local" && entry.Source != "" {
		src := entry.Source
		if !filepath.IsAbs(src) {
			src = filepath.Join(cwd, filepath.FromSlash(src))
		}
		if PathsOverlap(src, skillPath) {
			return true
		}
	}
	hash, err := ComputeSkillFolderHash(skillPath)
	if err != nil {
		return true
	}
	return hash != entry.ComputedHash
}

// RemoveInstalledSkills removes skills from the target agents without prompting.
// The canonical copy and lock entry are deleted only when no remaining detected
// agent still uses the skill (reference-counted cleanup).
func RemoveInstalledSkills(skills []string, opts RemoveInstalledOptions) []RemoveSkillResult {
	cwd := opts.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	isGlobal := opts.Global
	supportsScope := func(a AgentType) bool {
		cfg, ok := Agents[a]
		return ok && (!isGlobal || cfg.GlobalSkillsDir != "")
	}
	rawTargets := opts.TargetAgents
	if len(rawTargets) == 0 {
		for _, k := range sortedAgentKeys() {
			rawTargets = append(rawTargets, AgentType(k))
		}
	}
	var targets []AgentType
	for _, a := range rawTargets {
		if supportsScope(a) {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		results := make([]RemoveSkillResult, 0, len(skills))
		msg := FormatError(ErrNoTargetAgents())
		for _, skillName := range skills {
			results = append(results, RemoveSkillResult{Skill: skillName, Success: false, Error: msg})
		}
		return results
	}
	var projectLock *LocalSkillLockFile
	var projectLockBySanitized map[string]string
	if !isGlobal {
		if ll, err := ReadLocalLock(cwd); err == nil {
			projectLock = &ll
			projectLockBySanitized = indexLockKeysBySanitized(ll.Skills)
		}
	}

	canonicalBase := GetCanonicalSkillsDir(isGlobal, cwd)
	realCanonicalBase, realCanonErr := filepath.EvalSymlinks(canonicalBase)
	if realCanonErr == nil {
		realCanonicalBase = filepath.Clean(realCanonicalBase)
	}

	var eveSubDirs []string
	if !isGlobal && containsAgent(targets, "eve") {
		for _, sub := range GetEveSubagents(cwd) {
			eveSubDirs = append(eveSubDirs, GetEveSubagentSkillsDir(sub, cwd))
		}
	}

	// Precompute candidate non-canonical directories once and skip directories that do
	// not exist on disk at all.
	type agentDirCheck struct {
		dir         string
		displayName string
		sameAsCanon bool
	}
	dirExists := make(map[string]bool, len(targets))
	dirSameCanon := make(map[string]bool, len(targets))
	checkDir := func(d string) (exists bool, same bool) {
		if ex, ok := dirExists[d]; ok {
			return ex, dirSameCanon[d]
		}
		_, err := os.Stat(d)
		ex := err == nil
		dirExists[d] = ex
		if ex && realCanonErr == nil {
			if rd, rerr := filepath.EvalSymlinks(d); rerr == nil && filepath.Clean(rd) == realCanonicalBase {
				same = true
			}
		}
		dirSameCanon[d] = same
		return ex, same
	}
	var targetChecks []agentDirCheck
	targetSet := make(map[AgentType]bool, len(targets))
	for _, a := range targets {
		targetSet[a] = true
		cfg, ok := Agents[a]
		if !ok {
			continue
		}
		dirs := make([]string, 0, 2+len(eveSubDirs))
		dirs = append(dirs, agentBaseDirWithCanonical(a, isGlobal, cwd, "", canonicalBase))
		if isGlobal && cfg.GlobalSkillsDir != "" {
			dirs = append(dirs, ResolvePath(cfg.GlobalSkillsDir, cwd))
		} else if !isGlobal {
			dirs = append(dirs, filepath.Join(cwd, cfg.SkillsDir))
			if a == "eve" {
				dirs = append(dirs, eveSubDirs...)
			}
		}
		seenForAgent := make(map[string]bool, len(dirs))
		for _, d := range dirs {
			if d == canonicalBase || seenForAgent[d] {
				continue
			}
			seenForAgent[d] = true
			if ex, same := checkDir(d); ex {
				targetChecks = append(targetChecks, agentDirCheck{dir: d, displayName: cfg.DisplayName, sameAsCanon: same})
			}
		}
	}

	// DetectInstalledAgents is invariant across deleting child skill folders under <agent>/skills.
	var remainingDetectedBases []string
	seenRemBase := make(map[string]bool)
	for _, a := range DetectInstalledAgents(cwd) {
		if a == AgentUniversal || !supportsScope(a) || targetSet[a] {
			continue
		}
		b := agentBaseDirWithCanonical(a, isGlobal, cwd, "", canonicalBase)
		if seenRemBase[b] {
			continue
		}
		seenRemBase[b] = true
		if ex, _ := checkDir(b); ex {
			remainingDetectedBases = append(remainingDetectedBases, b)
		}
	}

	type skillRemovalOutcome struct {
		res        RemoveSkillResult
		stillUsed  bool
		removeFail bool
		warnings   []string
		stdWarns   []string
	}
	outcomes := make([]skillRemovalOutcome, len(skills))
	removeOne := func(idx int) {
		skillName := skills[idx]
		sanitized := SanitizeName(skillName)
		canonicalPath := filepath.Join(canonicalBase, sanitized)
		var lockEntry *LocalSkillLockEntry
		if projectLock != nil {
			if e, ok := projectLock.Skills[skillName]; ok {
				cp := e
				lockEntry = &cp
			} else if k, ok := projectLockBySanitized[sanitized]; ok {
				cp := projectLock.Skills[k]
				lockEntry = &cp
			}
		}
		var out skillRemovalOutcome
		for _, tc := range targetChecks {
			p := filepath.Join(tc.dir, sanitized)
			st, err := os.Lstat(p)
			if err != nil {
				continue
			}
			// An agent's skills directory may itself be a symlink to the canonical
			// directory (e.g. ~/.gemini/config/skills -> ~/.agents/skills). In that
			// case the entry is a real directory, not a symlink, and removing it
			// recursively would delete the canonical skill through the parent link (#2804).
			if st.Mode()&os.ModeSymlink == 0 && (tc.sameAsCanon || isSameDir(p, canonicalPath)) {
				continue
			}
			if !isGlobal && st.Mode()&os.ModeSymlink == 0 && isUnmanagedProjectDir(p, cwd, lockEntry) {
				msg := FormatError(ErrRemoveUnmanagedDirKept(p))
				if opts.OnWarn != nil {
					out.warnings = append(out.warnings, msg)
				} else {
					out.stdWarns = append(out.stdWarns, msg)
				}
				continue
			}
			if err := lcRemoveSkillDir(tc.dir, sanitized); err != nil && opts.OnWarn != nil {
				out.warnings = append(out.warnings, fmt.Sprintf("Could not remove skill from %s: %v", tc.displayName, err))
			}
		}

		for _, b := range remainingDetectedBases {
			if _, err := os.Lstat(filepath.Join(b, sanitized)); err == nil {
				out.stillUsed = true
				break
			}
		}

		res := RemoveSkillResult{Skill: skillName, Success: true, Source: "local", SourceType: "local"}
		if !out.stillUsed {
			if err := lcRemoveSkillDir(canonicalBase, sanitized); err != nil {
				res.Success = false
				res.Error = err.Error()
				out.removeFail = true
			}
		}
		out.res = res
		outcomes[idx] = out
	}

	canParallel := len(skills) > 1
	if canParallel {
		seen := make(map[string]bool, len(skills))
		for _, s := range skills {
			sn := SanitizeName(s)
			if seen[sn] {
				canParallel = false
				break
			}
			seen[sn] = true
		}
	}
	if canParallel {
		fpMapConcurrent(len(skills), localIOConcurrency(len(skills)), removeOne)
	} else {
		for i := range skills {
			removeOne(i)
		}
	}

	// Emit collected warnings in deterministic input order.
	for i := range outcomes {
		for _, msg := range outcomes[i].warnings {
			opts.OnWarn(msg)
		}
		for _, msg := range outcomes[i].stdWarns {
			fmt.Fprintf(os.Stderr, "%sWarning: %s%s\n", ansiYellow, msg, ansiReset)
		}
	}

	// Batch lockfile read + update once across all removed skills.
	results := make([]RemoveSkillResult, len(skills))
	needLock := false
	for i := range outcomes {
		if !outcomes[i].removeFail {
			needLock = true
			break
		}
	}
	if !needLock {
		for i := range outcomes {
			results[i] = outcomes[i].res
		}
		return results
	}

	var keysToRemove []string
	var removeIdxs []int
	if isGlobal {
		gl, err := ReadSkillLock()
		if err != nil {
			msg := FormatError(err)
			for i := range outcomes {
				res := outcomes[i].res
				if !outcomes[i].removeFail {
					res.Success, res.Error = false, msg
				}
				results[i] = res
			}
			return results
		}
		bySan := indexLockKeysBySanitized(gl.Skills)
		for i := range outcomes {
			res := outcomes[i].res
			if outcomes[i].removeFail {
				results[i] = res
				continue
			}
			skillName := skills[i]
			key := ""
			if _, ok := gl.Skills[skillName]; ok {
				key = skillName
			} else if k, ok := bySan[SanitizeName(skillName)]; ok {
				key = k
			}
			if e, ok := gl.Skills[key]; ok {
				res.Source, res.SourceType, res.SkillName = nonEmpty(e.Source, "local"), nonEmpty(e.SourceType, "local"), e.SkillName
			}
			if !opts.SkipLockfile && !outcomes[i].stillUsed && key != "" {
				keysToRemove = append(keysToRemove, key)
				removeIdxs = append(removeIdxs, i)
			}
			results[i] = res
		}
		if len(keysToRemove) > 0 {
			if _, err := removeSkillsFromLock(keysToRemove); err != nil {
				for _, idx := range removeIdxs {
					results[idx].Success, results[idx].Error = false, err.Error()
				}
			}
		}
		return results
	}

	ll, err := ReadLocalLock(cwd)
	if err != nil {
		msg := FormatError(err)
		for i := range outcomes {
			res := outcomes[i].res
			if !outcomes[i].removeFail {
				res.Success, res.Error = false, msg
			}
			results[i] = res
		}
		return results
	}
	bySan := indexLockKeysBySanitized(ll.Skills)
	for i := range outcomes {
		res := outcomes[i].res
		if outcomes[i].removeFail {
			results[i] = res
			continue
		}
		skillName := skills[i]
		key := ""
		if _, ok := ll.Skills[skillName]; ok {
			key = skillName
		} else if k, ok := bySan[SanitizeName(skillName)]; ok {
			key = k
		}
		if e, ok := ll.Skills[key]; ok {
			res.Source, res.SourceType, res.SkillName = nonEmpty(e.Source, "local"), nonEmpty(e.SourceType, "local"), e.SkillName
		}
		if !opts.SkipLockfile && !outcomes[i].stillUsed && key != "" {
			keysToRemove = append(keysToRemove, key)
			removeIdxs = append(removeIdxs, i)
		}
		results[i] = res
	}
	if len(keysToRemove) > 0 {
		if _, err := removeSkillsFromLocalLock(keysToRemove, cwd); err != nil {
			for _, idx := range removeIdxs {
				results[idx].Success, results[idx].Error = false, err.Error()
			}
		}
	}
	return results
}

// indexLockKeysBySanitized maps SanitizeName(k) -> first sorted lock key k, matching lockKeyFor.
func indexLockKeysBySanitized[V any](m map[string]V) map[string]string {
	keys := keysOf(m)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		sk := SanitizeName(k)
		if _, exists := out[sk]; !exists {
			out[sk] = k
		}
	}
	return out
}

func keysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// lockKeyFor returns the exact lock key for skillName, falling back to a key with
// the same sanitized name; "" when none matches.
func lockKeyFor(skillName string, keys []string) string {
	for _, k := range keys {
		if k == skillName {
			return k
		}
	}
	s := SanitizeName(skillName)
	for _, k := range keys {
		if SanitizeName(k) == s {
			return k
		}
	}
	return ""
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// errRemoveNothing signals that nothing was selected (exit 0 with a message).
type removeNothing struct{ msg string }

func (r *removeNothing) Error() string { return r.msg }

// removeSelection resolves which skills a remove invocation targets. It returns
// the installed folder names (for interactive selection) and lock keys.
func removeSelection(skillNames []string, opts RemoveOptions, cwd string, onWarn func(string)) (selected, installed, lockKeys []string, err error) {
	installed = ScanInstalledSkillNames(opts.Global, cwd, onWarn)
	sourceByKey := map[string]string{}
	if opts.Global {
		gl, gerr := ReadSkillLock()
		if gerr != nil {
			return nil, nil, nil, gerr
		}
		for k, e := range gl.Skills {
			sourceByKey[k] = e.Source
		}
		lockKeys = keysOf(gl.Skills)
	} else {
		ll, lerr := ReadLocalLock(cwd)
		if lerr != nil {
			return nil, nil, nil, lerr
		}
		for k, e := range ll.Skills {
			sourceByKey[k] = e.Source
		}
		lockKeys = keysOf(ll.Skills)
	}

	var requested []string
	if opts.All {
		// --all only removes skills recorded in the lock file for the active scope (#609, #2715).
		requested = lockKeys
		if untracked := FindUntrackedSkills(installed, lockKeys); len(untracked) > 0 && onWarn != nil {
			onWarn(FormatError(ErrRemoveUntrackedSkipped(untracked)))
		}
	} else {
		requested = skillNames
	}
	if opts.All || len(skillNames) > 0 {
		selected = ResolveSkillsToRemove(requested, installed, lockKeys, sourceByKey)
	}
	if (opts.All && len(selected) == 0) || (len(installed) == 0 && len(selected) == 0 && len(skillNames) > 0) {
		return nil, installed, lockKeys, &removeNothing{noSkillsMsg(opts)}
	}
	if !opts.All && len(skillNames) > 0 && len(selected) == 0 {
		return nil, installed, lockKeys, ErrNoMatchingSkills(skillNames, nil)
	}
	return selected, installed, lockKeys, nil
}

func noSkillsMsg(opts RemoveOptions) string {
	if opts.All {
		if opts.Global {
			return "No globally managed skills found to remove."
		}
		return "No lock-tracked skills found to remove."
	}
	return "No skills found to remove."
}

// validateRemoveArgs applies the wildcard, --all and --agent guards.
func validateRemoveArgs(skillNames []string, opts *RemoveOptions) ([]string, error) {
	if len(opts.Errors) > 0 {
		return nil, opts.Errors[0]
	}
	var names []string
	for _, n := range skillNames {
		if n == "*" {
			opts.All = true
			continue
		}
		names = append(names, n)
	}
	if opts.All && len(names) > 0 {
		return nil, ErrRemoveAllWithNames(names[0])
	}
	if invalid := invalidAgentNames(opts.Agent); len(invalid) > 0 {
		return nil, ErrInvalidAgents(invalid, sortedAgentKeys())
	}
	return names, nil
}

// RemoveSkills removes skills non-interactively (the library entry point used by
// tests and other commands). Diagnostics are returned as errors; "nothing to
// remove" is not an error.
func RemoveSkills(skillNames []string, opts RemoveOptions, cwd string) error {
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return fmt.Errorf("get working directory: %w", err)
		}
	}
	names, err := validateRemoveArgs(skillNames, &opts)
	if err != nil {
		return err
	}
	if !opts.All && len(names) == 0 {
		return ErrMissingArgument("skills")
	}
	selected, _, _, err := removeSelection(names, opts, cwd, nil)
	if err != nil {
		if _, ok := err.(*removeNothing); ok {
			return nil
		}
		return err
	}
	if !opts.Global {
		tracked, err := FindGloballyTrackedSkills(selected, cwd)
		if err != nil {
			return err
		}
		if len(tracked) > 0 {
			return ErrRemoveGloballyTracked(tracked)
		}
	}
	results := RemoveInstalledSkills(selected, RemoveInstalledOptions{Global: opts.Global, Cwd: cwd, TargetAgents: opts.Agent})
	var failed []string
	for _, r := range results {
		if !r.Success {
			failed = append(failed, fmt.Sprintf("%s: %s", r.Skill, r.Error))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed to remove %d skill(s):\n  %s", len(failed), strings.Join(failed, "\n  "))
	}
	return nil
}

// stdinIsTTY reports whether stdin is an interactive terminal (overridable in tests).
var stdinIsTTY = func() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// RunRemove implements `skl remove`, returning the process exit code.
func RunRemove(skillNames []string, opts RemoveOptions, cwd string) int {
	return runRemove(skillNames, opts, cwd, os.Stdout, os.Stderr, os.Stdin)
}

func runRemove(skillNames []string, opts RemoveOptions, cwd string, stdout, stderr io.Writer, stdin io.Reader) int {
	RefreshColors()
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if det := DetectAgent(); det.IsAgent {
		opts.Yes = true
		name := "Agent"
		if det.Agent != nil && det.Agent.Name != "" {
			name = det.Agent.Name
		}
		fmt.Fprintf(stdout, "%s Agent detected - removing non-interactively\n", name)
	}
	warn := func(m string) { fmt.Fprintf(stderr, "%sWarning: %s%s\n", ansiYellow, m, ansiReset) }

	names, err := validateRemoveArgs(skillNames, &opts)
	if err != nil {
		fmt.Fprintln(stderr, FormatError(err))
		return 1
	}

	selected, installed, lockKeys, err := removeSelection(names, opts, cwd, warn)
	if err != nil {
		if rn, ok := err.(*removeNothing); ok {
			fmt.Fprintln(stdout, rn.msg)
			return 0
		}
		if IsDiagnostic(err, CodeNoMatchingSkills) {
			fmt.Fprintln(stderr, FormatError(err))
			return 0
		}
		fmt.Fprintf(stderr, "Error: %s\n", FormatError(err))
		return 1
	}

	reader := bufio.NewReader(stdin)
	prompt := newPromptTerm(stdin, stdout, stdinIsTTY())
	if !opts.All && len(names) == 0 {
		if len(installed) == 0 {
			fmt.Fprintln(stdout, noSkillsMsg(opts))
			return 0
		}
		if !stdinIsTTY() {
			fmt.Fprintln(stderr, FormatError(ErrPromptRequiresTTY()))
			return 1
		}
		choices := make([]PromptOption, len(installed))
		for i, n := range installed {
			choices[i] = PromptOption{Value: n, Label: n}
		}
		picked, err := prompt.MultiSelect(MultiSelectOptions{
			Message: "Select skills to remove " + prompt.paint("(space to toggle)", sgrDim),
			Options: choices,
		})
		if err != nil {
			fmt.Fprintln(stdout, "Removal cancelled")
			return 0
		}
		selected = ResolveSkillsToRemove(picked, installed, lockKeys, nil)
	}

	if !opts.Global {
		tracked, err := FindGloballyTrackedSkills(selected, cwd)
		if err != nil {
			fmt.Fprintf(stderr, "Error: %s\n", FormatError(err))
			return 1
		}
		if len(tracked) > 0 {
			fmt.Fprintln(stderr, FormatError(ErrRemoveGloballyTracked(tracked)))
			return 1
		}
	}
	if len(selected) == 0 {
		fmt.Fprintln(stdout, noSkillsMsg(opts))
		return 0
	}

	if !opts.Yes {
		fmt.Fprintln(stdout, "\nSkills to remove:")
		for _, s := range selected {
			fmt.Fprintf(stdout, "  %s•%s %s\n", ansiRed, ansiReset, s)
		}
		fmt.Fprintln(stdout)
		message := fmt.Sprintf("Are you sure you want to uninstall %d skill(s)?", len(selected))
		if !confirmOrLine(prompt, reader, message) {
			fmt.Fprintln(stdout, "Removal cancelled")
			return 0
		}
	}

	results := RemoveInstalledSkills(selected, RemoveInstalledOptions{
		Global: opts.Global, Cwd: cwd, TargetAgents: opts.Agent, OnWarn: warn,
	})
	var ok, failed []RemoveSkillResult
	for _, r := range results {
		if r.Success {
			ok = append(ok, r)
		} else {
			failed = append(failed, r)
		}
	}
	if len(ok) > 0 {
		fmt.Fprintf(stdout, "%sSuccessfully removed %d skill(s)%s\n", ansiGreen, len(ok), ansiReset)
	}
	if len(failed) > 0 {
		fmt.Fprintf(stderr, "%sFailed to remove %d skill(s)%s\n", ansiRed, len(failed), ansiReset)
		for _, r := range failed {
			fmt.Fprintf(stderr, "  %s✗%s %s: %s\n", ansiRed, ansiReset, r.Skill, r.Error)
		}
		return 1
	}
	return 0
}
