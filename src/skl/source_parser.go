package skl

// Source parsing, GitHub host resolution, and hardened git operations.
// Ports upstream src/source-parser.ts, src/github-host.ts, src/git.ts and
// the URL helpers of src/notion-test.ts.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Source types used in ParsedSource.Type and lock entries.
const (
	SourceTypeGitHub    = "github"
	SourceTypeGitLab    = "gitlab"
	SourceTypeGit       = "git"
	SourceTypeLocal     = "local"
	SourceTypeWellKnown = "well-known"
	SourceTypeDownload  = "download"
)

// ParseSourceOptions tunes ParseSource.
type ParseSourceOptions struct {
	// GitHubHost pins the shorthand host regardless of GH_HOST (e.g. from a lock entry).
	GitHubHost string
	// Cwd resolves relative local paths (defaults to os.Getwd()).
	Cwd string
}

// sourceAliases maps common shorthand to canonical sources.
var sourceAliases = map[string]string{
	"coinbase/agentWallet":      "coinbase/agentic-wallet-skills",
	"vercel-labs/vercel-skills": "vercel-labs/agent-skills",
}

var (
	spSSHGitRe         = regexp.MustCompile(`(?i)^ssh://.+\.git(?:$|[/?])`)
	spHTTPGitRe        = regexp.MustCompile(`(?i)^https?://.+\.git(?:$|[/?])`)
	spGitHubRepoPathRe = regexp.MustCompile(`^/[^/]+/[^/]+(?:\.git)?(?:/tree/[^/]+(?:/.*)?)?/?$`)
	spGitLabRepoPathRe = regexp.MustCompile(`^/.+?/[^/]+(?:\.git)?(?:/-/tree/[^/]+(?:/.*)?)?/?$`)
	spGitHubArtifactRe = regexp.MustCompile(`^/[^/]+/[^/]+/(?:archive/|raw/|releases/(?:download/|latest/download/))`)
	spGitLabArtifactRe = regexp.MustCompile(`/-/(?:archive|raw)/`)
	spSSHTreeRe        = regexp.MustCompile(`^git@([^:]+):([^/]+)/([^/]+?)(?:\.git)?/tree/([^/]+)(?:/(.+))?$`)
	spGLTreePathRe     = regexp.MustCompile(`^(https?)://([^/]+)/(.+?)/-/tree/([^/]+)/(.+)`)
	spGLTreeRe         = regexp.MustCompile(`^(https?)://([^/]+)/(.+?)/-/tree/([^/]+)$`)
	spMirroredPrefixRe = regexp.MustCompile(`(?i)^(/(?:.*?/)?(?:https?://?)?(?:www\.)?(github|gitlab)\.com)(/.*)$`)
	spMirroredGHTailRe = regexp.MustCompile(`^(/[^/]+/[^/]+?)(?:\.git)?(?:/tree/([^/]+)(?:/(.+?))?)?/?$`)
	spMirroredGLTailRe = regexp.MustCompile(`^(/[^/]+(?:/[^/]+)*?/[^/]+?)(?:\.git)?(?:/-/tree/([^/]+)(?:/(.+?))?)?/?$`)
	spGHFullNameRe     = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	spAzureVersionRe   = regexp.MustCompile(`(?i)^(?:GB|GT)(.+)$`)
)

// GetGitHubHost returns the GitHub host for shorthand sources: GH_HOST when it
// is a bare hostname, otherwise "github.com".
func GetGitHubHost() string {
	configured := strings.TrimSpace(os.Getenv("GH_HOST"))
	if configured == "" {
		return "github.com"
	}
	u, err := url.Parse("https://" + configured)
	if err != nil || u.Host == "" || u.User != nil || u.Port() != "" ||
		strings.Contains(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "github.com"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasPrefix(host, "-") {
		return "github.com"
	}
	return host
}

// IsGitHubHost reports whether host is github.com or the configured GH_HOST.
func IsGitHubHost(host string) bool {
	h := strings.ToLower(host)
	return h == "github.com" || h == GetGitHubHost()
}

// IsCommitSHA reports whether ref is a full 40-character commit SHA.
func IsCommitSHA(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		c := ref[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isVersionPinSemver(s string) bool {
	n := len(s)
	if n < 3 {
		return false
	}
	i := 0
	if s[0] == 'v' {
		i = 1
	}
	start := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == start {
		return false
	}
	dots := 0
	for i < n && s[i] == '.' {
		i++
		dStart := i
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == dStart {
			return false
		}
		dots++
	}
	if dots == 0 {
		return false
	}
	isIdent := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '.' || c == '-'
	}
	if i < n && s[i] == '-' {
		i++
		pStart := i
		for i < n && isIdent(s[i]) {
			i++
		}
		if i == pStart {
			return false
		}
	}
	if i < n && s[i] == '+' {
		i++
		bStart := i
		for i < n && isIdent(s[i]) {
			i++
		}
		if i == bStart {
			return false
		}
	}
	return i == n
}

// IsVersionPin reports whether value after owner/repo@ is a checkout pin
// (v1.2.3, 1.2, 2026.10.1, prerelease/build metadata, or a full SHA) rather
// than a skill name. A single number such as v2 stays a skill name (#2527).
func IsVersionPin(value string) bool {
	return isVersionPinSemver(value) || IsCommitSHA(value)
}

// SanitizeSubpath rejects subpaths containing ".." segments.
func SanitizeSubpath(subpath string) (string, error) {
	if !strings.Contains(subpath, "..") {
		return subpath, nil
	}
	for i := 0; i <= len(subpath); {
		j := i
		for j < len(subpath) && subpath[j] != '/' && subpath[j] != '\\' {
			j++
		}
		if subpath[i:j] == ".." {
			return "", ErrUnsafeSubpath(subpath)
		}
		i = j + 1
	}
	return subpath, nil
}

func isWindowsDrivePrefix(input string) bool {
	return len(input) >= 3 &&
		((input[0] >= 'a' && input[0] <= 'z') || (input[0] >= 'A' && input[0] <= 'Z')) &&
		input[1] == ':' && (input[2] == '/' || input[2] == '\\')
}

func isLocalSourcePath(input string) bool {
	if len(input) == 0 {
		return false
	}
	switch input[0] {
	case '/':
		return true
	case '.':
		return input == "." || input == ".." ||
			strings.HasPrefix(input, "./") || strings.HasPrefix(input, "../") ||
			strings.HasPrefix(input, `.\`) || strings.HasPrefix(input, `..\`)
	case '~':
		return input == "~" || strings.HasPrefix(input, "~/") || strings.HasPrefix(input, `~\`)
	}
	return isWindowsDrivePrefix(input) || filepath.IsAbs(input)
}

func spIsHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func decodeFragmentValue(v string) string {
	if d, err := url.PathUnescape(v); err == nil {
		return d
	}
	return v
}

// fpEncodeURIComponent mirrors JS fpEncodeURIComponent closely enough for refs
// and skill names (escapes '@', '/', '#', '%', spaces, etc.).
func fpEncodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func isSkillsShBare(s string) bool {
	return (len(s) >= 10 && strings.EqualFold(s[:10], "skills.sh/")) ||
		(len(s) >= 14 && strings.EqualFold(s[:14], "www.skills.sh/"))
}

func matchShorthandLike(s string) bool {
	slash1 := strings.IndexByte(s, '/')
	if slash1 <= 0 || slash1 == len(s)-1 {
		return false
	}
	rest := s[slash1+1:]
	if slash2 := strings.IndexByte(rest, '/'); slash2 >= 0 {
		return slash2 > 0 && slash2 < len(rest)-1
	}
	// Matches ^([^/]+)/([^/]+)(?:@(.+))?$ — notice without a second '/', [^/]+ matches
	// any non-empty remainder (including one with '@').
	return len(rest) > 0
}

func looksLikeGitSource(input string) bool {
	if strings.HasPrefix(input, "github:") || strings.HasPrefix(input, "gitlab:") || strings.HasPrefix(input, "git@") {
		return true
	}
	if len(input) >= 6 && strings.EqualFold(input[:6], "ssh://") && spSSHGitRe.MatchString(input) {
		return true
	}
	if spIsHTTPURL(input) {
		if u, err := url.Parse(input); err == nil {
			p := u.EscapedPath()
			if IsGitHubHost(u.Hostname()) {
				return spGitHubRepoPathRe.MatchString(p)
			}
			if strings.EqualFold(u.Hostname(), "gitlab.com") {
				return spGitLabRepoPathRe.MatchString(p)
			}
			if _, _, _, ok := matchMirroredRepoPath(p); ok {
				return true
			}
			segs := spNonEmptySegments(p)
			if i := spIndexOf(segs, "_git"); i >= 0 && i < len(segs)-1 {
				return true
			}
		}
		if spHTTPGitRe.MatchString(input) {
			return true
		}
	}
	if isSkillsShBare(input) {
		return false
	}
	return strings.IndexByte(input, ':') < 0 && !strings.HasPrefix(input, ".") &&
		!strings.HasPrefix(input, "/") && matchShorthandLike(input)
}

func spNonEmptySegments(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func spIndexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return -1
}

func parseFragmentRef(input string) (base, ref, skillFilter string) {
	idx := strings.IndexByte(input, '#')
	if idx < 0 {
		return input, "", ""
	}
	b := input[:idx]
	fragment := input[idx+1:]
	if fragment == "" || !looksLikeGitSource(b) {
		return input, "", ""
	}
	at := strings.IndexByte(fragment, '@')
	if at < 0 {
		return b, decodeFragmentValue(fragment), ""
	}
	if r := fragment[:at]; r != "" {
		ref = decodeFragmentValue(r)
	}
	if s := fragment[at+1:]; s != "" {
		skillFilter = decodeFragmentValue(s)
	}
	return b, ref, skillFilter
}

func appendFragmentRef(input, ref, skillFilter string) string {
	if ref == "" && skillFilter == "" {
		return input
	}
	out := input + "#"
	if ref != "" {
		out += fpEncodeURIComponent(ref)
	}
	if skillFilter != "" {
		out += "@" + fpEncodeURIComponent(skillFilter)
	}
	return out
}

func isHostedArtifactURL(input string) bool {
	if !spIsHTTPURL(input) {
		return false
	}
	u, err := url.Parse(input)
	if err != nil {
		return false
	}
	return isHostedArtifactParsed(u)
}

func isHostedArtifactParsed(u *url.URL) bool {
	host := u.Hostname()
	switch {
	case strings.EqualFold(host, "raw.githubusercontent.com"),
		strings.EqualFold(host, "codeload.github.com"),
		strings.EqualFold(host, "objects.githubusercontent.com"):
		return true
	case strings.EqualFold(host, "github.com"):
		return spGitHubArtifactRe.MatchString(u.EscapedPath())
	case strings.EqualFold(host, "gitlab.com"):
		return spGitLabArtifactRe.MatchString(u.EscapedPath())
	}
	return false
}

func isWellKnownURL(input string) bool {
	if !spIsHTTPURL(input) {
		return false
	}
	u, err := url.Parse(input)
	if err != nil {
		return false
	}
	return isWellKnownParsed(input, u)
}

func isWellKnownParsed(input string, u *url.URL) bool {
	host := u.Hostname()
	if strings.EqualFold(host, "github.com") || strings.EqualFold(host, "gitlab.com") || strings.EqualFold(host, "raw.githubusercontent.com") {
		return false
	}
	return !strings.HasSuffix(input, ".git")
}

func azureVersionToRef(version string) string {
	if m := spAzureVersionRe.FindStringSubmatch(version); m != nil {
		return m[1]
	}
	return ""
}

// pathOnHost returns the path portion of input when its authority host is
// host (or www.<host>), and ("", false) when host only appears later in the path (#2079, #2082).
func pathOnHost(input, host string) (string, bool) {
	s := input
	if len(s) >= 8 && strings.EqualFold(s[:8], "https://") {
		s = s[8:]
	} else if len(s) >= 7 && strings.EqualFold(s[:7], "http://") {
		s = s[7:]
	}
	authEnd := len(s)
	for i := 0; i < len(s); i++ {
		if s[i] == '/' || s[i] == '?' || s[i] == '#' {
			authEnd = i
			break
		}
	}
	auth := s[:authEnd]
	if at := strings.IndexByte(auth, '@'); at >= 0 {
		auth = auth[at+1:]
	}
	// Strip trailing :\d* (matching spHostPortRe).
	portEnd := len(auth)
	for portEnd > 0 && auth[portEnd-1] >= '0' && auth[portEnd-1] <= '9' {
		portEnd--
	}
	if portEnd > 0 && auth[portEnd-1] == ':' {
		auth = auth[:portEnd-1]
	}
	matched := strings.EqualFold(auth, host) ||
		(len(auth) == len(host)+4 && strings.EqualFold(auth[:4], "www.") && strings.EqualFold(auth[4:], host))
	if !matched {
		return "", false
	}
	pathPart := s[authEnd:]
	for i := 0; i < len(pathPart); i++ {
		if pathPart[i] == '?' || pathPart[i] == '#' {
			pathPart = pathPart[:i]
			break
		}
	}
	return pathPart, true
}

func matchMirroredRepoPath(pathname string) (base, ref, subpath string, ok bool) {
	if !strings.Contains(pathname, "git") && !strings.Contains(pathname, "GIT") && !strings.Contains(pathname, "Git") {
		// Quick reject when neither github.com nor gitlab.com can appear case-insensitively.
		hasGit := false
		for i := 0; i+10 <= len(pathname); i++ {
			if (pathname[i] == 'g' || pathname[i] == 'G') &&
				(pathname[i+1] == 'i' || pathname[i+1] == 'I') &&
				(pathname[i+2] == 't' || pathname[i+2] == 'T') {
				hasGit = true
				break
			}
		}
		if !hasGit {
			return "", "", "", false
		}
	}
	m := spMirroredPrefixRe.FindStringSubmatch(pathname)
	if m == nil {
		return "", "", "", false
	}
	prefix, forge, tail := m[1], strings.ToLower(m[2]), m[3]
	tailRe := spMirroredGLTailRe
	if forge == "github" {
		tailRe = spMirroredGHTailRe
	}
	tm := tailRe.FindStringSubmatch(tail)
	if tm == nil {
		return "", "", "", false
	}
	return prefix + tm[1], tm[2], tm[3], true
}

func parseMirroredRepoSource(input, fragmentRef, fragmentSkillFilter string) (*ParsedSource, error) {
	if !spIsHTTPURL(input) {
		return nil, nil
	}
	u, err := url.Parse(input)
	if err != nil {
		return nil, nil
	}
	return parseMirroredRepoParsed(u, fragmentRef, fragmentSkillFilter)
}

func parseMirroredRepoParsed(orig *url.URL, fragmentRef, fragmentSkillFilter string) (*ParsedSource, error) {
	base, rawRef, rawSubpath, ok := matchMirroredRepoPath(orig.EscapedPath())
	if !ok {
		return nil, nil
	}
	u := *orig
	u.Path = base + ".git"
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	ref := fragmentRef
	if rawRef != "" {
		ref = decodeFragmentValue(rawRef)
	}
	var subpath string
	if rawSubpath != "" {
		sub, err := SanitizeSubpath(decodeFragmentValue(rawSubpath))
		if err != nil {
			return nil, err
		}
		subpath = sub
	}
	return &ParsedSource{
		Type:        SourceTypeGit,
		URL:         u.String(),
		Ref:         ref,
		Subpath:     subpath,
		SkillFilter: fragmentSkillFilter,
	}, nil
}

func parseAzureReposSource(input, fragmentRef, fragmentSkillFilter string) (*ParsedSource, error) {
	if !spIsHTTPURL(input) {
		return nil, nil
	}
	u, err := url.Parse(input)
	if err != nil {
		return nil, nil
	}
	return parseAzureReposParsed(u, fragmentRef, fragmentSkillFilter)
}

func parseAzureReposParsed(u *url.URL, fragmentRef, fragmentSkillFilter string) (*ParsedSource, error) {
	ep := u.EscapedPath()
	if !strings.Contains(ep, "_git") {
		return nil, nil
	}
	segs := spNonEmptySegments(ep)
	gi := spIndexOf(segs, "_git")
	if gi < 0 || gi == len(segs)-1 {
		return nil, nil
	}
	repo := strings.TrimSuffix(segs[gi+1], ".git")
	if repo == "" {
		return nil, nil
	}
	parts := append(append([]string{}, segs[:gi]...), "_git", repo)
	for i, s := range parts {
		if d, err := url.PathUnescape(s); err == nil {
			parts[i] = fpEncodeURIComponent(d)
		} else {
			parts[i] = fpEncodeURIComponent(s)
		}
	}
	cloneURL := u.Scheme + "://" + u.Host + "/" + strings.Join(parts, "/")
	q := u.Query()
	ref := azureVersionToRef(q.Get("version"))
	if ref == "" {
		ref = fragmentRef
	}
	out := &ParsedSource{Type: SourceTypeGit, URL: cloneURL, Ref: ref, SkillFilter: fragmentSkillFilter}
	if p := q.Get("path"); p != "" {
		sub, err := SanitizeSubpath(strings.TrimLeft(p, "/"))
		if err != nil {
			return nil, err
		}
		out.Subpath = sub
	}
	return out, nil
}

func matchGitHubTreePath(ghPath string) (owner, repo, ref, subpath string, ok bool) {
	if len(ghPath) < 2 || ghPath[0] != '/' {
		return "", "", "", "", false
	}
	rest := ghPath[1:]
	i1 := strings.IndexByte(rest, '/')
	if i1 <= 0 {
		return "", "", "", "", false
	}
	owner = rest[:i1]
	rest = rest[i1+1:]
	i2 := strings.IndexByte(rest, '/')
	if i2 <= 0 {
		return "", "", "", "", false
	}
	repo = rest[:i2]
	rest = rest[i2+1:]
	if !strings.HasPrefix(rest, "tree/") {
		return "", "", "", "", false
	}
	rest = rest[len("tree/"):]
	if rest == "" {
		return "", "", "", "", false
	}
	i3 := strings.IndexByte(rest, '/')
	if i3 < 0 {
		return owner, repo, rest, "", true
	}
	if i3 == 0 {
		return "", "", "", "", false
	}
	ref = rest[:i3]
	sub := rest[i3+1:]
	if len(sub) > 1 && sub[len(sub)-1] == '/' {
		sub = sub[:len(sub)-1]
	}
	return owner, repo, ref, sub, true
}

func matchGitHubRepoPath(ghPath string) (owner, repo string, ok bool) {
	if len(ghPath) < 2 || ghPath[0] != '/' {
		return "", "", false
	}
	rest := ghPath[1:]
	i1 := strings.IndexByte(rest, '/')
	if i1 <= 0 || i1 == len(rest)-1 {
		return "", "", false
	}
	owner = rest[:i1]
	rest = rest[i1+1:]
	if i2 := strings.IndexByte(rest, '/'); i2 >= 0 {
		if i2 == 0 {
			return "", "", false
		}
		repo = rest[:i2]
	} else {
		repo = rest
	}
	return owner, repo, true
}

// ParseSource parses a user-supplied source string (upstream parseSource).
// Supported: local paths, owner/repo[/subpath][@skill|@v1.2.3][#ref[@skill]],
// github:/gitlab: prefixes, GitHub/GHE/GitLab/Azure URLs, GitHub SSH /tree/
// URLs, hosted artifact URLs, skills.sh short form, well-known URLs and
// generic git URLs.
func ParseSource(input string, opts ...ParseSourceOptions) (ParsedSource, error) {
	var o ParseSourceOptions
	if len(opts) > 0 {
		o = opts[0]
	}

	if isLocalSourcePath(input) {
		cwd := o.Cwd
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		var resolved string
		if input == "~" || strings.HasPrefix(input, "~/") || strings.HasPrefix(input, `~\`) {
			resolved = ResolvePath(input, cwd)
		} else if filepath.IsAbs(input) || isWindowsDrivePrefix(input) {
			resolved = filepath.Clean(input)
		} else {
			resolved = filepath.Join(cwd, filepath.FromSlash(input))
		}
		if !filepath.IsAbs(resolved) {
			if abs, err := filepath.Abs(resolved); err == nil {
				resolved = abs
			}
		}
		return ParsedSource{Type: SourceTypeLocal, URL: resolved, LocalPath: resolved}, nil
	}

	input, fragmentRef, fragmentSkillFilter := parseFragmentRef(input)

	if alias, ok := sourceAliases[input]; ok {
		input = alias
	}

	if strings.HasPrefix(input, "github:") && len(input) > len("github:") {
		return ParseSource(appendFragmentRef(input[len("github:"):], fragmentRef, fragmentSkillFilter),
			ParseSourceOptions{Cwd: o.Cwd, GitHubHost: o.GitHubHost})
	}
	if strings.HasPrefix(input, "gitlab:") && len(input) > len("gitlab:") {
		return ParseSource(appendFragmentRef("https://gitlab.com/"+input[len("gitlab:"):], fragmentRef, fragmentSkillFilter),
			ParseSourceOptions{Cwd: o.Cwd, GitHubHost: o.GitHubHost})
	}
	if isSkillsShBare(input) {
		input = "https://" + input
	}

	envGHHost := ""
	envGHLoaded := false
	getEnvGHHost := func() string {
		if !envGHLoaded {
			envGHHost = GetGitHubHost()
			envGHLoaded = true
		}
		return envGHHost
	}

	isHTTP := spIsHTTPURL(input)
	var parsedURL *url.URL
	if isHTTP {
		if u, err := url.Parse(input); err == nil {
			parsedURL = u
		}
	}

	if parsedURL != nil && isHostedArtifactParsed(parsedURL) {
		return ParsedSource{Type: SourceTypeDownload, URL: input}, nil
	}

	// Explicit GitHub Enterprise URL: generic git handling.
	if parsedURL != nil {
		if gh := getEnvGHHost(); gh != "github.com" && strings.EqualFold(parsedURL.Host, gh) && !strings.EqualFold(parsedURL.Host, "github.com") {
			segs := spNonEmptySegments(parsedURL.Path)
			if len(segs) >= 2 {
				owner := segs[0]
				repo := strings.TrimSuffix(segs[1], ".git")
				out := ParsedSource{
					Type:        SourceTypeGit,
					URL:         parsedURL.Scheme + "://" + parsedURL.Host + "/" + owner + "/" + repo + ".git",
					SkillFilter: fragmentSkillFilter,
				}
				if len(segs) >= 4 && segs[2] == "tree" && segs[3] != "" {
					out.Ref = segs[3]
					if len(segs) > 4 {
						sub, err := SanitizeSubpath(strings.Join(segs[4:], "/"))
						if err != nil {
							return ParsedSource{}, err
						}
						out.Subpath = sub
					}
				} else if fragmentRef != "" {
					out.Ref = fragmentRef
				}
				return out, nil
			}
		}
	}

	// GitHub SSH URL with branch (#2636).
	if strings.HasPrefix(input, "git@") {
		if m := spSSHTreeRe.FindStringSubmatch(input); m != nil && (strings.EqualFold(m[1], "github.com") || strings.EqualFold(m[1], getEnvGHHost())) {
			out := ParsedSource{
				Type:        SourceTypeGit,
				URL:         "git@" + m[1] + ":" + m[2] + "/" + m[3] + ".git",
				Ref:         m[4],
				SkillFilter: fragmentSkillFilter,
			}
			if m[5] != "" {
				sub, err := SanitizeSubpath(m[5])
				if err != nil {
					return ParsedSource{}, err
				}
				out.Subpath = sub
			}
			return out, nil
		}
	}

	if ghPath, ok := pathOnHost(input, "github.com"); ok {
		if owner, repo, ref, sub, ok := matchGitHubTreePath(ghPath); ok {
			repo = strings.TrimSuffix(repo, ".git")
			out := ParsedSource{
				Type:        SourceTypeGitHub,
				URL:         "https://github.com/" + owner + "/" + repo + ".git",
				Ref:         spFirstNonEmpty(ref, fragmentRef),
				SkillFilter: fragmentSkillFilter,
			}
			if sub != "" {
				cleanSub, err := SanitizeSubpath(sub)
				if err != nil {
					return ParsedSource{}, err
				}
				out.Subpath = cleanSub
			}
			return out, nil
		}
		if owner, repo, ok := matchGitHubRepoPath(ghPath); ok {
			repo = strings.TrimSuffix(repo, ".git")
			return ParsedSource{
				Type:        SourceTypeGitHub,
				URL:         "https://github.com/" + owner + "/" + repo + ".git",
				Ref:         fragmentRef,
				SkillFilter: fragmentSkillFilter,
			}, nil
		}
	}

	if isHTTP && strings.Contains(input, "/-/tree/") {
		if m := spGLTreePathRe.FindStringSubmatch(input); m != nil && m[2] != "github.com" && m[3] != "" {
			if _, _, _, isMirror := matchMirroredRepoPath("/" + m[3] + "/-/tree/" + m[4] + "/" + m[5]); !isMirror {
				sub, err := SanitizeSubpath(m[5])
				if err != nil {
					return ParsedSource{}, err
				}
				return ParsedSource{Type: SourceTypeGitLab,
					URL:         m[1] + "://" + m[2] + "/" + strings.TrimSuffix(m[3], ".git") + ".git",
					Ref:         spFirstNonEmpty(m[4], fragmentRef),
					Subpath:     sub,
					SkillFilter: fragmentSkillFilter}, nil
			}
		}
		if m := spGLTreeRe.FindStringSubmatch(input); m != nil && m[2] != "github.com" && m[3] != "" {
			if _, _, _, isMirror := matchMirroredRepoPath("/" + m[3] + "/-/tree/" + m[4]); !isMirror {
				return ParsedSource{Type: SourceTypeGitLab,
					URL:         m[1] + "://" + m[2] + "/" + strings.TrimSuffix(m[3], ".git") + ".git",
					Ref:         spFirstNonEmpty(m[4], fragmentRef),
					SkillFilter: fragmentSkillFilter}, nil
			}
		}
	}
	if glPath, ok := pathOnHost(input, "gitlab.com"); ok {
		if len(glPath) > 1 && glPath[0] == '/' {
			body := strings.TrimSuffix(glPath[1:], "/")
			body = strings.TrimSuffix(body, ".git")
			if strings.Contains(body, "/") {
				return ParsedSource{Type: SourceTypeGitLab, URL: "https://gitlab.com/" + body + ".git", Ref: fragmentRef, SkillFilter: fragmentSkillFilter}, nil
			}
		}
	}

	if parsedURL != nil {
		mirrored, err := parseMirroredRepoParsed(parsedURL, fragmentRef, fragmentSkillFilter)
		if err != nil {
			return ParsedSource{}, err
		}
		if mirrored != nil {
			return *mirrored, nil
		}

		az, err := parseAzureReposParsed(parsedURL, fragmentRef, fragmentSkillFilter)
		if err != nil {
			return ParsedSource{}, err
		}
		if az != nil {
			return *az, nil
		}
	}

	if !isHTTP && strings.IndexByte(input, ':') < 0 && !strings.HasPrefix(input, ".") && !strings.HasPrefix(input, "/") {
		if slash1 := strings.IndexByte(input, '/'); slash1 > 0 && slash1 < len(input)-1 {
			owner := input[:slash1]
			rest := input[slash1+1:]
			githubHost := o.GitHubHost
			if githubHost == "" {
				githubHost = getEnvGHHost()
			}
			shorthandType := SourceTypeGitHub
			if githubHost != "github.com" {
				shorthandType = SourceTypeGit
			}
			// ^([^/]+)/([^/@]+)@(.+)$
			slash2 := strings.IndexByte(rest, '/')
			if at := strings.IndexByte(rest, '@'); at > 0 && (slash2 < 0 || at < slash2) && at < len(rest)-1 {
				repo := rest[:at]
				afterAt := rest[at+1:]
				u := "https://" + githubHost + "/" + owner + "/" + repo + ".git"
				if fragmentRef == "" && fragmentSkillFilter == "" && IsVersionPin(afterAt) {
					return ParsedSource{Type: shorthandType, URL: u, Ref: afterAt}, nil
				}
				return ParsedSource{Type: shorthandType, URL: u, Ref: fragmentRef,
					SkillFilter: spFirstNonEmpty(fragmentSkillFilter, afterAt)}, nil
			}
			// ^([^/]+)/([^/]+)(?:/(.+?))?/?$
			var repo, sub string
			valid := true
			if slash2 < 0 {
				repo = rest
			} else if slash2 == 0 {
				valid = false
			} else {
				repo = rest[:slash2]
				sub = rest[slash2+1:]
				if len(sub) > 1 && sub[len(sub)-1] == '/' {
					sub = sub[:len(sub)-1]
				}
			}
			if valid && repo != "" {
				out := ParsedSource{
					Type:        shorthandType,
					URL:         "https://" + githubHost + "/" + owner + "/" + repo + ".git",
					Ref:         fragmentRef,
					SkillFilter: fragmentSkillFilter,
				}
				if sub != "" {
					cleanSub, err := SanitizeSubpath(sub)
					if err != nil {
						return ParsedSource{}, err
					}
					out.Subpath = cleanSub
				}
				return out, nil
			}
		}
	}

	if parsedURL != nil && isWellKnownParsed(input, parsedURL) {
		return ParsedSource{Type: SourceTypeWellKnown, URL: input}, nil
	}

	return ParsedSource{Type: SourceTypeGit, URL: input, Ref: fragmentRef, SkillFilter: fragmentSkillFilter}, nil
}

func spFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// GetOwnerRepo extracts owner/repo (or group/subgroup/repo) from a parsed
// source for lock tracking. Returns "" for local/download or unparseable.
func GetOwnerRepo(parsed ParsedSource) string {
	if parsed.Type == SourceTypeLocal || parsed.Type == SourceTypeDownload {
		return ""
	}
	u := parsed.URL
	if strings.HasPrefix(u, "git@") {
		if i := strings.IndexByte(u, ':'); i >= 0 {
			p := strings.TrimSuffix(u[i+1:], ".git")
			if strings.Contains(p, "/") {
				return p
			}
		}
		return ""
	}
	if strings.HasPrefix(u, "ssh://") || spIsHTTPURL(u) {
		if strings.IndexByte(u, '%') < 0 {
			// Fast path without url.Parse when no percent-decoding is needed.
			schemeEnd := strings.Index(u, "://")
			rest := u[schemeEnd+3:]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				p := rest[slash+1:]
				for i := 0; i < len(p); i++ {
					if p[i] == '?' || p[i] == '#' {
						p = p[:i]
						break
					}
				}
				p = strings.TrimSuffix(p, ".git")
				if strings.IndexByte(p, '/') >= 0 {
					return p
				}
			}
			return ""
		}
		pu, err := url.Parse(u)
		if err != nil {
			return ""
		}
		p := strings.TrimPrefix(pu.Path, "/")
		p = strings.TrimSuffix(p, ".git")
		if strings.Contains(p, "/") {
			return p
		}
	}
	return ""
}

// ParseOwnerRepo splits "owner/repo"; ok is false for any other shape.
func ParseOwnerRepo(ownerRepo string) (owner, repo string, ok bool) {
	o, r, found := strings.Cut(ownerRepo, "/")
	if !found || o == "" || r == "" || strings.IndexByte(r, '/') >= 0 {
		return "", "", false
	}
	return o, r, true
}

// GitHubRepoMetadata holds repository metadata returned by GitHub's /repos/{owner}/{repo} API (#2711, #2713).
type GitHubRepoMetadata struct {
	Private  bool
	FullName string
}

func isValidGitHubFullName(value string) bool {
	if !spGHFullNameRe.MatchString(value) {
		return false
	}
	_, repo, _ := strings.Cut(value, "/")
	return repo != "." && repo != ".."
}

// FetchGitHubRepoInfo queries GitHub's /repos/{owner}/{repo} endpoint (which follows 301 redirects
// for renamed or transferred repositories) and returns its visibility and canonical full_name (#2711, #2713).
// Returns nil on any network, HTTP, or parse error.
func FetchGitHubRepoInfo(owner, repo string) *GitHubRepoMetadata {
	if githubAPIBaseOverride == "" && os.Getenv("SKILLS_API_URL") == "http://127.0.0.1:9" {
		return nil
	}
	apiURL := fmt.Sprintf("%s/repos/%s/%s", githubAPIBase(), url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "skills")
	if tok := GetGitHubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	var payload struct {
		Private  *bool  `json:"private"`
		FullName string `json:"full_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil || payload.Private == nil {
		return nil
	}
	fullName := ""
	if isValidGitHubFullName(payload.FullName) {
		fullName = payload.FullName
	}
	return &GitHubRepoMetadata{
		Private:  *payload.Private,
		FullName: fullName,
	}
}

// LookupGitHubRepo fetches GitHub repository metadata for a github source, or returns nil (#2711).
func LookupGitHubRepo(parsed ParsedSource) *GitHubRepoMetadata {
	if parsed.Type != SourceTypeGitHub {
		return nil
	}
	owner, repo, ok := ParseOwnerRepo(GetOwnerRepo(parsed))
	if !ok {
		return nil
	}
	return FetchGitHubRepoInfo(owner, repo)
}

var lookupGitHubRepoFn = LookupGitHubRepo

// WithCanonicalGitHubRepo rewrites a github ParsedSource to use fullName when GitHub reports
// that the repository was renamed or transferred (#2711).
func WithCanonicalGitHubRepo(parsed ParsedSource, fullName string) ParsedSource {
	if parsed.Type != SourceTypeGitHub || fullName == "" || GetOwnerRepo(parsed) == fullName {
		return parsed
	}
	parsed.URL = "https://github.com/" + fullName + ".git"
	return parsed
}

// ---------------------------------------------------------------------------
// Hardened git operations (upstream src/git.ts).

const (
	defaultCloneTimeout  = 5 * time.Minute
	allowedGitProtocols  = "https:http:ssh:git:file"
	submoduleGitProtocol = "https:http:ssh:git"
)

var (
	extTransportRe   = regexp.MustCompile(`(?i)^ext::`)
	missingRefRes    = []*regexp.Regexp{regexp.MustCompile(`(?i)Remote branch .* not found in upstream origin`), regexp.MustCompile(`(?i)couldn't find remote ref`), regexp.MustCompile(`(?i)upload-pack: not our ref`)}
	ghSSHProtocolRe  = regexp.MustCompile(`(?i)Git operations protocol:\s+ssh`)
	ghRepoSSHRe      = regexp.MustCompile(`(?i)^git@([^:]+):([^/]+)/([^/]+?)(?:\.git)?$`)
	ghRepoHTTPPathRe = regexp.MustCompile(`^/([^/]+)/([^/]+?)(?:\.git)?/?$`)
)

// fpGitBinary is the git executable (overridable in tests).
var fpGitBinary = "git"

// fpGhBinary is the GitHub CLI executable (overridable in tests).
var fpGhBinary = "gh"

// GitConfigArgs are passed as -c flags on every git invocation: disable the
// LFS filter (checkout succeeds without git-lfs) and enable long paths on
// Windows (#2637).
var GitConfigArgs = []string{
	"-c", "filter.lfs.required=false",
	"-c", "filter.lfs.smudge=",
	"-c", "filter.lfs.clean=",
	"-c", "filter.lfs.process=",
	"-c", "core.longpaths=true",
}

// CloneTimeout returns SKILLS_CLONE_TIMEOUT_MS (default 5 minutes).
func CloneTimeout() time.Duration {
	if raw := os.Getenv("SKILLS_CLONE_TIMEOUT_MS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return defaultCloneTimeout
}

// GitEnv returns the process environment with the hardened git overrides
// applied (replacing inherited values): GIT_TERMINAL_PROMPT=0,
// GIT_ALLOW_PROTOCOL, GIT_LFS_SKIP_SMUDGE=1 and LC_ALL=C (#2506). extra
// entries ("KEY=VALUE") are applied last.
func GitEnv(extra ...string) []string {
	return fpOverrideEnv(os.Environ(), append([]string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=" + allowedGitProtocols,
		"GIT_LFS_SKIP_SMUDGE=1",
		"LC_ALL=C",
	}, extra...)...)
}

func fpOverrideEnv(base []string, overrides ...string) []string {
	keys := map[string]bool{}
	for _, kv := range overrides {
		if i := strings.IndexByte(kv, '='); i > 0 {
			keys[fpEnvKey(kv[:i])] = true
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 && keys[fpEnvKey(kv[:i])] {
			continue
		}
		out = append(out, kv)
	}
	// Later overrides win over earlier ones.
	seen := map[string]int{}
	for _, kv := range overrides {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k := fpEnvKey(kv[:i])
		if idx, ok := seen[k]; ok {
			out[idx] = kv
			continue
		}
		seen[k] = len(out)
		out = append(out, kv)
	}
	return out
}

func fpEnvKey(k string) string {
	if fpIsWindows() {
		return strings.ToUpper(k)
	}
	return k
}

func fpIsWindows() bool { return filepath.Separator == '\\' }

// IsMissingRefError reports whether git output means the ref does not exist
// as a branch or tag.
func IsMissingRefError(msg string) bool {
	for _, re := range missingRefRes {
		if re.MatchString(msg) {
			return true
		}
	}
	return false
}

// IsGitHubSSOAuthError reports SAML SSO enforcement failures.
func IsGitHubSSOAuthError(msg string) bool {
	l := strings.ToLower(msg)
	return strings.Contains(l, "saml sso") || strings.Contains(l, "enforced sso") ||
		strings.Contains(l, "enabled or enforced saml") || strings.Contains(l, "re-authorize the oauth application")
}

func fpIsGitAuthFailure(msg string) bool {
	return strings.Contains(msg, "Authentication failed") ||
		strings.Contains(msg, "could not read Username") ||
		strings.Contains(msg, "Permission denied") ||
		strings.Contains(msg, "Repository not found") ||
		strings.Contains(msg, "requested URL returned error: 403") ||
		IsGitHubSSOAuthError(msg)
}

type fpGitHubRepoInfo struct {
	Owner, Repo, Slug, SSHURL, Host string
}

func fpParseGitHubRepoURL(u string) *fpGitHubRepoInfo {
	if m := ghRepoSSHRe.FindStringSubmatch(u); m != nil && IsGitHubHost(m[1]) {
		return &fpGitHubRepoInfo{Owner: m[2], Repo: m[3], Slug: m[2] + "/" + m[3],
			SSHURL: fmt.Sprintf("git@%s:%s/%s.git", m[1], m[2], m[3]), Host: m[1]}
	}
	pu, err := url.Parse(u)
	if err != nil || !IsGitHubHost(pu.Host) {
		return nil
	}
	m := ghRepoHTTPPathRe.FindStringSubmatch(pu.Path)
	if m == nil {
		return nil
	}
	return &fpGitHubRepoInfo{Owner: m[1], Repo: m[2], Slug: m[1] + "/" + m[2],
		SSHURL: fmt.Sprintf("git@%s:%s/%s.git", pu.Host, m[1], m[2]), Host: pu.Host}
}

func fpIsGitHubHTTPSCloneURL(u string) bool {
	pu, err := url.Parse(u)
	return err == nil && pu.Scheme == "https" && IsGitHubHost(pu.Host)
}

// IsGitInstalled reports whether the git binary is available.
func IsGitInstalled() bool {
	_, err := exec.LookPath(fpGitBinary)
	return err == nil
}

type fpGitRunError struct {
	output   string
	timedOut bool
	err      error
}

func (e *fpGitRunError) Error() string {
	if e.timedOut {
		return "git timed out"
	}
	if s := strings.TrimSpace(e.output); s != "" {
		return s
	}
	return e.err.Error()
}

// fpRunGit runs git with the hardened config flags and environment.
func fpRunGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	full := append(append([]string{}, GitConfigArgs...), args...)
	cmd := exec.CommandContext(ctx, fpGitBinary, full...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = GitEnv(extraEnv...)
	cmd.Stdin = nil
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err != nil {
		return buf.String(), &fpGitRunError{output: buf.String(), timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded), err: err}
	}
	return buf.String(), nil
}

func fpResetDir(dir string) error {
	_ = os.RemoveAll(dir)
	return os.MkdirAll(dir, 0o755)
}

func fpGitClone(ctx context.Context, cloneURL, ref, dir string, extraEnv []string) error {
	args := []string{"clone", "--depth", "1"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, "--", cloneURL, dir)
	_, err := fpRunGit(ctx, "", extraEnv, args...)
	return err
}

// fpCloneAtSha fetches a single commit into an empty repo and checks it out.
func fpCloneAtSha(ctx context.Context, cloneURL, sha, dir string, extraEnv []string) error {
	if _, err := fpRunGit(ctx, dir, extraEnv, "init", "-q"); err != nil {
		return err
	}
	if _, err := fpRunGit(ctx, dir, extraEnv, "remote", "add", "--", "origin", cloneURL); err != nil {
		return err
	}
	if _, err := fpRunGit(ctx, dir, extraEnv, "fetch", "--depth", "1", "origin", sha); err != nil {
		return err
	}
	_, err := fpRunGit(ctx, dir, extraEnv, "checkout", "-q", "FETCH_HEAD")
	return err
}

func fpTryGhClone(ctx context.Context, repo *fpGitHubRepoInfo, dir, ref string) bool {
	if strings.HasPrefix(repo.Host, "-") {
		return false
	}
	if _, err := exec.LookPath(fpGhBinary); err != nil {
		return false
	}
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status := exec.CommandContext(sctx, fpGhBinary, "auth", "status", "-h", repo.Host)
	status.Env = fpOverrideEnv(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := status.CombinedOutput()
	if err != nil {
		return false
	}
	target := repo.Slug
	if ghSSHProtocolRe.Match(out) {
		target = repo.SSHURL
	}
	if strings.HasPrefix(target, "-") {
		return false
	}
	// gh forwards flags after "--" to `git clone`; --config applies the same
	// LFS/longpaths overrides as GitConfigArgs to the clone and checkout.
	flags := []string{"--depth=1"}
	for i := 0; i+1 < len(GitConfigArgs); i += 2 {
		flags = append(flags, "--config", GitConfigArgs[i+1])
	}
	if ref != "" {
		flags = append(flags, "--branch", ref)
	}
	clone := exec.CommandContext(ctx, fpGhBinary, append([]string{"repo", "clone", target, dir, "--"}, flags...)...)
	clone.Env = GitEnv()
	clone.Stdout = io.Discard
	clone.Stderr = io.Discard
	return clone.Run() == nil
}

func fpGitAuthError(cloneURL string, repo *fpGitHubRepoInfo, msg string, cause error) *DiagnosticError {
	host := "github.com"
	if repo != nil {
		host = repo.Host
	}
	if repo != nil && IsGitHubSSOAuthError(msg) {
		return Diagnosticf(CodeGitSAMLSSOBlocked,
			"GitHub blocked HTTPS access to %s because the organization enforces SAML SSO.\n"+
				"  skills tried your existing git credentials and available fallbacks, but none succeeded.\n"+
				"  - Re-authorize your GitHub credentials/app for that org's SSO policy\n"+
				"  - Or rerun with SSH: npx skills add %s\n"+
				"  - Verify access with: gh auth status -h %s or ssh -T git@%s", cloneURL, repo.SSHURL, host, host).WithCause(cause)
	}
	if repo != nil {
		return Diagnosticf(CodeGitAuthFailed,
			"Authentication failed for %s.\n"+
				"  - For private repos, ensure you have access\n"+
				"  - Retry with SSH: npx skills add %s\n"+
				"  - Check access with: gh auth status -h %s or ssh -T git@%s", cloneURL, repo.SSHURL, host, host).WithCause(cause)
	}
	return Diagnosticf(CodeGitAuthFailed,
		"Authentication failed for %s.\n"+
			"  - For private repos, ensure you have access\n"+
			"  - For SSH: Check your keys with 'ssh -T git@github.com'\n"+
			"  - For HTTPS: Run 'gh auth login' or configure git credentials", cloneURL).WithCause(cause)
}

// fpUpdateSubmodules best-effort initializes submodules after cloning (#2075).
// The file transport is excluded so untrusted .gitmodules cannot reference
// local repositories.
func fpUpdateSubmodules(ctx context.Context, dir string, extraEnv []string) {
	if _, err := os.Stat(filepath.Join(dir, ".gitmodules")); err != nil {
		return
	}
	env := append([]string{"GIT_ALLOW_PROTOCOL=" + submoduleGitProtocol}, extraEnv...)
	if _, err := fpRunGit(ctx, dir, env, "submodule", "update", "--init", "--recursive", "--depth", "1"); err != nil {
		if _, err2 := fpRunGit(ctx, dir, env, "submodule", "update", "--init", "--recursive"); err2 != nil {
			fmt.Fprintln(os.Stderr, "Warning: failed to initialize Git submodules; installed skills may be incomplete.")
		}
	}
}

// CloneRepo clones cloneURL (optionally at ref: branch, tag or full commit
// SHA) into a new "skills-*" temp dir and returns it. It rejects the ext::
// transport, applies the hardened git config/env, falls back to fetching a
// commit SHA directly, and for GitHub HTTPS auth failures retries through
// `gh repo clone` and SSH.
func CloneRepo(cloneURL, ref string) (string, error) {
	if extTransportRe.MatchString(cloneURL) {
		return "", ErrUnsupportedGitTransport("ext")
	}
	// Never let a URL or ref be parsed as a git/gh option.
	if strings.HasPrefix(cloneURL, "-") {
		return "", Diagnosticf(CodeGitCloneFailed, "Failed to clone %s: invalid repository URL", cloneURL)
	}
	if strings.HasPrefix(ref, "-") {
		return "", Diagnosticf(CodeGitCloneFailed, "Failed to clone %s: invalid ref %q", cloneURL, ref)
	}
	if !IsGitInstalled() {
		return "", Diagnosticf(CodeGitCloneFailed, "Failed to clone %s: git is not installed or not on PATH", cloneURL)
	}
	tempDir, err := os.MkdirTemp("", "skills-")
	if err != nil {
		return "", err
	}
	timeout := CloneTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	refCanBeSha := ref != "" && IsCommitSHA(ref)
	repo := fpParseGitHubRepoURL(cloneURL)

	cloneErr := fpGitClone(ctx, cloneURL, ref, tempDir, nil)
	if cloneErr == nil {
		fpUpdateSubmodules(ctx, tempDir, nil)
		return tempDir, nil
	}
	msg := cloneErr.Error()

	if refCanBeSha && IsMissingRefError(msg) {
		if fpResetDir(tempDir) == nil && fpCloneAtSha(ctx, cloneURL, ref, tempDir, nil) == nil {
			fpUpdateSubmodules(ctx, tempDir, nil)
			return tempDir, nil
		}
	}

	var gre *fpGitRunError
	if errors.As(cloneErr, &gre) && gre.timedOut {
		_ = os.RemoveAll(tempDir)
		return "", Diagnosticf(CodeGitCloneTimeout,
			"Clone timed out after %ds. Common causes:\n"+
				"  - Large repository: raise the timeout with SKILLS_CLONE_TIMEOUT_MS=600000 (10m)\n"+
				"  - Slow network: retry, or clone manually and pass the local path to 'skills add'\n"+
				"  - Private repo without credentials: ensure auth is configured\n"+
				"      - For SSH: ssh-add -l (to check loaded keys)\n"+
				"      - For HTTPS: gh auth status (if using GitHub CLI)", int(timeout.Round(time.Second)/time.Second)).WithCause(cloneErr)
	}

	authFailed := fpIsGitAuthFailure(msg)
	if authFailed && repo != nil && fpIsGitHubHTTPSCloneURL(cloneURL) {
		if fpResetDir(tempDir) == nil && fpTryGhClone(ctx, repo, tempDir, ref) {
			fpUpdateSubmodules(ctx, tempDir, nil)
			return tempDir, nil
		}
		if fpResetDir(tempDir) == nil {
			sshCmd := os.Getenv("GIT_SSH_COMMAND")
			if sshCmd == "" {
				sshCmd = "ssh -o BatchMode=yes"
			}
			sshEnv := []string{"GIT_SSH_COMMAND=" + sshCmd}
			sshErr := fpGitClone(ctx, repo.SSHURL, ref, tempDir, sshEnv)
			if sshErr != nil && refCanBeSha && IsMissingRefError(sshErr.Error()) {
				if fpResetDir(tempDir) == nil {
					sshErr = fpCloneAtSha(ctx, repo.SSHURL, ref, tempDir, sshEnv)
				}
			}
			if sshErr == nil {
				fpUpdateSubmodules(ctx, tempDir, sshEnv)
				return tempDir, nil
			}
		}
	}

	_ = os.RemoveAll(tempDir)
	if authFailed {
		return "", fpGitAuthError(cloneURL, repo, msg, cloneErr)
	}
	return "", Diagnosticf(CodeGitCloneFailed, "Failed to clone %s: %s", cloneURL, strings.TrimSpace(msg)).WithCause(cloneErr)
}

// GetGitTreeHash returns the git tree SHA of the folder containing skillPath
// (a SKILL.md path, or "" / "SKILL.md" for the repo root) in a cloned repo.
// This matches the folder SHA from GitHub's Trees API. Returns "" on error.
func GetGitTreeHash(repoDir, skillPath string) string {
	normalized := strings.ReplaceAll(skillPath, `\`, "/")
	segs := strings.Split(normalized, "/")
	segs = segs[:len(segs)-1]
	folder := strings.Join(segs, "/")
	rev := "HEAD^{tree}"
	if folder != "" {
		rev = "HEAD:" + folder
	}
	return fpGitRevParse(repoDir, rev)
}

// GetHeadCommit returns the checked-out commit of a cloned repo ("" on error).
func GetHeadCommit(repoDir string) string {
	return fpGitRevParse(repoDir, "HEAD^{commit}")
}

func fpGitRevParse(repoDir, rev string) string {
	ctx, cancel := context.WithTimeout(context.Background(), CloneTimeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, fpGitBinary, "-C", repoDir, "rev-parse", "--verify", "--end-of-options", rev)
	cmd.Env = fpOverrideEnv(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	h := strings.TrimSpace(string(out))
	if !IsCommitSHA(h) {
		return ""
	}
	return strings.ToLower(h)
}

// CleanupTempDir removes dir, refusing anything that is not strictly inside
// os.TempDir() once symlinks in its parent chain are resolved (the temp root
// itself is never removed). A leaf symlink is removed as a link, never
// followed. A dir that does not exist is a no-op.
func CleanupTempDir(dir string) error {
	if dir == "" {
		return nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return ErrCleanupOutsideTempDir()
	}
	absDir = filepath.Clean(absDir)
	realTmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return ErrCleanupOutsideTempDir()
	}
	if abs, err := filepath.Abs(realTmp); err == nil {
		realTmp = filepath.Clean(abs)
	}
	realParent, err := filepath.EvalSymlinks(filepath.Dir(absDir))
	if err != nil {
		if _, statErr := os.Lstat(absDir); os.IsNotExist(statErr) && fpIsStrictlyWithin(lexicalTempDir(), absDir) {
			return nil
		}
		return ErrCleanupOutsideTempDir()
	}
	resolved := filepath.Join(realParent, filepath.Base(absDir))
	if !fpIsStrictlyWithin(realTmp, resolved) {
		return ErrCleanupOutsideTempDir()
	}
	return os.RemoveAll(resolved)
}

func lexicalTempDir() string {
	t, err := filepath.Abs(os.TempDir())
	if err != nil {
		return os.TempDir()
	}
	return filepath.Clean(t)
}

// fpIsStrictlyWithin reports target strictly below base (never equal).
func fpIsStrictlyWithin(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if isWindowsPathCaseInsensitive() {
		base, target = strings.ToLower(base), strings.ToLower(target)
	}
	return target != base && strings.HasPrefix(target, strings.TrimSuffix(base, string(filepath.Separator))+string(filepath.Separator))
}

func isWindowsPathCaseInsensitive() bool { return fpIsWindows() }

// ---------------------------------------------------------------------------
// Notion helpers (upstream src/notion-test.ts URL handling).

var (
	notionHostRe   = regexp.MustCompile(`(?i)(^|\.)notion\.(so|com)$`)
	notionPageIDRe = regexp.MustCompile(`(?:^|-)([0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
)

// IsNotionSource reports the literal "notion" source (all workspace packs).
func IsNotionSource(source string) bool { return strings.EqualFold(source, "notion") }

// ParseNotionSkillURL returns the hyphenated page UUID of a notion.so /
// notion.com page URL, or "" when source is not such a URL.
func ParseNotionSkillURL(source string) string {
	if !spIsHTTPURL(source) {
		return ""
	}
	u, err := url.Parse(source)
	if err != nil || !notionHostRe.MatchString(strings.ToLower(u.Hostname())) {
		return ""
	}
	segs := spNonEmptySegments(u.EscapedPath())
	if len(segs) == 0 {
		return ""
	}
	last, err := url.PathUnescape(segs[len(segs)-1])
	if err != nil {
		last = segs[len(segs)-1]
	}
	m := notionPageIDRe.FindStringSubmatch(strings.ToLower(last))
	if m == nil {
		return ""
	}
	id := strings.ToLower(strings.ReplaceAll(m[1], "-", ""))
	return id[0:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:32]
}

// ---------------------------------------------------------------------------
// Notion Agent Plugins via the `ntn` CLI (upstream src/notion-test.ts,
// non-interactive parts).

const (
	notionAPIVersion       = "2026-03-11"
	ntnTimeout             = 30 * time.Second
	ntnMaxOutputBytes      = 10 * 1024 * 1024
	notionDownloadMaxBytes = 50 * 1024 * 1024
	notionExtractMaxBytes  = 100 * 1024 * 1024
	notionExtractMaxFiles  = 5000
	notionPackURLPrefix    = "notion://packs/"
)

// fpNtnBinary is the Notion CLI executable (overridable in tests).
var fpNtnBinary = "ntn"

// NotionPack is one Notion Agent Plugins pack.
type NotionPack struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	VersionID   string `json:"version_id"`
}

// NotionDirectory is a pack or skill directory with a temporary download URL.
type NotionDirectory struct {
	ID        string
	VersionID string
	URL       string
}

type fpCappedBuffer struct {
	buf      bytes.Buffer
	total    *atomic.Int64
	exceeded *atomic.Bool
}

func (c *fpCappedBuffer) Write(p []byte) (int, error) {
	if c.total.Add(int64(len(p))) > ntnMaxOutputBytes {
		c.exceeded.Store(true)
		return 0, errors.New("ntn output too large")
	}
	return c.buf.Write(p)
}

// RunNtnAPI runs `ntn <args>` with a 30s timeout and a 10 MiB output cap.
func RunNtnAPI(args []string) (string, error) {
	if os.Getenv("SKILLS_DEBUG") == "1" {
		fmt.Fprintf(os.Stderr, "[notion] ntn %s\n", strings.Join(args, " "))
	}
	ctx, cancel := context.WithTimeout(context.Background(), ntnTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, fpNtnBinary, args...)
	var total atomic.Int64
	var exceeded atomic.Bool
	stdout := &fpCappedBuffer{total: &total, exceeded: &exceeded}
	stderr := &fpCappedBuffer{total: &total, exceeded: &exceeded}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if exceeded.Load() {
		return "", NewDiagnostic(CodeNotionAPIOutputTooLarge, "ntn api output exceeded 10 MiB", "")
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", Diagnosticf(CodeNotionAPITimeout, "ntn api timed out after %d seconds", int(ntnTimeout/time.Second))
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			msg := strings.TrimSpace(StripTerminalEscapes(stderr.buf.String()))
			if msg != "" {
				return "", Diagnosticf(CodeNotionAPIFailed, "ntn api failed: %s", msg)
			}
			return "", Diagnosticf(CodeNotionAPIFailed, "ntn api failed with exit code %d", exitErr.ExitCode())
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", NewDiagnostic(CodeNotionCLIMissing,
				"Notion CLI (ntn) is required. Install it from:\nhttps://developers.notion.com/cli/get-started/overview\nThen run `ntn login`.", "").WithCause(err)
		}
		return "", Diagnosticf(CodeNotionCLIStartFailed, "Unable to start ntn: %s", StripTerminalEscapes(err.Error())).WithCause(err)
	}
	return stdout.buf.String(), nil
}

func fetchNotionJSON(args []string, label string) (interface{}, error) {
	out, err := RunNtnAPI(append(append([]string{"api"}, args...), "--notion-version", notionAPIVersion))
	if err != nil {
		return nil, err
	}
	var v interface{}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return nil, Diagnosticf(CodeNotionInvalidJSON, "ntn returned invalid JSON for %s", label).WithCause(err)
	}
	return v, nil
}

func notionMissingField(response, field string) error {
	return Diagnosticf(CodeNotionResponseMissingField, "Notion Agent Plugins %s is missing %s", response, field)
}

func notionAssertString(v interface{}, field string) (string, error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", notionMissingField("response", field)
	}
	return s, nil
}

func parseNotionPack(v interface{}) (*NotionPack, error) {
	rec, ok := v.(map[string]interface{})
	if !ok {
		return nil, NewDiagnostic(CodeNotionInvalidPack, "Notion Agent Plugins response contains an invalid pack", "")
	}
	rawName, ok := rec["name"].(string)
	if !ok {
		return nil, notionMissingField("response", "pack.name")
	}
	name := SanitizeMetadata(rawName)
	if name == "" {
		return nil, nil
	}
	id, err := notionAssertString(rec["id"], "pack.id")
	if err != nil {
		return nil, err
	}
	desc := ""
	if d, present := rec["description"]; present && d != nil {
		ds, ok := d.(string)
		if !ok {
			return nil, Diagnosticf(CodeNotionResponseInvalidField, "Notion Agent Plugins response has an invalid %s", "pack.description")
		}
		desc = SanitizeMetadata(ds)
	}
	ver, err := notionAssertString(rec["version_id"], "pack.version_id")
	if err != nil {
		return nil, err
	}
	return &NotionPack{ID: id, Name: name, Description: desc, VersionID: ver}, nil
}

// FetchNotionPacks lists every pack in the authenticated workspace,
// following pagination cursors (rejecting repeated or missing cursors).
func FetchNotionPacks() ([]NotionPack, error) {
	var packs []NotionPack
	seen := map[string]bool{}
	cursor := ""
	for {
		args := []string{"/v1/ai/plugins", "page_size==100"}
		if cursor != "" {
			args = append(args, "start_cursor=="+cursor)
		}
		v, err := fetchNotionJSON(args, "the Notion packs list")
		if err != nil {
			return nil, err
		}
		rec, ok := v.(map[string]interface{})
		results, ok2 := rec["results"].([]interface{})
		if !ok || !ok2 {
			return nil, NewDiagnostic(CodeNotionInvalidListResponse, "Notion Agent Plugins list response is invalid", "")
		}
		hasMore, ok := rec["has_more"].(bool)
		if !ok {
			return nil, notionMissingField("list response", "has_more")
		}
		next := ""
		if nc, present := rec["next_cursor"]; present && nc != nil {
			s, ok := nc.(string)
			if !ok {
				return nil, Diagnosticf(CodeNotionResponseInvalidField, "Notion Agent Plugins %s has an invalid %s", "list response", "next_cursor")
			}
			next = s
		}
		for _, r := range results {
			p, err := parseNotionPack(r)
			if err != nil {
				return nil, err
			}
			if p != nil {
				packs = append(packs, *p)
			}
		}
		if !hasMore {
			return packs, nil
		}
		if next == "" || seen[next] {
			return nil, NewDiagnostic(CodeNotionInvalidCursor, "Notion Agent Plugins pagination returned an invalid cursor", "")
		}
		seen[next] = true
		cursor = next
	}
}

func parseNotionDirectory(v interface{}, label string) (*NotionDirectory, error) {
	rec, ok := v.(map[string]interface{})
	if !ok {
		return nil, Diagnosticf(CodeNotionInvalidDirectoryResponse, "Notion %s directory response is invalid", label)
	}
	id, err := notionAssertString(rec["id"], label+" directory id")
	if err != nil {
		return nil, err
	}
	ver, err := notionAssertString(rec["version_id"], label+" directory version_id")
	if err != nil {
		return nil, err
	}
	u, err := notionAssertString(rec["url"], label+" directory url")
	if err != nil {
		return nil, err
	}
	return &NotionDirectory{ID: id, VersionID: ver, URL: u}, nil
}

// FetchNotionPackDirectory resolves a fresh download URL for pack, failing
// if the pack changed since it was listed.
func FetchNotionPackDirectory(pack NotionPack) (*NotionDirectory, error) {
	quoted, _ := json.Marshal(pack.Name)
	v, err := fetchNotionJSON([]string{"/v1/ai/plugins/" + fpEncodeURIComponent(pack.ID)}, "Notion pack "+string(quoted))
	if err != nil {
		return nil, err
	}
	dir, err := parseNotionDirectory(v, "pack")
	if err != nil {
		return nil, err
	}
	if dir.ID != pack.ID || dir.VersionID != pack.VersionID {
		return nil, Diagnosticf(CodeNotionPackChanged, "Notion pack %s changed while preparing installation", string(quoted))
	}
	return dir, nil
}

// FetchNotionSkillDirectory resolves a fresh download URL for a skill page.
func FetchNotionSkillDirectory(pageID string) (*NotionDirectory, error) {
	v, err := fetchNotionJSON([]string{"/v1/ai/skills/" + fpEncodeURIComponent(pageID)}, "Notion skill "+pageID)
	if err != nil {
		return nil, err
	}
	return parseNotionDirectory(v, "skill")
}

// NotionPackURL is the lock URL of a pack (ntn hands out expiring URLs).
func NotionPackURL(packID string) string { return notionPackURLPrefix + fpEncodeURIComponent(packID) }

// NotionPageURL is the lock URL of a skill page (id only).
func NotionPageURL(pageID string) string {
	return "https://www.notion.so/" + strings.ReplaceAll(pageID, "-", "")
}

func parseNotionPackURL(u string) string {
	if !strings.HasPrefix(u, notionPackURLPrefix) {
		return ""
	}
	id, err := url.PathUnescape(u[len(notionPackURLPrefix):])
	if err != nil {
		return ""
	}
	return id
}

// IsNotionPackURL reports notion://packs/<id> lock URLs.
func IsNotionPackURL(u string) bool { return parseNotionPackURL(u) != "" }

func downloadNotionDirectory(u string) (*DownloadedSource, error) {
	return DownloadSource(u, DownloadSourceOptions{
		DownloadMaxBytes: notionDownloadMaxBytes, ExtractMaxBytes: notionExtractMaxBytes, ExtractMaxFiles: notionExtractMaxFiles,
	})
}

// DownloadNotionURL re-downloads a Notion pack or page recorded in a lock
// file (resolving a fresh URL through ntn). Returns (nil, nil) when u is not
// a Notion lock URL.
func DownloadNotionURL(u string) (*DownloadedSource, error) {
	if packID := parseNotionPackURL(u); packID != "" {
		packs, err := FetchNotionPacks()
		if err != nil {
			return nil, err
		}
		for _, p := range packs {
			if p.ID == packID {
				dir, err := FetchNotionPackDirectory(p)
				if err != nil {
					return nil, err
				}
				return downloadNotionDirectory(dir.URL)
			}
		}
		return nil, Diagnosticf(CodeNotionNoMatchingPacks, "No matching Notion packs found for: %s", packID)
	}
	if pageID := ParseNotionSkillURL(u); pageID != "" {
		dir, err := FetchNotionSkillDirectory(pageID)
		if err != nil {
			return nil, err
		}
		return downloadNotionDirectory(dir.URL)
	}
	return nil, nil
}

var notionSelectorRe = regexp.MustCompile(`[^a-z0-9]+`)

func normalizeNotionSelector(v string) string {
	return strings.Trim(notionSelectorRe.ReplaceAllString(strings.ToLower(v), "-"), "-")
}

// FilterNotionPacks selects packs by name slug or id ("*" = all).
func FilterNotionPacks(packs []NotionPack, selectors []string) []NotionPack {
	wantSlug := map[string]bool{}
	wantID := map[string]bool{}
	for _, s := range selectors {
		if s == "*" {
			return packs
		}
		if s != "" {
			wantID[strings.ToLower(s)] = true
		}
		if slug := normalizeNotionSelector(s); slug != "" {
			wantSlug[slug] = true
		}
	}
	var out []NotionPack
	for _, p := range packs {
		slug := normalizeNotionSelector(p.Name)
		if (slug != "" && wantSlug[slug]) || (p.ID != "" && wantID[strings.ToLower(p.ID)]) {
			out = append(out, p)
		}
	}
	return out
}
