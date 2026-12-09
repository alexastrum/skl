package skl

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

func legacySkillFolderName(skillName string) string {
	allASCII := true
	clean := true
	for i := 0; i < len(skillName); i++ {
		c := skillName[i]
		if c >= 0x80 {
			allASCII = false
			clean = false
			break
		}
		if (c >= 'A' && c <= 'Z') || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '/' || c == '\\' || c == ':' || c == 0 {
			clean = false
		}
	}
	if clean {
		return skillName
	}
	src := skillName
	if !allASCII {
		src = strings.ToLower(skillName)
	}
	var stack [128]byte
	var buf []byte
	if len(src) <= len(stack) {
		buf = stack[:0]
	} else {
		buf = make([]byte, 0, len(src))
	}
	inWS := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if allASCII && c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			if !inWS {
				buf = append(buf, '-')
				inWS = true
			}
			continue
		}
		inWS = false
		if c == '/' || c == '\\' || c == ':' || c == 0 {
			continue
		}
		buf = append(buf, c)
	}
	return string(buf)
}

var listOptionSpec = map[string]CLIOptionSpec{
	"global":  {Type: CLIOptionBoolean, Short: "g"},
	"project": {Type: CLIOptionBoolean, Short: "p"},
	"json":    {Type: CLIOptionBoolean},
	"agent":   {Type: CLIOptionList, Short: "a", Value: "an agent name"},
}

// ParseListOptions parses `skl list` flags (#2712). `-a/--agent` consumes every following
// non-flag token (or inline =values and comma-separated lists).
func ParseListOptions(args []string) ListOptions {
	opts, _ := parseListOptionsWithErrors(args)
	return opts
}

func parseListOptionsWithErrors(args []string) (ListOptions, []*DiagnosticError) {
	var opts ListOptions
	cli := ParseCLIArgs(args, listOptionSpec)
	for _, flag := range cli.FlagOrder {
		switch flag {
		case "global":
			opts.Global = true
		case "project":
			opts.Global = false
		}
	}
	opts.JSON = cli.Bools["json"]
	for _, tok := range cli.Strings["agent"] {
		opts.AgentFilter = append(opts.AgentFilter, splitAgentList(tok)...)
	}
	return opts, cli.Errors
}

// splitAgentList splits a comma-separated agent token into trimmed AgentTypes.
func splitAgentList(token string) []AgentType {
	var out []AgentType
	for _, part := range strings.Split(token, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, AgentType(p))
		}
	}
	return out
}

// sortedAgentKeys returns every configured agent key in sorted order.
func sortedAgentKeys() []string {
	keys := make([]string, 0, len(Agents))
	for k := range Agents {
		keys = append(keys, string(k))
	}
	sort.Strings(keys)
	return keys
}

// invalidAgentNames returns the requested agents that are not configured.
func invalidAgentNames(requested []AgentType) []string {
	var invalid []string
	for _, a := range requested {
		if _, ok := Agents[a]; !ok {
			invalid = append(invalid, string(a))
		}
	}
	return invalid
}

func containsAgent(list []AgentType, a AgentType) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

// lcAgentNativeDir returns the agent's own skills directory (ignoring canonical routing).
func lcAgentNativeDir(agentType AgentType, global bool, cwd string) string {
	cfg := Agents[agentType]
	if global {
		if cfg.GlobalSkillsDir == "" {
			home, _ := os.UserHomeDir()
			return filepath.Join(home, cfg.SkillsDir)
		}
		return ResolvePath(cfg.GlobalSkillsDir, cwd)
	}
	return filepath.Join(cwd, cfg.SkillsDir)
}

// lcIsPathSafe reports whether target stays within base.
func lcIsPathSafe(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// isDirOrSymlinkToDir follows symlinks; dangling links and links to files are rejected.
func isDirOrSymlinkToDir(entry os.DirEntry, fullPath string) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink != 0 {
		st, err := os.Stat(fullPath)
		return err == nil && st.IsDir()
	}
	return false
}

// lcHasSkillMd reports whether dir/SKILL.md exists as a regular file (following links).
func lcHasSkillMd(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "SKILL.md"))
	return err == nil && !st.IsDir()
}

// parseInstalledSkillMd parses an installed SKILL.md, requiring name and description.
// Only the frontmatter prefix is read because callers never use Skill.RawContent.
func parseInstalledSkillMd(skillMdPath string) *Skill {
	skill, err := parseSkillMdMetadataOnly(skillMdPath, false)
	if err != nil || skill == nil || skill.Name == "" || skill.Description == "" {
		return nil
	}
	return skill
}

type listScope struct {
	global    bool
	path      string
	agentType AgentType
}

// listDirCache memoizes os.ReadDir, symlink resolution, and parsed SKILL.md headers per
// directory during a single ListInstalledSkills call, turning O(S^2 * A) rescans in
// agentHasSkill into O(S + A).
type listDirCache struct {
	dirs            map[string]*listDirEntry
	parsedByRealDir map[string]*Skill
}

type listDirEntry struct {
	exists        bool
	realBase      string
	entries       []os.DirEntry
	byName        map[string]os.DirEntry
	statOK        map[string]bool
	parsedEntries []*Skill
	skillsLoaded  bool
	skillNames    map[string]bool
}

func newListDirCache() *listDirCache {
	return &listDirCache{
		dirs:            make(map[string]*listDirEntry, 16),
		parsedByRealDir: make(map[string]*Skill, 64),
	}
}

func (c *listDirCache) getDir(dir string) *listDirEntry {
	if d, ok := c.dirs[dir]; ok {
		return d
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		d := &listDirEntry{exists: false}
		c.dirs[dir] = d
		return d
	}
	realBase := dir
	if rb, err := filepath.EvalSymlinks(dir); err == nil {
		realBase = rb
	}
	byName := make(map[string]os.DirEntry, len(entries))
	for _, e := range entries {
		byName[e.Name()] = e
	}
	d := &listDirEntry{
		exists:   true,
		realBase: realBase,
		entries:  entries,
		byName:   byName,
	}
	c.dirs[dir] = d
	return d
}

func (c *listDirCache) loadSkills(dir string) *listDirEntry {
	d := c.getDir(dir)
	if !d.exists || d.skillsLoaded {
		return d
	}
	d.skillsLoaded = true
	d.parsedEntries = make([]*Skill, len(d.entries))
	d.skillNames = make(map[string]bool, len(d.entries))

	type workItem struct {
		idx     int
		mdPath  string
		realDir string
	}
	var toParse []workItem
	for i, e := range d.entries {
		typ := e.Type()
		fullPath := filepath.Join(dir, e.Name())
		var realDir string
		if typ.IsDir() {
			realDir = filepath.Join(d.realBase, e.Name())
		} else if typ&os.ModeSymlink != 0 {
			// Fast path: 1-syscall Readlink lookup against already-parsed canonical dirs
			// avoids full EvalSymlinks ancestor traversal on every linked agent skill.
			if target, lerr := os.Readlink(fullPath); lerr == nil {
				resolved := target
				if !filepath.IsAbs(resolved) {
					resolved = filepath.Clean(filepath.Join(d.realBase, resolved))
				} else {
					resolved = filepath.Clean(resolved)
				}
				if cached, ok := c.parsedByRealDir[resolved]; ok {
					d.parsedEntries[i] = cached
					if cached != nil {
						d.skillNames[cached.Name] = true
					}
					continue
				}
			}
			rd, err := filepath.EvalSymlinks(fullPath)
			if err != nil {
				continue
			}
			st, err := os.Stat(rd)
			if err != nil || !st.IsDir() {
				continue
			}
			realDir = rd
		} else {
			continue
		}
		if cached, ok := c.parsedByRealDir[realDir]; ok {
			d.parsedEntries[i] = cached
			if cached != nil {
				d.skillNames[cached.Name] = true
			}
			continue
		}
		toParse = append(toParse, workItem{
			idx:     i,
			mdPath:  filepath.Join(fullPath, "SKILL.md"),
			realDir: realDir,
		})
	}
	if len(toParse) > 4 {
		results := make([]*Skill, len(toParse))
		fpMapConcurrent(len(toParse), localIOConcurrency(len(toParse)), func(j int) {
			results[j] = parseInstalledSkillMd(toParse[j].mdPath)
		})
		for j, it := range toParse {
			s := results[j]
			c.parsedByRealDir[it.realDir] = s
			d.parsedEntries[it.idx] = s
			if s != nil {
				d.skillNames[s.Name] = true
			}
		}
	} else {
		for _, it := range toParse {
			s := parseInstalledSkillMd(it.mdPath)
			c.parsedByRealDir[it.realDir] = s
			d.parsedEntries[it.idx] = s
			if s != nil {
				d.skillNames[s.Name] = true
			}
		}
	}
	return d
}

func (c *listDirCache) entryExists(base string, d *listDirEntry, name string) bool {
	if !d.exists {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		candidate := filepath.Join(base, name)
		if !lcIsPathSafe(base, candidate) {
			return false
		}
		_, err := os.Stat(candidate)
		return err == nil
	}
	if e, ok := d.byName[name]; ok {
		if e.Type()&os.ModeSymlink == 0 {
			return true
		}
		if d.statOK == nil {
			d.statOK = make(map[string]bool)
		}
		if ok, cached := d.statOK[name]; cached {
			return ok
		}
		_, err := os.Stat(filepath.Join(base, name))
		d.statOK[name] = err == nil
		return err == nil
	}
	// Preserve case-insensitive matching on macOS/Windows filesystems.
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		candidate := filepath.Join(base, name)
		if !lcIsPathSafe(base, candidate) {
			return false
		}
		_, err := os.Stat(candidate)
		return err == nil
	}
	return false
}

func (c *listDirCache) baseHasSkill(base, folderName, sanitizedName, legacyName, skillName string) bool {
	d := c.getDir(base)
	if !d.exists {
		return false
	}
	if folderName != "" && c.entryExists(base, d, folderName) {
		return true
	}
	if sanitizedName != "" && sanitizedName != folderName && c.entryExists(base, d, sanitizedName) {
		return true
	}
	if legacyName != "" && legacyName != folderName && legacyName != sanitizedName && c.entryExists(base, d, legacyName) {
		return true
	}
	c.loadSkills(base)
	return d.skillNames[skillName]
}

// ListInstalledSkills scans the canonical directory plus every detected (or present
// but undetected) agent directory for installed skills, matching upstream
// installer.ts listInstalledSkills (#2597).
func ListInstalledSkills(opts ListOptions) ([]InstalledSkill, error) {
	cwd := opts.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	filter := opts.AgentFilter
	if len(filter) == 0 && len(opts.Agent) > 0 {
		filter = opts.Agent
	}
	var filterSet map[AgentType]bool
	if len(filter) > 0 {
		valid := make([]AgentType, 0, len(filter))
		filterSet = make(map[AgentType]bool, len(filter))
		for _, a := range filter {
			if _, ok := Agents[a]; ok {
				valid = append(valid, a)
				filterSet[a] = true
			}
		}
		if len(valid) == 0 {
			return []InstalledSkill{}, nil
		}
		filter = valid
	}

	detected := DetectInstalledAgents(cwd)
	agentsToCheck := detected
	checkedSet := make(map[AgentType]bool, len(detected)+len(filter))
	if len(filter) > 0 {
		agentsToCheck = make([]AgentType, 0, len(filter))
		for _, a := range detected {
			if filterSet[a] {
				agentsToCheck = append(agentsToCheck, a)
				checkedSet[a] = true
			}
		}
		// An explicitly requested universal agent reads the canonical dir, so it is
		// attributable even when its home folder was not detected.
		for _, a := range filter {
			if IsUniversalAgent(a) && a != AgentUniversal && !checkedSet[a] {
				agentsToCheck = append(agentsToCheck, a)
				checkedSet[a] = true
			}
		}
	} else {
		for _, a := range detected {
			checkedSet[a] = true
		}
	}

	isGlobal := opts.Global
	canonicalBase := GetCanonicalSkillsDir(isGlobal, cwd)
	scopes := []listScope{{global: isGlobal, path: canonicalBase}}
	scopeSet := map[string]bool{canonicalBase: true}
	for _, a := range agentsToCheck {
		cfg := Agents[a]
		if isGlobal && cfg.GlobalSkillsDir == "" {
			continue
		}
		dir := lcAgentNativeDir(a, isGlobal, cwd)
		if !scopeSet[dir] {
			scopeSet[dir] = true
			scopes = append(scopes, listScope{global: isGlobal, path: dir, agentType: a})
		}
		if a == "eve" && !isGlobal {
			for _, sub := range GetEveSubagents(cwd) {
				subDir := GetEveSubagentSkillsDir(sub, cwd)
				if !scopeSet[subDir] {
					scopeSet[subDir] = true
					scopes = append(scopes, listScope{global: false, path: subDir, agentType: a})
				}
			}
		}
	}
	// Fallback: agents not detected but whose skills dir exists (installed with --agent).
	// On case-sensitive Unix systems, read cwd's top-level entries once to skip stat()ing
	// ~60 nonexistent agent project roots.
	var cwdRoots map[string]bool
	if !isGlobal && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if entries, err := os.ReadDir(cwd); err == nil {
			cwdRoots = make(map[string]bool, len(entries))
			for _, e := range entries {
				cwdRoots[e.Name()] = true
			}
		}
	}
	for _, k := range sortedAgentKeys() {
		a := AgentType(k)
		if a == AgentUniversal {
			continue
		}
		if len(filter) > 0 && !filterSet[a] {
			continue
		}
		if checkedSet[a] {
			continue
		}
		cfg := Agents[a]
		if isGlobal && cfg.GlobalSkillsDir == "" {
			continue
		}
		if cwdRoots != nil && !cwdRoots[agentRootSegment(cfg.SkillsDir)] {
			continue
		}
		dir := lcAgentNativeDir(a, isGlobal, cwd)
		if scopeSet[dir] {
			continue
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			scopeSet[dir] = true
			scopes = append(scopes, listScope{global: isGlobal, path: dir, agentType: a})
		}
	}

	// Precompute each checked agent's effective base dir once (avoids reloading config.json).
	type checkedAgentBase struct {
		agent       AgentType
		base        string
		isCanonical bool
	}
	agentBases := make([]checkedAgentBase, 0, len(agentsToCheck))
	for _, a := range agentsToCheck {
		if isGlobal && Agents[a].GlobalSkillsDir == "" {
			continue
		}
		base := agentBaseDirWithCanonical(a, isGlobal, cwd, "", canonicalBase)
		agentBases = append(agentBases, checkedAgentBase{
			agent:       a,
			base:        base,
			isCanonical: base == canonicalBase,
		})
	}

	cache := newListDirCache()
	var order []string
	byKey := map[string]*InstalledSkill{}
	addAgent := func(s *InstalledSkill, a AgentType) {
		if !containsAgent(s.Agents, a) {
			s.Agents = append(s.Agents, a)
		}
	}

	for _, scope := range scopes {
		d := cache.loadSkills(scope.path)
		if !d.exists {
			continue
		}
		scopeKey := "project"
		if scope.global {
			scopeKey = "global"
		}
		for i, entry := range d.entries {
			skill := d.parsedEntries[i]
			if skill == nil {
				continue
			}
			skillDir := filepath.Join(scope.path, entry.Name())
			key := scopeKey + ":" + skill.Name
			newSkill := func(agents []AgentType) {
				if agents == nil {
					agents = []AgentType{}
				}
				byKey[key] = &InstalledSkill{
					Name:          skill.Name,
					Description:   skill.Description,
					Path:          skillDir,
					CanonicalPath: skillDir,
					Scope:         scopeKey,
					Agents:        agents,
				}
				order = append(order, key)
			}

			if scope.agentType != "" {
				if existing, ok := byKey[key]; ok {
					addAgent(existing, scope.agentType)
				} else {
					newSkill([]AgentType{scope.agentType})
				}
				continue
			}

			sanitizedName := SanitizeName(skill.Name)
			legacyName := ""
			legacyComputed := false
			var installedAgents []AgentType
			for _, ab := range agentBases {
				if ab.isCanonical {
					installedAgents = append(installedAgents, ab.agent)
					continue
				}
				if !legacyComputed {
					legacyName = legacySkillFolderName(skill.Name)
					legacyComputed = true
				}
				if cache.baseHasSkill(ab.base, entry.Name(), sanitizedName, legacyName, skill.Name) {
					installedAgents = append(installedAgents, ab.agent)
				}
			}
			if existing, ok := byKey[key]; ok {
				for _, a := range installedAgents {
					addAgent(existing, a)
				}
			} else {
				newSkill(installedAgents)
			}
		}
	}

	out := make([]InstalledSkill, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out, nil
}

// agentHasSkill checks whether agentType's base dir holds the skill, first by folder
// name candidates, then by scanning SKILL.md names.
func agentHasSkill(agentType AgentType, global bool, cwd, folderName, skillName string) bool {
	base := GetAgentBaseDir(agentType, global, cwd, "")
	return newListDirCache().baseHasSkill(base, folderName, SanitizeName(skillName), legacySkillFolderName(skillName), skillName)
}

// ShortenPath replaces the home dir with ~ and cwd with . for display.
// Only whole path segments match, so /Users/alex is not shortened under HOME=/Users/al (#2821).
func ShortenPath(fullPath, cwd string) string {
	sep := string(filepath.Separator)
	if home, err := os.UserHomeDir(); err == nil && home != "" && (fullPath == home || strings.HasPrefix(fullPath, home+sep)) {
		return "~" + fullPath[len(home):]
	}
	if cwd != "" && (fullPath == cwd || strings.HasPrefix(fullPath, cwd+sep)) {
		return "." + fullPath[len(cwd):]
	}
	return fullPath
}

// formatList joins items, truncating after maxShow entries.
func formatList(items []string, maxShow int) string {
	if len(items) <= maxShow {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(items[:maxShow], ", "), len(items)-maxShow)
}

// listLockEntry is the scope-independent view of a lock entry used by list.
type listLockEntry struct {
	Source       string
	SourceURL    string
	SourceType   string
	SkillName    string
	PluginName   string
	ComputedHash string
}

// renamedLabel returns " (renamed from <name>)" for a skill installed under another name (#2722).
func renamedLabel(entry listLockEntry) string {
	if entry.SkillName == "" {
		return ""
	}
	return fmt.Sprintf(" %s(renamed from %s)%s", ansiDim, SanitizeMetadata(entry.SkillName), ansiReset)
}

// ListJSONEntry is one element of `skl list --json` output.
type ListJSONEntry struct {
	Name        string   `json:"name"`
	Path        *string  `json:"path"`
	Scope       string   `json:"scope"`
	Agents      []string `json:"agents"`
	Source      *string  `json:"source"`
	SourceURL   *string  `json:"sourceUrl"`
	SourceType  *string  `json:"sourceType"`
	RenamedFrom *string  `json:"renamedFrom"`
	Status      string   `json:"status"`
}

func strPtr(s string) *string { return &s }

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func agentDisplayNames(list []AgentType) []string {
	names := make([]string, 0, len(list))
	for _, a := range list {
		if a == AgentUniversal {
			continue
		}
		if cfg, ok := Agents[a]; ok && cfg.DisplayName != "" {
			names = append(names, cfg.DisplayName)
		} else {
			names = append(names, string(a))
		}
	}
	return names
}

func padRight(s string, n int) string {
	if l := len([]rune(s)); l < n {
		return s + strings.Repeat(" ", n-l)
	}
	return s
}

func titleCaseKebab(s string) string {
	parts := strings.Split(s, "-")
	for i, p := range parts {
		if p != "" {
			r := []rune(p)
			parts[i] = strings.ToUpper(string(r[0])) + string(r[1:])
		}
	}
	return strings.Join(parts, " ")
}

// RunList implements `skl list`, returning the process exit code.
func RunList(args []string, cwd string) int {
	return runList(args, cwd, os.Stdout, os.Stderr)
}

func runList(args []string, cwd string, stdout, stderr io.Writer) int {
	RefreshColors(args...)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	opts, parseErrs := parseListOptionsWithErrors(args)
	opts.Cwd = cwd
	if len(parseErrs) > 0 {
		for _, e := range parseErrs {
			fmt.Fprintln(stderr, FormatError(e))
		}
		return 1
	}

	if len(opts.AgentFilter) > 0 {
		if invalid := invalidAgentNames(opts.AgentFilter); len(invalid) > 0 {
			fmt.Fprintln(stdout, FormatError(ErrInvalidAgents(invalid, sortedAgentKeys())))
			return 1
		}
	}

	installed, err := ListInstalledSkills(opts)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	locked := map[string]listLockEntry{}
	var lockKeys []string
	if opts.Global {
		gl, err := ReadSkillLock()
		if err != nil {
			if !IsDiagnostic(err, CodeInvalidGlobalLock) {
				fmt.Fprintf(stderr, "Error: %v\n", err)
				return 1
			}
			fmt.Fprintf(stderr, "%sWarning: %s%s\n", ansiYellow, FormatError(err), ansiReset)
		}
		for k, e := range gl.Skills {
			locked[k] = listLockEntry{Source: e.Source, SourceURL: e.SourceUrl, SourceType: e.SourceType, SkillName: e.SkillName, PluginName: e.PluginName}
			lockKeys = append(lockKeys, k)
		}
	} else {
		ll, err := ReadLocalLock(cwd)
		if err != nil {
			if !IsDiagnostic(err, "SKILLS_INVALID_LOCAL_LOCK") {
				fmt.Fprintf(stderr, "Error: %v\n", err)
				return 1
			}
			fmt.Fprintf(stderr, "%sWarning: %s%s\n", ansiYellow, FormatError(err), ansiReset)
		}
		for k, e := range ll.Skills {
			// Project lock entries carry no plugin name (upstream local-lock schema).
			locked[k] = listLockEntry{Source: e.Source, SourceURL: e.SourceUrl, SourceType: e.SourceType, SkillName: e.SkillName, ComputedHash: e.ComputedHash}
			lockKeys = append(lockKeys, k)
		}
	}
	sort.Strings(lockKeys)
	bySanitized := map[string]listLockEntry{}
	for _, k := range lockKeys {
		bySanitized[SanitizeName(k)] = locked[k]
	}
	getLock := func(name string) (listLockEntry, bool) {
		if e, ok := locked[name]; ok {
			return e, true
		}
		e, ok := bySanitized[SanitizeName(name)]
		return e, ok
	}

	installedNames := map[string]bool{}
	for _, s := range installed {
		installedNames[SanitizeName(s.Name)] = true
	}
	var missing []string
	if len(opts.AgentFilter) == 0 {
		for _, k := range lockKeys {
			if !installedNames[SanitizeName(k)] {
				missing = append(missing, k)
			}
		}
	}

	modifiedNames := map[string]bool{}
	if !opts.Global && len(installed) > 0 {
		type checkItem struct {
			name  string
			dir   string
			entry LocalSkillLockEntry
		}
		checks := make([]checkItem, 0, len(installed))
		for _, s := range installed {
			e, ok := getLock(s.Name)
			if !ok {
				continue
			}
			checks = append(checks, checkItem{
				name:  s.Name,
				dir:   s.CanonicalPath,
				entry: LocalSkillLockEntry{Source: e.Source, SourceType: e.SourceType, ComputedHash: e.ComputedHash},
			})
		}
		isMod := make([]bool, len(checks))
		if len(checks) > 1 {
			fpMapConcurrent(len(checks), localIOConcurrency(len(checks)), func(i int) {
				isMod[i] = GetLockedSkillState(checks[i].name, checks[i].entry, cwd, checks[i].dir) == "modified"
			})
		} else if len(checks) == 1 {
			isMod[0] = GetLockedSkillState(checks[0].name, checks[0].entry, cwd, checks[0].dir) == "modified"
		}
		for i, mod := range isMod {
			if mod {
				modifiedNames[checks[i].name] = true
			}
		}
	}
	statusOf := func(s InstalledSkill) string {
		if _, ok := getLock(s.Name); !ok {
			return "untracked"
		}
		if modifiedNames[s.Name] {
			return "modified"
		}
		return "tracked"
	}

	scopeName := "project"
	scopeLabel := "Project"
	if opts.Global {
		scopeName, scopeLabel = "global", "Global"
	}

	if opts.JSON {
		out := make([]ListJSONEntry, 0, len(installed)+len(missing))
		for _, s := range installed {
			e, ok := getLock(s.Name)
			entry := ListJSONEntry{
				Name:   s.Name,
				Path:   strPtr(s.CanonicalPath),
				Scope:  s.Scope,
				Agents: agentDisplayNames(s.Agents),
				Status: statusOf(s),
			}
			if ok {
				entry.Source = strPtr(e.Source)
				entry.SourceURL = optStr(e.SourceURL)
				entry.SourceType = strPtr(e.SourceType)
				entry.RenamedFrom = optStr(e.SkillName)
			}
			out = append(out, entry)
		}
		for _, k := range missing {
			e := locked[k]
			out = append(out, ListJSONEntry{
				Name:        k,
				Scope:       scopeName,
				Agents:      []string{},
				Source:      strPtr(e.Source),
				SourceURL:   optStr(e.SourceURL),
				SourceType:  strPtr(e.SourceType),
				RenamedFrom: optStr(e.SkillName),
				Status:      "missing",
			})
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(stdout, string(data))
		return 0
	}

	if len(installed) == 0 && len(missing) == 0 {
		fmt.Fprintf(stdout, "%sNo %s skills found.%s\n", ansiDim, scopeName, ansiReset)
		if opts.Global {
			fmt.Fprintf(stdout, "%sTry listing project skills without -g%s\n", ansiDim, ansiReset)
		} else {
			fmt.Fprintf(stdout, "%sTry listing global skills with -g%s\n", ansiDim, ansiReset)
		}
		return 0
	}

	printGroup := func(skills []InstalledSkill, indent bool) {
		maxName, maxPath := 0, 0
		for _, s := range skills {
			if l := len([]rune(SanitizeMetadata(s.Name))); l > maxName {
				maxName = l
			}
			if l := len([]rune(ShortenPath(s.CanonicalPath, cwd))); l > maxPath {
				maxPath = l
			}
		}
		prefix := ""
		if indent {
			prefix = "  "
		}
		for _, s := range skills {
			names := agentDisplayNames(s.Agents)
			agentInfo := ansiYellow + "not linked" + ansiReset
			if len(names) > 0 {
				agentInfo = formatList(names, 5)
			}
			sourceLabel := ansiYellow + "untracked" + ansiReset
			if e, ok := getLock(s.Name); ok && e.Source != "" {
				sourceLabel = SanitizeMetadata(e.Source) + renamedLabel(e)
			}
			stateLabel := ""
			if statusOf(s) == "modified" {
				stateLabel = fmt.Sprintf("  %smodified%s %s(differs from the lock)%s", ansiYellow, ansiReset, ansiDim, ansiReset)
			}
			fmt.Fprintf(stdout, "%s%s%s%s %s%s%s\n", prefix, ansiCyan, padRight(SanitizeMetadata(s.Name), maxName), ansiReset,
				ansiDim, padRight(ShortenPath(s.CanonicalPath, cwd), maxPath), ansiReset)
			fmt.Fprintf(stdout, "%s  %sAgents:%s %s  %sSource:%s %s%s\n", prefix, ansiDim, ansiReset, agentInfo, ansiDim, ansiReset, sourceLabel, stateLabel)
		}
		fmt.Fprintln(stdout)
	}

	fmt.Fprintf(stdout, "%s%s Skills%s\n\n", ansiBold, scopeLabel, ansiReset)

	groups := map[string][]InstalledSkill{}
	var ungrouped []InstalledSkill
	for _, s := range installed {
		if e, ok := getLock(s.Name); ok && e.PluginName != "" {
			groups[e.PluginName] = append(groups[e.PluginName], s)
		} else {
			ungrouped = append(ungrouped, s)
		}
	}
	if len(groups) > 0 {
		names := make([]string, 0, len(groups))
		for g := range groups {
			names = append(names, g)
		}
		sort.Strings(names)
		for _, g := range names {
			fmt.Fprintf(stdout, "%s%s%s\n", ansiBold, titleCaseKebab(g), ansiReset)
			printGroup(groups[g], true)
		}
		if len(ungrouped) > 0 {
			fmt.Fprintf(stdout, "%sGeneral%s\n", ansiBold, ansiReset)
			printGroup(ungrouped, true)
		}
	} else if len(installed) > 0 {
		printGroup(installed, false)
	}

	if len(missing) > 0 {
		fmt.Fprintf(stdout, "%sMissing%s %s(in the lock file, not on disk)%s\n", ansiBold, ansiReset, ansiDim, ansiReset)
		for _, k := range missing {
			fmt.Fprintf(stdout, "  %s%s%s  %sSource:%s %s%s\n", ansiCyan, SanitizeMetadata(k), ansiReset, ansiDim, ansiReset, SanitizeMetadata(locked[k].Source), renamedLabel(locked[k]))
		}
		fmt.Fprintln(stdout)
	}
	return 0
}
