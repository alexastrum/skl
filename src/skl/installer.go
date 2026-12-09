package skl

// installer.go ports upstream src/installer.ts: confined skill copies, canonical
// directory + relative symlink installs, copy installs, and install path helpers.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// SkipReasonMissingAgentProjectDirectory is reported when a project install skips an
// agent-specific symlink because the agent's project root (e.g. .windsurf/) does not exist.
const SkipReasonMissingAgentProjectDirectory = "missing-agent-project-directory"

// InstallOptions controls where and how a skill is materialized for one agent.
type InstallOptions struct {
	Global bool
	Cwd    string
	// Mode defaults to InstallModeSymlink when empty.
	Mode InstallMode
	// EveSubagent targets agent/subagents/<name>/skills for the eve agent.
	EveSubagent string
	// CreateMissingAgentRoot creates a missing agent-specific project root because the
	// user explicitly selected this agent.
	CreateMissingAgentRoot bool
	Verbose                bool
}

// InstallResult reports the outcome of installing one skill for one agent.
type InstallResult struct {
	Success       bool
	Path          string
	CanonicalPath string
	Mode          InstallMode
	SymlinkFailed bool
	Skipped       bool
	SkipReason    string
	Error         string
}

// InstallFile is one file of a skill that is installed from memory (blob snapshot,
// well-known index, or archive entries) rather than copied from a directory on disk.
type InstallFile struct {
	Path     string
	Contents []byte
}

// InstallTarget is one installation destination: an agent, optionally scoped to an Eve subagent.
type InstallTarget struct {
	Agent       AgentType
	EveSubagent string
}

// AgentInstallResult pairs an install target with its result.
type AgentInstallResult struct {
	Agent       AgentType
	EveSubagent string
	Result      InstallResult
}

var (
	excludedCopyFiles = map[string]bool{"metadata.json": true}
	excludedCopyDirs  = map[string]bool{".git": true, "__pycache__": true, "__pypackages__": true}
)

func isExcludedEntry(name string, isDir bool) bool {
	if isDir {
		return excludedCopyDirs[name]
	}
	return excludedCopyFiles[name]
}

// isExcludedInstallPath applies isExcludedEntry to every segment of a relative path,
// so in-memory installs drop the same files CopySkillDirectory skips.
func isExcludedInstallPath(rel string) bool {
	n := len(rel)
	i := 0
	for i < n {
		for i < n && (rel[i] == '/' || rel[i] == '\\') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && rel[i] != '/' && rel[i] != '\\' {
			i++
		}
		seg := rel[start:i]
		// Check whether another non-empty segment follows (making seg a directory).
		j := i
		for j < n && (rel[j] == '/' || rel[j] == '\\') {
			j++
		}
		if isExcludedEntry(seg, j < n) {
			return true
		}
	}
	return false
}

func installAbsClean(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// isPathSafeClean reports whether clean absolute paths base and target satisfy target == base or target inside base without allocating.
func isPathSafeClean(base, target string) bool {
	if target == base {
		return true
	}
	b := base
	for len(b) > 0 && b[len(b)-1] == filepath.Separator {
		b = b[:len(b)-1]
	}
	return len(target) > len(b) && target[len(b)] == filepath.Separator && strings.HasPrefix(target, b)
}

// isPathSafe reports whether targetPath equals basePath or lives inside it.
func isPathSafe(basePath, targetPath string) bool {
	return isPathSafeClean(installAbsClean(basePath), installAbsClean(targetPath))
}

// resolvePathThroughSymlinksCached resolves symlinks in clean (an absolute clean path)
// or its deepest existing ancestor, rejoining any non-existent trailing segments.
func resolvePathThroughSymlinksCached(clean string, batch *installSkillBatch) string {
	cur := clean
	var tail []string
	for {
		if real, ok := batch.evalDir(cur); ok {
			out := installAbsClean(real)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func resolvePathThroughSymlinks(p string) string {
	return resolvePathThroughSymlinksCached(installAbsClean(p), nil)
}

// resolveParentThroughSymlinksCached resolves symlinks in clean's ancestor chain while
// keeping clean's final path component intact, so a leaf symlink targeting src can still
// be replaced without matching src, whereas a symlinked parent directory aliasing src is caught.
func resolveParentThroughSymlinksCached(clean string, batch *installSkillBatch) string {
	parent := filepath.Dir(clean)
	if parent == clean {
		return clean
	}
	return filepath.Join(resolvePathThroughSymlinksCached(parent, batch), filepath.Base(clean))
}

func resolveParentThroughSymlinks(p string) string {
	return resolveParentThroughSymlinksCached(installAbsClean(p), nil)
}

func sourceOverlapsDest(src, dest string) bool {
	cSrc := installAbsClean(src)
	cDest := installAbsClean(dest)
	if isPathSafeClean(cSrc, cDest) || isPathSafeClean(cDest, cSrc) {
		return true
	}
	rSrc := resolvePathThroughSymlinksCached(cSrc, nil)
	rDest := resolveParentThroughSymlinksCached(cDest, nil)
	return isPathSafeClean(rSrc, rDest) || isPathSafeClean(rDest, rSrc)
}

// PathsOverlap reports whether path a is equal to, an ancestor of, or a descendant of path b.
func PathsOverlap(a, b string) bool {
	ca := installAbsClean(a)
	cb := installAbsClean(b)
	if isPathSafeClean(ca, cb) || isPathSafeClean(cb, ca) {
		return true
	}
	ra := resolveParentThroughSymlinksCached(ca, nil)
	rb := resolveParentThroughSymlinksCached(cb, nil)
	return isPathSafeClean(ra, rb) || isPathSafeClean(rb, ra)
}

func pathsOverlap(a, b string) bool {
	return sourceOverlapsDest(a, b)
}

func agentRootSegment(skillsDir string) string {
	s := filepath.ToSlash(skillsDir)
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i]
	}
	return s
}

// ShouldSkipProjectAgentDir reports whether a project-scoped install should skip
// creating/writing a non-universal agent's project directory when that directory
// does not already exist in cwd (#2058, #2847).
func ShouldSkipProjectAgentDir(agentType AgentType, isGlobal bool, cwd string, createMissingAgentRoot bool) bool {
	return shouldSkipProjectAgentDir(agentType, isGlobal, cwd, createMissingAgentRoot, nil)
}

func shouldSkipProjectAgentDir(agentType AgentType, isGlobal bool, cwd string, createMissingAgentRoot bool, batch *installSkillBatch) bool {
	agent, ok := Agents[agentType]
	if !ok {
		return false
	}
	if isGlobal || agent.SkillsDir == ".agents/skills" || createMissingAgentRoot || agent.CreateProjectSkillsDirByDefault {
		return false
	}
	agentRoot := agentRootSegment(agent.SkillsDir)
	if batch != nil && batch.rootExists != nil {
		if exists, cached := batch.rootExists[agentRoot]; cached {
			return !exists
		}
		_, err := os.Stat(filepath.Join(cwd, agentRoot))
		exists := err == nil
		batch.rootExists[agentRoot] = exists
		return !exists
	}
	_, err := os.Stat(filepath.Join(cwd, agentRoot))
	return err != nil
}

func installCwd(cwd string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return cwd
}

type canonicalKey struct {
	dir   string
	mode  InstallMode
	isEve bool
}

// installSkillBatch caches per-batch path lookups and tracks canonical skill directories
// already materialized during a multi-agent install so a symlink-mode install across N
// agents copies the canonical directory once instead of N times.
type installSkillBatch struct {
	cwd            string
	absCwd         string
	global         bool
	canonicalBase  string
	canonicalReady map[canonicalKey]bool
	rootExists     map[string]bool
	evalDirCache   map[string]string
}

func newInstallSkillBatch(global bool, cwd, canonicalBase string, rootSeed map[string]bool) *installSkillBatch {
	return newInstallSkillBatchShared(global, cwd, canonicalBase, rootSeed, false)
}

func newInstallSkillBatchShared(global bool, cwd, canonicalBase string, rootSeed map[string]bool, shareRoots bool) *installSkillBatch {
	cwd = installCwd(cwd)
	if canonicalBase == "" {
		canonicalBase = GetCanonicalSkillsDir(global, cwd)
	}
	var roots map[string]bool
	if shareRoots && rootSeed != nil {
		roots = rootSeed
	} else {
		roots = make(map[string]bool, len(rootSeed)+8)
		for k, v := range rootSeed {
			roots[k] = v
		}
	}
	return &installSkillBatch{
		cwd:            cwd,
		absCwd:         installAbsClean(cwd),
		global:         global,
		canonicalBase:  canonicalBase,
		canonicalReady: make(map[canonicalKey]bool, 2),
		rootExists:     roots,
		evalDirCache:   make(map[string]string, 8),
	}
}

func (b *installSkillBatch) evalDir(dir string) (string, bool) {
	if b != nil && b.evalDirCache != nil {
		if realDir, ok := b.evalDirCache[dir]; ok {
			return realDir, true
		}
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	if b != nil && b.evalDirCache != nil {
		b.evalDirCache[dir] = realDir
	}
	return realDir, true
}

func (b *installSkillBatch) invalidateRoot(agentType AgentType) {
	if b == nil || b.rootExists == nil {
		return
	}
	if cfg, ok := Agents[agentType]; ok {
		delete(b.rootExists, agentRootSegment(cfg.SkillsDir))
	}
}

func (b *installSkillBatch) markCreatedPath(absPath string) {
	if b == nil || b.rootExists == nil || b.global {
		return
	}
	if absPath == b.absCwd || !isPathSafeClean(b.absCwd, absPath) {
		return
	}
	rest := absPath[len(b.absCwd):]
	for len(rest) > 0 && rest[0] == filepath.Separator {
		rest = rest[1:]
	}
	if rest == "" {
		return
	}
	root := agentRootSegment(rest)
	if strings.IndexByte(rest, '/') >= 0 || (filepath.Separator != '/' && strings.IndexByte(rest, filepath.Separator) >= 0) {
		b.rootExists[root] = true
	} else {
		delete(b.rootExists, root)
	}
}

func agentBaseDirWithCanonical(agentType AgentType, global bool, cwd, eveSubagent, canonicalBase string) string {
	if agentType == AgentUniversal {
		return canonicalBase
	}
	if global {
		if ReadsCanonicalGlobally(agentType) {
			return canonicalBase
		}
	} else if IsUniversalAgent(agentType) {
		return canonicalBase
	}
	if agentType == "eve" && eveSubagent != "" {
		return GetEveSubagentSkillsDir(eveSubagent, cwd)
	}
	agent, ok := Agents[agentType]
	if !ok {
		return ""
	}
	if global {
		if agent.GlobalSkillsDir == "" {
			home, _ := os.UserHomeDir()
			return filepath.Join(home, agent.SkillsDir)
		}
		return ResolvePath(agent.GlobalSkillsDir, cwd)
	}
	return filepath.Join(installCwd(cwd), agent.SkillsDir)
}

// GetAgentBaseDir returns the directory an agent reads skills from. Universal agents use
// the canonical .agents/skills directory for project installs; for global installs only
// agents that read ~/.agents/skills (GlobalReadsCanonical) use it, so Antigravity resolves
// to ~/.gemini/config/skills (#2566).
func GetAgentBaseDir(agentType AgentType, global bool, cwd string, eveSubagent string) string {
	// skl's "universal" pseudo-agent always means the canonical directory.
	if agentType == AgentUniversal {
		return GetCanonicalSkillsDir(global, cwd)
	}
	if global {
		if ReadsCanonicalGlobally(agentType) {
			return GetCanonicalSkillsDir(true, cwd)
		}
	} else if IsUniversalAgent(agentType) {
		return GetCanonicalSkillsDir(false, cwd)
	}

	// Eve subagents are project scoped; the global flag does not apply.
	if agentType == "eve" && eveSubagent != "" {
		return GetEveSubagentSkillsDir(eveSubagent, cwd)
	}

	agent, ok := Agents[agentType]
	if !ok {
		return ""
	}
	if global {
		if agent.GlobalSkillsDir == "" {
			home, _ := os.UserHomeDir()
			return filepath.Join(home, agent.SkillsDir)
		}
		return ResolvePath(agent.GlobalSkillsDir, cwd)
	}
	return filepath.Join(installCwd(cwd), agent.SkillsDir)
}

// GetInstallPath returns the agent-specific install path for a skill name.
func GetInstallPath(skillName string, agentType AgentType, global bool, cwd string) string {
	return filepath.Join(GetAgentBaseDir(agentType, global, cwd, ""), SanitizeName(skillName))
}

// GetTargetInstallPath returns the install path for an InstallTarget (including Eve subagents).
func GetTargetInstallPath(skillName string, target InstallTarget, global bool, cwd string) string {
	return filepath.Join(GetAgentBaseDir(target.Agent, global, cwd, target.EveSubagent), SanitizeName(skillName))
}

// GetCanonicalPath returns the canonical .agents/skills/<skill> path.
func GetCanonicalPath(skillName string, global bool, cwd string) string {
	return filepath.Join(GetCanonicalSkillsDir(global, cwd), SanitizeName(skillName))
}

// IsSkillInstalled reports whether skillName exists in the agent's skills directory.
func IsSkillInstalled(skillName string, agentType AgentType, global bool, cwd string, eveSubagent string) bool {
	agent, ok := Agents[agentType]
	if !ok {
		return false
	}
	if global && agent.GlobalSkillsDir == "" {
		return false
	}
	base := GetAgentBaseDir(agentType, global, cwd, eveSubagent)
	skillDir := filepath.Join(base, SanitizeName(skillName))
	if !isPathSafe(base, skillDir) {
		return false
	}
	_, err := os.Stat(skillDir)
	return err == nil
}

func findCategoryDirSkillsFromLstat(targetPath string, st os.FileInfo) []string {
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(targetPath, "SKILL.md")); err == nil {
		return nil
	}
	entries, err := os.ReadDir(targetPath)
	if err != nil {
		return nil
	}
	var skills []string
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(targetPath, entry.Name(), "SKILL.md")); err == nil {
			skills = append(skills, entry.Name())
		}
	}
	return skills
}

// FindCategoryDirSkills checks whether targetPath is a category directory: a real
// directory without its own SKILL.md whose immediate subdirectories contain SKILL.md (#2723).
// Returns the nested skill subdirectory names, or nil if targetPath is safe to replace.
func FindCategoryDirSkills(targetPath string) []string {
	st, err := os.Lstat(targetPath)
	if err != nil {
		return nil
	}
	return findCategoryDirSkillsFromLstat(targetPath, st)
}

func assertNotCategoryDir(targetPath string) error {
	if skills := FindCategoryDirSkills(targetPath); len(skills) > 0 {
		return ErrCategoryDirConflict(targetPath, skills)
	}
	return nil
}

func cleanAndCreateDirectory(path string) error {
	if st, err := os.Lstat(path); err == nil {
		if skills := findCategoryDirSkillsFromLstat(path, st); len(skills) > 0 {
			return ErrCategoryDirConflict(path, skills)
		}
		_ = os.RemoveAll(path)
	}
	return os.MkdirAll(path, 0o755)
}

// resolveParentSymlinks resolves the parent directory through symlinks while keeping the
// final path component, so ~/.claude/skills -> ~/.agents/skills aliases compare equal (#293).
func resolveParentSymlinks(p string) string {
	resolved := installAbsClean(p)
	dir := filepath.Dir(resolved)
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(realDir, filepath.Base(resolved))
	}
	return resolved
}

func installEvalOr(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// createSymlink links linkPath to target using a relative link (a directory junction
// with an absolute target on Windows when symlinks are unavailable). It returns false
// when the caller must fall back to copying.
func createSymlink(target, linkPath string) (bool, error) {
	return createSymlinkWithBatch(target, linkPath, nil)
}

func createSymlinkWithBatch(target, linkPath string, batch *installSkillBatch) (bool, error) {
	resolvedTarget := installAbsClean(target)
	resolvedLinkPath := installAbsClean(linkPath)
	if resolvedTarget == resolvedLinkPath {
		return true, nil
	}

	targetDir := filepath.Dir(resolvedTarget)
	parentResolvedTarget := resolvedTarget
	if realTargetDir, ok := batch.evalDir(targetDir); ok {
		parentResolvedTarget = filepath.Join(realTargetDir, filepath.Base(resolvedTarget))
	}

	linkDir := filepath.Dir(resolvedLinkPath)
	realLinkDir, linkDirExists := batch.evalDir(linkDir)
	if linkDirExists {
		if parentResolvedTarget == filepath.Join(realLinkDir, filepath.Base(resolvedLinkPath)) {
			return true, nil
		}
		if info, err := os.Lstat(resolvedLinkPath); err == nil {
			if installEvalOr(resolvedTarget) == installEvalOr(resolvedLinkPath) {
				return true, nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				// A link that already resolves to target returned above, so this one points
				// elsewhere or nowhere (#2283).
				if err := os.Remove(resolvedLinkPath); err != nil {
					return false, nil
				}
			} else {
				if skills := findCategoryDirSkillsFromLstat(resolvedLinkPath, info); len(skills) > 0 {
					return false, ErrCategoryDirConflict(linkPath, skills)
				}
				if err := os.RemoveAll(resolvedLinkPath); err != nil {
					return false, nil
				}
			}
		}
	} else {
		if parentResolvedTarget == resolvedLinkPath {
			return true, nil
		}
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			return false, nil
		}
		// A relative link is resolved from the directory it physically lives in, so compute it
		// from the fully resolved linkDir. linkDir can itself be a symlink, e.g. ~/.claude/skills
		// pointing into a dotfiles repo (#2283).
		if rd, ok := batch.evalDir(linkDir); ok {
			realLinkDir = rd
		} else {
			realLinkDir = linkDir
		}
	}

	// Resolve only the target's parents: when the target is itself a link (link mode,
	// sync), the agent link must point at it, not at whatever it points to.
	rel, err := filepath.Rel(realLinkDir, parentResolvedTarget)
	if err != nil {
		rel = resolvedTarget
	}

	if runtime.GOOS == "windows" {
		if err := os.Symlink(resolvedTarget, linkPath); err == nil {
			return true, nil
		}
		// No Developer Mode: fall back to a directory junction, created through the
		// Win32 API (never through cmd.exe, which would interpret path metacharacters).
		return createJunction(linkPath, resolvedTarget) == nil, nil
	}
	return os.Symlink(rel, linkPath) == nil, nil
}

func installWarnf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "⚠ "+format+"\n", args...)
}

// CopySkillDirectory recursively copies a skill directory, dereferencing symlinks so the
// installed copy is self-contained. Symlinks whose real target escapes the skill root are
// skipped (#2652), broken links are skipped, directory cycles are cut, executable modes
// are preserved, and metadata.json/.git/__pycache__/__pypackages__ are excluded.
func CopySkillDirectory(src, dest string, agentType AgentType, verbose bool) error {
	return copySkillDirectoryRoot(src, dest, agentType, verbose, false)
}

func copySkillDirectoryRoot(src, dest string, agentType AgentType, verbose bool, destFresh bool) error {
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	realSrc = installAbsClean(realSrc)
	ancestors := make(map[string]bool, 4)
	return copySkillDirectory(src, realSrc, dest, agentType, verbose, realSrc, ancestors, destFresh)
}

func copySkillDirectory(src, realSrc, dest string, agentType AgentType, verbose bool, root string, ancestors map[string]bool, destFresh bool) error {
	if ancestors[realSrc] {
		installWarnf("Skipping symlink that creates a directory cycle: %s", src)
		return nil
	}
	ancestors[realSrc] = true
	defer delete(ancestors, realSrc)

	if destFresh {
		if err := os.Mkdir(dest, 0o755); err != nil && !os.IsExist(err) {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
		}
	} else if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	if verbose {
		fmt.Printf("📂 Created folder: %s\n", dest)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		typ := entry.Type()
		isDir := typ.IsDir()
		srcPath := filepath.Join(src, name)
		destPath := filepath.Join(dest, name)
		childReal := ""

		if typ&os.ModeSymlink != 0 {
			realTarget, err := filepath.EvalSymlinks(srcPath)
			if err != nil {
				installWarnf("Skipping broken symlink: %s", srcPath)
				continue
			}
			realTarget = installAbsClean(realTarget)
			if !isWithinRoot(root, realTarget) {
				installWarnf("Skipping symlink that points outside the skill directory: %s", srcPath)
				continue
			}
			info, err := os.Stat(realTarget)
			if err != nil {
				installWarnf("Skipping broken symlink: %s", srcPath)
				continue
			}
			isDir = info.IsDir()
			if !isDir && !info.Mode().IsRegular() {
				continue
			}
			if isExcludedEntry(name, isDir) {
				continue
			}
			childReal = realTarget
		} else {
			if isExcludedEntry(name, isDir) {
				continue
			}
			if isDir {
				childReal = filepath.Join(realSrc, name)
			} else if !typ.IsRegular() {
				continue
			}
		}

		if isDir {
			if err := copySkillDirectory(srcPath, childReal, destPath, agentType, verbose, root, ancestors, destFresh); err != nil {
				return err
			}
			continue
		}

		if agentType == "eve" && strings.EqualFold(name, "skill.md") {
			raw, err := os.ReadFile(srcPath)
			if err != nil {
				return err
			}
			if !destFresh {
				if li, err := os.Lstat(destPath); err == nil && li.Mode()&os.ModeSymlink != 0 {
					_ = os.Remove(destPath)
				}
			}
			if err := os.WriteFile(destPath, []byte(stripIgnoredEveFrontmatter(string(raw))), 0o644); err != nil {
				return err
			}
			continue
		}

		if err := copyRegularFile(srcPath, destPath, verbose, destFresh); err != nil {
			return err
		}
	}
	return nil
}

func isWithinRoot(root, target string) bool {
	return isPathSafeClean(root, target)
}

// copyRegularFile copies the (dereferenced) contents of src to dest and preserves its
// permission bits so executable scripts stay executable.
func copyRegularFile(src, dest string, verbose bool, destFresh bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !destFresh {
		// Replace any existing link at dest instead of writing through it.
		if li, err := os.Lstat(dest); err == nil && li.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(dest)
		}
	}
	perm := info.Mode().Perm()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(perm); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if verbose {
		fmt.Printf("📄 Created file: %s (%s)\n", dest, formatSize(info.Size()))
	}
	return nil
}

func formatSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024.0)
}

// stripIgnoredEveFrontmatter keeps only the frontmatter keys Eve understands.
func stripIgnoredEveFrontmatter(raw string) string {
	data, content, err := ParseFrontmatter(raw)
	if err != nil {
		return raw
	}
	body := strings.TrimPrefix(strings.TrimPrefix(content, "\r\n"), "\n")

	root := &yaml.Node{Kind: yaml.MappingNode}
	add := func(key string, value interface{}) {
		var v yaml.Node
		if err := v.Encode(value); err != nil {
			return
		}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &v)
	}
	if s, ok := data["name"].(string); ok {
		add("name", s)
	}
	if s, ok := data["description"].(string); ok {
		add("description", s)
	}
	if s, ok := data["license"].(string); ok {
		add("license", s)
	}
	if v, ok := data["compatibility"]; ok && v != nil {
		add("compatibility", v)
	}
	switch v := data["version"].(type) {
	case string, int, int64, float64, uint64:
		add("version", v)
	}
	if m, ok := data["metadata"].(map[string]interface{}); ok {
		add("metadata", m)
	}
	if len(root.Content) == 0 {
		return body
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return raw
	}
	_ = enc.Close()
	return "---\n" + strings.TrimRight(buf.String(), "\n\r\t ") + "\n---\n" + body
}

func unsupportedGlobalResult(agent AgentConfig, mode InstallMode) InstallResult {
	return InstallResult{
		Success: false,
		Mode:    mode,
		Error:   fmt.Sprintf("%s does not support global skill installation", agent.DisplayName),
	}
}

func traversalResult(path string, mode InstallMode) InstallResult {
	return InstallResult{Success: false, Path: path, Mode: mode, Error: "Invalid skill name: potential path traversal detected"}
}

func failResult(path string, mode InstallMode, err error) InstallResult {
	return InstallResult{Success: false, Path: path, Mode: mode, Error: err.Error()}
}

func installModeOrDefault(m InstallMode) InstallMode {
	if m == "" {
		return InstallModeSymlink
	}
	return m
}

func canonicalBaseFor(agentType AgentType, mode InstallMode, opts InstallOptions, cwd string) string {
	if agentType == "eve" && mode == InstallModeSymlink {
		return GetAgentBaseDir(agentType, opts.Global, cwd, opts.EveSubagent)
	}
	return GetCanonicalSkillsDir(opts.Global, cwd)
}

// InstallSkillForAgent installs a skill directory (skill.Path) for one agent. In symlink
// mode the skill is copied to the canonical directory and the agent directory becomes a
// relative symlink to it; in copy mode it is copied straight into the agent directory; in
// link mode the canonical directory links to the source itself.
func InstallSkillForAgent(skill Skill, agentType AgentType, opts InstallOptions) InstallResult {
	return installSkillForAgentWithBatch(skill, agentType, opts, nil)
}

func installSkillForAgentWithBatch(skill Skill, agentType AgentType, opts InstallOptions, batch *installSkillBatch) InstallResult {
	mode := installModeOrDefault(opts.Mode)
	agent, ok := Agents[agentType]
	if !ok {
		return InstallResult{Success: false, Mode: mode, Error: fmt.Sprintf("unknown agent type: %s", agentType)}
	}
	if opts.Global && agent.GlobalSkillsDir == "" {
		return unsupportedGlobalResult(agent, mode)
	}
	var cwd, sharedCanonical string
	if batch != nil {
		cwd = batch.cwd
		sharedCanonical = batch.canonicalBase
	} else {
		cwd = installCwd(opts.Cwd)
		sharedCanonical = GetCanonicalSkillsDir(opts.Global, cwd)
	}

	rawName := skill.Name
	if rawName == "" {
		rawName = filepath.Base(skill.Path)
	}
	skillName := SanitizeName(rawName)

	agentBase := agentBaseDirWithCanonical(agentType, opts.Global, cwd, opts.EveSubagent, sharedCanonical)
	canonicalBase := sharedCanonical
	if agentType == "eve" && mode == InstallModeSymlink {
		canonicalBase = agentBase
	}
	canonicalDir := filepath.Join(canonicalBase, skillName)
	agentDir := filepath.Join(agentBase, skillName)

	absCanonBase := installAbsClean(canonicalBase)
	absCanonical := installAbsClean(canonicalDir)
	absAgentBase := installAbsClean(agentBase)
	absAgent := installAbsClean(agentDir)
	absSkill := installAbsClean(skill.Path)

	if !isPathSafeClean(absCanonBase, absCanonical) || !isPathSafeClean(absAgentBase, absAgent) {
		return traversalResult(agentDir, mode)
	}

	// Never install onto (or inside) the source directory, e.g. `skl add ./skills --all`
	// targeting OpenClaw's project "skills" dir would otherwise delete the source.
	if isPathSafeClean(absSkill, absAgent) || isPathSafeClean(absAgent, absSkill) {
		return InstallResult{Success: true, Path: agentDir, Mode: mode, Skipped: true}
	}
	rSkill := resolvePathThroughSymlinksCached(absSkill, batch)
	rAgent := resolveParentThroughSymlinksCached(absAgent, batch)
	if isPathSafeClean(rSkill, rAgent) || isPathSafeClean(rAgent, rSkill) {
		return InstallResult{Success: true, Path: agentDir, Mode: mode, Skipped: true}
	}

	if mode == InstallModeCopy {
		// Same rule as symlink mode below: don't create a project directory for an
		// agent the project doesn't use (#2058, #2847).
		if shouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot, batch) {
			return InstallResult{
				Success:    true,
				Path:       agentDir,
				Mode:       InstallModeCopy,
				Skipped:    true,
				SkipReason: SkipReasonMissingAgentProjectDirectory,
			}
		}
		if opts.CreateMissingAgentRoot && batch != nil {
			batch.invalidateRoot(agentType)
		}
		if err := cleanAndCreateDirectory(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
		if err := copySkillDirectoryRoot(skill.Path, agentDir, agentType, opts.Verbose, true); err != nil {
			return failResult(agentDir, mode, err)
		}
		return InstallResult{Success: true, Path: agentDir, Mode: InstallModeCopy}
	}

	rCanonical := resolveParentThroughSymlinksCached(absCanonical, batch)
	sourceIsCanonical := absSkill == absCanonical || rSkill == rCanonical
	if !sourceIsCanonical && (isPathSafeClean(absSkill, absCanonical) || isPathSafeClean(absCanonical, absSkill) || isPathSafeClean(rSkill, rCanonical) || isPathSafeClean(rCanonical, rSkill)) {
		return InstallResult{Success: true, Path: canonicalDir, CanonicalPath: canonicalDir, Mode: mode, Skipped: true}
	}
	skipProject := shouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot, batch)
	readsCanonGlobal := opts.Global && ReadsCanonicalGlobally(agentType)
	linksAgentDir := !readsCanonGlobal && !skipProject

	ck := canonicalKey{dir: absCanonical, mode: mode, isEve: agentType == "eve"}
	alreadyMaterialized := batch != nil && batch.canonicalReady[ck]

	if !sourceIsCanonical && !alreadyMaterialized {
		if err := assertNotCategoryDir(canonicalDir); err != nil {
			return failResult(agentDir, mode, err)
		}
	}
	if linksAgentDir && !(alreadyMaterialized && absAgent == absCanonical) {
		if err := assertNotCategoryDir(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
	}
	materializedNow := false
	if !sourceIsCanonical && !alreadyMaterialized {
		if mode == InstallModeLink {
			linked, err := createSymlinkWithBatch(skill.Path, canonicalDir, batch)
			if err != nil {
				return failResult(agentDir, mode, err)
			}
			if batch != nil {
				batch.markCreatedPath(absCanonical)
			}
			if !linked {
				if err := cleanAndCreateDirectory(canonicalDir); err != nil {
					return failResult(agentDir, mode, err)
				}
				if err := copySkillDirectoryRoot(skill.Path, canonicalDir, agentType, opts.Verbose, true); err != nil {
					return failResult(agentDir, mode, err)
				}
			}
		} else {
			if err := cleanAndCreateDirectory(canonicalDir); err != nil {
				return failResult(agentDir, mode, err)
			}
			if batch != nil {
				batch.markCreatedPath(absCanonical)
			}
			if err := copySkillDirectoryRoot(skill.Path, canonicalDir, agentType, opts.Verbose, true); err != nil {
				return failResult(agentDir, mode, err)
			}
		}
		materializedNow = true
		if batch != nil {
			batch.canonicalReady[ck] = true
		}
	}

	if opts.CreateMissingAgentRoot && linksAgentDir && batch != nil {
		batch.invalidateRoot(agentType)
	}
	if skipProject && (materializedNow || batch != nil) {
		skipProject = shouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot, batch)
	}
	return linkCanonicalToAgentFast(canonicalDir, agentDir, absCanonical, absAgent, readsCanonGlobal, skipProject, mode, opts, batch, func(dir string) error {
		return copySkillDirectoryRoot(skill.Path, dir, agentType, opts.Verbose, true)
	})
}

// SetInstalledSkillName sets the frontmatter `name` of an installed skill so a renamed
// skill is invoked by its new name (#2722). path is a skill directory or Eve's flat
// <name>.md. Symlinks are left alone: they point at a copy rewritten on its own, or at
// the user's source (sync's link mode).
func SetInstalledSkillName(path, name string) error {
	stats, err := os.Lstat(path)
	if err != nil || stats.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	file := path
	if stats.IsDir() {
		file = filepath.Join(path, "SKILL.md")
	}
	fileStats, err := os.Lstat(file)
	if err != nil || !fileStats.Mode().IsRegular() {
		return nil
	}
	rawBytes, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	raw := string(rawBytes)
	renamed := SetFrontmatterName(raw, name)
	if renamed != raw {
		return os.WriteFile(file, []byte(renamed), fileStats.Mode().Perm())
	}
	return nil
}

// linkCanonicalToAgent finishes a symlink-mode install once canonicalDir is populated.
func linkCanonicalToAgent(canonicalDir, agentDir string, agentType AgentType, mode InstallMode, opts InstallOptions, cwd string, checkProjectRoot bool, materialize func(dir string) error) InstallResult {
	readsCanonGlobal := opts.Global && ReadsCanonicalGlobally(agentType)
	skipProject := checkProjectRoot && ShouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot)
	return linkCanonicalToAgentFast(canonicalDir, agentDir, installAbsClean(canonicalDir), installAbsClean(agentDir), readsCanonGlobal, skipProject, mode, opts, nil, materialize)
}

func linkCanonicalToAgentFast(canonicalDir, agentDir, absCanonical, absAgent string, readsCanonGlobal, skipProject bool, mode InstallMode, opts InstallOptions, batch *installSkillBatch, materialize func(dir string) error) InstallResult {
	// Agents that read ~/.agents/skills globally need no extra link (no duplicates in
	// e.g. ~/.copilot/skills).
	if readsCanonGlobal {
		return InstallResult{Success: true, Path: canonicalDir, CanonicalPath: canonicalDir, Mode: mode}
	}
	if skipProject {
		return InstallResult{
			Success: true, Path: canonicalDir, CanonicalPath: canonicalDir, Mode: mode,
			Skipped: true, SkipReason: SkipReasonMissingAgentProjectDirectory,
		}
	}
	if absCanonical == absAgent {
		return InstallResult{Success: true, Path: agentDir, CanonicalPath: canonicalDir, Mode: mode}
	}
	linked, err := createSymlinkWithBatch(canonicalDir, agentDir, batch)
	if err != nil {
		return failResult(agentDir, mode, err)
	}
	if !linked {
		if opts.Verbose {
			fmt.Printf("⚠️  Symlink failed, falling back to copy: %s\n", agentDir)
		}
		if err := cleanAndCreateDirectory(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
		if err := materialize(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
		return InstallResult{Success: true, Path: agentDir, CanonicalPath: canonicalDir, Mode: mode, SymlinkFailed: true}
	}
	return InstallResult{Success: true, Path: agentDir, CanonicalPath: canonicalDir, Mode: mode}
}

func writeInstallFiles(targetDir string, files []InstallFile, agentType AgentType, applyExclusions bool) error {
	for _, f := range files {
		if applyExclusions && isExcludedInstallPath(f.Path) {
			continue
		}
		full := filepath.Join(targetDir, filepath.FromSlash(f.Path))
		if !isPathSafe(targetDir, full) || installAbsClean(full) == installAbsClean(targetDir) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		contents := f.Contents
		if agentType == "eve" && strings.EqualFold(filepath.Base(f.Path), "skill.md") {
			contents = []byte(stripIgnoredEveFrontmatter(string(contents)))
		}
		if err := os.WriteFile(full, contents, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func isEvePackagedSkill(files []InstallFile) bool {
	for _, f := range files {
		if strings.EqualFold(filepath.Base(f.Path), "skill.md") {
			return true
		}
	}
	return false
}

func eveFlatSkillMarkdown(files []InstallFile) string {
	for _, f := range files {
		if strings.EqualFold(filepath.Base(f.Path), "skill.md") {
			return stripIgnoredEveFrontmatter(string(f.Contents))
		}
	}
	for _, f := range files {
		if strings.EqualFold(filepath.Ext(f.Path), ".md") {
			return stripIgnoredEveFrontmatter(string(f.Contents))
		}
	}
	return ""
}

type filesInstallKind int

const (
	filesKindWellKnown filesInstallKind = iota
	filesKindBlob
	filesKindRemote
)

func installFilesForAgent(installName string, files []InstallFile, agentType AgentType, opts InstallOptions, kind filesInstallKind) InstallResult {
	mode := installModeOrDefault(opts.Mode)
	agent, ok := Agents[agentType]
	if !ok {
		return InstallResult{Success: false, Mode: mode, Error: fmt.Sprintf("unknown agent type: %s", agentType)}
	}
	if opts.Global && agent.GlobalSkillsDir == "" {
		return unsupportedGlobalResult(agent, mode)
	}
	cwd := installCwd(opts.Cwd)
	skillName := SanitizeName(installName)
	agentBase := GetAgentBaseDir(agentType, opts.Global, cwd, opts.EveSubagent)

	if kind == filesKindBlob && agentType == "eve" && !isEvePackagedSkill(files) {
		flat := filepath.Join(agentBase, skillName+".md")
		if !isPathSafe(agentBase, flat) {
			return traversalResult(flat, mode)
		}
		if err := os.MkdirAll(agentBase, 0o755); err != nil {
			return failResult(flat, mode, err)
		}
		_ = os.RemoveAll(flat)
		if err := os.WriteFile(flat, []byte(eveFlatSkillMarkdown(files)), 0o644); err != nil {
			return failResult(flat, mode, err)
		}
		return InstallResult{Success: true, Path: flat, Mode: InstallModeCopy}
	}

	canonicalBase := canonicalBaseFor(agentType, mode, opts, cwd)
	canonicalDir := filepath.Join(canonicalBase, skillName)
	agentDir := filepath.Join(agentBase, skillName)
	if !isPathSafe(canonicalBase, canonicalDir) || !isPathSafe(agentBase, agentDir) {
		return traversalResult(agentDir, mode)
	}

	write := func(dir string) error {
		return writeInstallFiles(dir, files, agentType, kind == filesKindBlob)
	}

	if mode == InstallModeCopy {
		if kind == filesKindBlob && ShouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot) {
			return InstallResult{
				Success:    true,
				Path:       agentDir,
				Mode:       InstallModeCopy,
				Skipped:    true,
				SkipReason: SkipReasonMissingAgentProjectDirectory,
			}
		}
		if err := cleanAndCreateDirectory(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
		if err := write(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
		return InstallResult{Success: true, Path: agentDir, Mode: InstallModeCopy}
	}

	linksAgentDir := !(opts.Global && ReadsCanonicalGlobally(agentType)) &&
		!(kind == filesKindBlob && ShouldSkipProjectAgentDir(agentType, opts.Global, cwd, opts.CreateMissingAgentRoot))
	if err := assertNotCategoryDir(canonicalDir); err != nil {
		return failResult(agentDir, mode, err)
	}
	if linksAgentDir {
		if err := assertNotCategoryDir(agentDir); err != nil {
			return failResult(agentDir, mode, err)
		}
	}
	if err := cleanAndCreateDirectory(canonicalDir); err != nil {
		return failResult(agentDir, mode, err)
	}
	if err := write(canonicalDir); err != nil {
		return failResult(agentDir, mode, err)
	}
	res := linkCanonicalToAgent(canonicalDir, agentDir, agentType, InstallModeSymlink, opts, cwd, kind == filesKindBlob, write)
	return res
}

// InstallWellKnownSkillForAgent installs a multi-file skill fetched from a well-known index.
func InstallWellKnownSkillForAgent(installName string, files []InstallFile, agentType AgentType, opts InstallOptions) InstallResult {
	return installFilesForAgent(installName, files, agentType, opts, filesKindWellKnown)
}

// InstallBlobSkillForAgent installs a skill snapshot (skills.sh download API) for one agent,
// applying the same exclusions as CopySkillDirectory.
func InstallBlobSkillForAgent(installName string, files []InstallFile, agentType AgentType, opts InstallOptions) InstallResult {
	return installFilesForAgent(installName, files, agentType, opts, filesKindBlob)
}

// InstallRemoteSkillForAgent installs a single-file remote skill (SKILL.md content only).
func InstallRemoteSkillForAgent(skill RemoteSkill, agentType AgentType, opts InstallOptions) InstallResult {
	fileName := "SKILL.md"
	if agentType == "eve" {
		fileName = SanitizeName(skill.InstallName) + ".md"
	}
	return installFilesForAgent(skill.InstallName, []InstallFile{{Path: fileName, Contents: []byte(skill.Content)}}, agentType, opts, filesKindRemote)
}

// LinkSkillToAgents installs one on-disk skill for every target agent with the same options
// (used by add, update, and restore-from-lock). It returns one result per agent and an error
// summarizing failures, if any.
func LinkSkillToAgents(skill Skill, agents []AgentType, opts InstallOptions) ([]AgentInstallResult, error) {
	targets := make([]InstallTarget, 0, len(agents))
	for _, a := range agents {
		targets = append(targets, InstallTarget{Agent: a, EveSubagent: opts.EveSubagent})
	}
	return InstallSkillToTargets(skill, targets, opts)
}

func localIOConcurrency(n int) int {
	if n <= 1 {
		return 1
	}
	limit := runtime.GOMAXPROCS(0)
	if limit > 24 {
		limit = 24
	}
	if limit < 1 {
		limit = 1
	}
	if n < limit {
		return n
	}
	return limit
}

func probeProjectAgentRoots(targets []InstallTarget, global bool, cwd string) map[string]bool {
	if global {
		return nil
	}
	roots := make(map[string]bool, 16)
	for _, t := range targets {
		cfg, ok := Agents[t.Agent]
		if !ok || cfg.SkillsDir == ".agents/skills" || cfg.CreateProjectSkillsDirByDefault {
			continue
		}
		root := agentRootSegment(cfg.SkillsDir)
		if _, seen := roots[root]; seen {
			continue
		}
		_, err := os.Stat(filepath.Join(cwd, root))
		roots[root] = err == nil
	}
	return roots
}

// InstallSkillToTargets installs one on-disk skill for each target (agent + optional Eve subagent).
func InstallSkillToTargets(skill Skill, targets []InstallTarget, opts InstallOptions) ([]AgentInstallResult, error) {
	results := make([]AgentInstallResult, 0, len(targets))
	batch := newInstallSkillBatch(opts.Global, opts.Cwd, "", nil)
	var failures []string
	for _, t := range targets {
		o := opts
		o.Cwd = batch.cwd
		o.EveSubagent = t.EveSubagent
		res := installSkillForAgentWithBatch(skill, t.Agent, o, batch)
		results = append(results, AgentInstallResult{Agent: t.Agent, EveSubagent: t.EveSubagent, Result: res})
		if !res.Success {
			failures = append(failures, fmt.Sprintf("%s: %s", agentLabel(t.Agent), res.Error))
		}
	}
	if len(failures) > 0 {
		return results, errors.New(strings.Join(failures, "; "))
	}
	return results, nil
}

func agentLabel(a AgentType) string {
	if cfg, ok := Agents[a]; ok && cfg.DisplayName != "" {
		return cfg.DisplayName
	}
	return string(a)
}

// BuildInstallTargets expands agents into install targets; eve gets one target per
// requested subagent ("root" or "." means the root agent).
func BuildInstallTargets(agents []AgentType, eveSubagents []string) []InstallTarget {
	var targets []InstallTarget
	for _, a := range agents {
		if a == "eve" && len(eveSubagents) > 0 {
			for _, s := range eveSubagents {
				if s == "root" || s == "." || s == "" {
					targets = append(targets, InstallTarget{Agent: a})
				} else {
					targets = append(targets, InstallTarget{Agent: a, EveSubagent: s})
				}
			}
			continue
		}
		targets = append(targets, InstallTarget{Agent: a})
	}
	return targets
}

// DefaultInstallMode symlinks from a canonical copy only when targets span several project
// skills directories; a single directory, or Eve (which owns each (sub)agent dir), gets a
// plain copy (upstream defaultInstallMode).
func DefaultInstallMode(targets []InstallTarget) InstallMode {
	dirs := map[string]bool{}
	allEve := true
	for _, t := range targets {
		if t.Agent != "eve" {
			allEve = false
		}
		if t.EveSubagent != "" {
			dirs["eve:subagent:"+t.EveSubagent] = true
			continue
		}
		if cfg, ok := Agents[t.Agent]; ok {
			dirs[cfg.SkillsDir] = true
		} else {
			dirs[string(t.Agent)] = true
		}
	}
	if len(dirs) <= 1 || allEve {
		return InstallModeCopy
	}
	return InstallModeSymlink
}

// SkipAgentsWithoutGlobalDir drops agents without a global skills directory from a global
// install when they were not explicitly requested (#2547). If every target lacks one, the
// list is returned unchanged so the per-agent error is still reported.
func SkipAgentsWithoutGlobalDir(targets []AgentType, global bool, explicit bool, w io.Writer) []AgentType {
	if !global || explicit {
		return targets
	}
	var kept []AgentType
	var skipped []string
	for _, a := range targets {
		if cfg, ok := Agents[a]; ok && cfg.GlobalSkillsDir == "" {
			skipped = append(skipped, agentLabel(a))
			continue
		}
		kept = append(kept, a)
	}
	if len(skipped) == 0 || len(kept) == 0 {
		return targets
	}
	if w != nil {
		fmt.Fprintf(w, "Skipping %s: no global skills directory\n", strings.Join(skipped, ", "))
	}
	return kept
}

// SplitAgentsByType splits targets into agents served by the canonical directory
// ("universal") and agents that get a symlink, matching the add summary (#2271).
func SplitAgentsByType(agents []AgentType, global bool) (universal, symlinked []AgentType) {
	for _, a := range agents {
		if (global && ReadsCanonicalGlobally(a)) || (!global && IsUniversalAgent(a)) {
			universal = append(universal, a)
		} else {
			symlinked = append(symlinked, a)
		}
	}
	return universal, symlinked
}

// ---------------------------------------------------------------------------
// Legacy helpers kept for callers that predate the upstream-aligned installer.
// ---------------------------------------------------------------------------

// copyDir copies a skill directory with symlink confinement (legacy name).
func copyDir(src, dest string, verbose bool) error {
	return CopySkillDirectory(src, dest, "", verbose)
}

// installSkillForAgent is the legacy installer entry point (symlink unless opts.Copy).
func installSkillForAgent(skillName, srcPath string, agentType AgentType, opts AddOptions, cwd string) (InstallResult, error) {
	if _, ok := Agents[agentType]; !ok {
		return InstallResult{}, fmt.Errorf("unknown agent type: %s", agentType)
	}
	mode := InstallModeSymlink
	if opts.Copy {
		mode = InstallModeCopy
	}
	res := InstallSkillForAgent(Skill{Name: skillName, Path: srcPath}, agentType, InstallOptions{
		Global: opts.Global, Cwd: cwd, Mode: mode, Verbose: opts.Verbose,
	})
	return res, nil
}

func detectInstalledAgents(home, configHome, cwd string) []AgentType {
	var installed []AgentType
	for _, k := range orderedAgentTypes(Agents) {
		cfg := Agents[k]
		if cfg.DetectInstalled != nil && cfg.DetectInstalled(home, configHome, cwd) {
			installed = append(installed, k)
		}
	}
	return installed
}

func isUniversalAgent(agentType AgentType) bool {
	return IsUniversalAgent(agentType)
}

func isInteractive() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func installSortedAgentNames() []string {
	names := make([]string, 0, len(Agents))
	for k := range Agents {
		names = append(names, string(k))
	}
	sort.Strings(names)
	return names
}
