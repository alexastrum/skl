package skl

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/quick"
	"unicode/utf8"
)

// Deterministic PRNG helper for reproducible property tests across CI runners.
func newPropRNG(seed int64) *rand.Rand {
	return rand.New(rand.NewSource(seed))
}

func randomBytesFromAlphabet(rng *rand.Rand, alphabet []string, minParts, maxParts int) string {
	n := minParts
	if maxParts > minParts {
		n += rng.Intn(maxParts - minParts + 1)
	}
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(alphabet[rng.Intn(len(alphabet))])
	}
	return b.String()
}

// Property 1 (CWE-150 / #2282 / 2bf0f45):
// StripTerminalEscapes and SanitizeMetadata must remove every terminal escape
// sequence, lone ESC (0x1b), DEL (0x7f), C1 control (U+0080..U+009F and raw
// 0x80..0x9F), and C0 control (except \t and \n in StripTerminalEscapes) on any
// arbitrary byte stream, and both must be idempotent.
func TestProperty_BugHistory_StripTerminalEscapesAndSanitizeMetadata(t *testing.T) {
	t.Parallel()

	tokens := []string{
		"alpha", "beta", " ", "\t", "\n", "\r", "\r\n",
		"\x1b", "\x1b[31m", "\x1b[38;5;196;1m", "\x1b]0;evil\x07",
		"\x1b]8;;https://example.com\x1b\\", "\x1bP1$r\x1b\\", "\x1b^apc\x1b\\",
		"\x1b_pm\x1b\\", "\x1b7", "\x1b(", "\x00", "\x07", "\x08", "\x0b", "\x0c",
		"\x1f", "\x7f", "\u0085", "\u009b", "\xc2\x80", "\xc2\x9f", "\x80", "\x9f",
		"\xff", "\xfe", "café", "日本語", "🦀",
	}

	assertSafeEscapes := func(raw, cleaned string) {
		t.Helper()
		for i := 0; i < len(cleaned); {
			r, size := utf8.DecodeRuneInString(cleaned[i:])
			if r == utf8.RuneError && size == 1 {
				b := cleaned[i]
				if b == 0x1b || b == 0x7f || (b >= 0x80 && b <= 0x9f) ||
					(b < 0x20 && b != '\t' && b != '\n') {
					t.Fatalf("unsafe raw byte 0x%02x in StripTerminalEscapes(%q) -> %q", b, raw, cleaned)
				}
				i++
				continue
			}
			i += size
			if r == 0x1b || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
				(r < 0x20 && r != '\t' && r != '\n') {
				t.Fatalf("unsafe rune U+%04X in StripTerminalEscapes(%q) -> %q", r, raw, cleaned)
			}
		}
		if again := StripTerminalEscapes(cleaned); again != cleaned {
			t.Fatalf("StripTerminalEscapes not idempotent on %q: first=%q second=%q", raw, cleaned, again)
		}
	}

	rng := newPropRNG(2026121101)
	for i := 0; i < 400; i++ {
		raw := randomBytesFromAlphabet(rng, tokens, 1, 18)
		cleaned := StripTerminalEscapes(raw)
		assertSafeEscapes(raw, cleaned)

		meta := SanitizeMetadata(raw)
		assertSafeEscapes(raw, meta)
		if strings.ContainsAny(meta, "\r\n") {
			t.Fatalf("SanitizeMetadata(%q) retained CR/LF: %q", raw, meta)
		}
		if meta != strings.TrimSpace(meta) {
			t.Fatalf("SanitizeMetadata(%q) not trimmed: %q", raw, meta)
		}
		if again := SanitizeMetadata(meta); again != meta {
			t.Fatalf("SanitizeMetadata not idempotent on %q: first=%q second=%q", raw, meta, again)
		}
	}

	if err := quick.Check(func(raw []byte) bool {
		s := string(raw)
		c1 := StripTerminalEscapes(s)
		if StripTerminalEscapes(c1) != c1 {
			return false
		}
		if strings.IndexByte(c1, 0x1b) >= 0 || strings.IndexByte(c1, 0x7f) >= 0 {
			return false
		}
		m1 := SanitizeMetadata(s)
		return SanitizeMetadata(m1) == m1 && !strings.ContainsAny(m1, "\r\n")
	}, &quick.Config{MaxCount: 500, Rand: newPropRNG(2026121102)}); err != nil {
		t.Fatalf("quick.Check failed: %v", err)
	}
}

// Property 2 (07d55c1 / 2214543 / #2722):
// SanitizeName always yields a non-empty, bounded (<=255 bytes), single-segment,
// path-traversal-free identifier that is idempotent and accepted by ValidateRename.
func TestProperty_BugHistory_SanitizeNameAndValidateRename(t *testing.T) {
	t.Parallel()

	corpus := []string{
		"", ".", "..", "...", "../evil", `..\..\evil`, "/etc/passwd", `C:\Windows\System32`,
		"a/b/c", "a\x00b", "My Skill Name!", "---leading---", "...dots...",
		"UPPER.case_123", strings.Repeat("a", 300), strings.Repeat(".", 300),
		"日本語スキル", "skill\nwith\ttabs", ".hidden.", "-dash-",
	}
	rng := newPropRNG(2026121103)
	for i := 0; i < 300; i++ {
		corpus = append(corpus, randomBytesFromAlphabet(rng, []string{
			"a", "Z", "0", ".", "-", "_", "/", `\`, "..", " ", "\x00", ":", "é", "🦀",
		}, 0, 30))
	}

	check := func(in string) {
		t.Helper()
		out := SanitizeName(in)
		if out == "" || len(out) > 255 {
			t.Fatalf("SanitizeName(%q) invalid length %d (%q)", in, len(out), out)
		}
		if out == "." || out == ".." {
			t.Fatalf("SanitizeName(%q) = %q (dot segment)", in, out)
		}
		if strings.ContainsAny(out, `/\:`+"\x00") {
			t.Fatalf("SanitizeName(%q) = %q contains unsafe path character", in, out)
		}
		if strings.HasPrefix(out, ".") || strings.HasPrefix(out, "-") ||
			strings.HasSuffix(out, ".") || strings.HasSuffix(out, "-") {
			t.Fatalf("SanitizeName(%q) = %q has leading/trailing dot or hyphen", in, out)
		}
		for i := 0; i < len(out); i++ {
			c := out[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
				t.Fatalf("SanitizeName(%q) = %q has non-canonical byte 0x%02x", in, out, c)
			}
		}
		if again := SanitizeName(out); again != out {
			t.Fatalf("SanitizeName not idempotent: %q -> %q -> %q", in, out, again)
		}
		if diag := ValidateRename(out, "--rename"); diag != nil {
			t.Fatalf("ValidateRename(%q) rejected sanitized output: %v", out, diag)
		}
	}

	for _, s := range corpus {
		check(s)
	}
	if err := quick.Check(func(s string) bool {
		out := SanitizeName(s)
		return out != "" && len(out) <= 255 && out != "." && out != ".." &&
			!strings.ContainsAny(out, `/\:`+"\x00") &&
			SanitizeName(out) == out &&
			ValidateRename(out, "--rename") == nil
	}, &quick.Config{MaxCount: 400, Rand: newPropRNG(2026121104)}); err != nil {
		t.Fatalf("quick.Check failed: %v", err)
	}
}

// Property 3 (#2582 / 07d55c1):
// ParseSkillsShPaths only emits unique, non-empty, backslash-free, non-root,
// repo-confined relative POSIX paths in first-seen order.
func TestProperty_BugHistory_ParseSkillsShPaths(t *testing.T) {
	t.Parallel()

	candidates := []string{
		"./skills", "./skills/", "./a/b/../c", "./.", "./..", "./../escape",
		"../outside", "/abs/path", "no-dot-slash", `./win\path`, `./a\..\..`,
		"./a//b/", "./tools/skills", "./x/y/z", "", ".", "..",
	}
	rng := newPropRNG(2026121105)

	for i := 0; i < 300; i++ {
		n := rng.Intn(8)
		var quoted []string
		for j := 0; j < n; j++ {
			if rng.Intn(5) == 0 {
				quoted = append(quoted, fmt.Sprintf("%d", rng.Intn(100)))
			} else {
				s := candidates[rng.Intn(len(candidates))]
				quoted = append(quoted, fmt.Sprintf("%q", s))
			}
		}
		raw := `{"paths":[` + strings.Join(quoted, ",") + `]}`
		got := ParseSkillsShPaths(raw)
		seen := map[string]bool{}
		for _, p := range got {
			if p == "" || p == "." || p == ".." {
				t.Fatalf("ParseSkillsShPaths(%s) returned root/dot %q", raw, p)
			}
			if strings.Contains(p, `\`) || strings.HasPrefix(p, "../") || path.IsAbs(p) {
				t.Fatalf("ParseSkillsShPaths(%s) returned unsafe path %q", raw, p)
			}
			if norm := strings.TrimRight(path.Clean("./"+p), "/"); norm != p {
				t.Fatalf("ParseSkillsShPaths(%s) returned unnormalized path %q (clean=%q)", raw, p, norm)
			}
			if seen[p] {
				t.Fatalf("ParseSkillsShPaths(%s) returned duplicate %q", raw, p)
			}
			seen[p] = true
		}
	}
}

func buildTestTar(tb testing.TB, gzipped bool, entries []struct {
	hdr  tar.Header
	body []byte
}) []byte {
	tb.Helper()
	var buf bytes.Buffer
	var tw *tar.Writer
	var gz *gzip.Writer
	if gzipped {
		gz = gzip.NewWriter(&buf)
		tw = tar.NewWriter(gz)
	} else {
		tw = tar.NewWriter(&buf)
	}
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			tb.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		tb.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			tb.Fatal(err)
		}
	}
	return buf.Bytes()
}

// Property 4 (2214543 / #2741 / c73ced6):
// ExtractTarArchive and extractWellKnownTarGz must:
//   - reject every traversal, absolute, drive-letter, NUL, or "."-segment path,
//   - reject every symlink and hardlink entry regardless of position,
//   - reject archives exceeding maxBytes or maxEntries (including gzip bombs),
//   - strip setuid/setgid/sticky bits and preserve exec bit (0755 vs 0644) on POSIX.
func TestProperty_BugHistory_ArchiveSafetyAndPermissions(t *testing.T) {
	t.Parallel()

	unsafePaths := []string{
		"../escape.txt", "a/../../escape.txt", "/etc/passwd", `\etc\passwd`,
		"C:/evil.txt", "C:evil.txt", "d:rel", "a/./b.txt", ".", "./.",
		"dir/../outside", "sub\\..\\..\\x",
	}
	if _, ok := validateTarPath("foo\x00bar"); ok {
		t.Fatalf("validateTarPath accepted NUL byte")
	}
	rng := newPropRNG(2026121106)

	for _, gz := range []bool{false, true} {
		for _, unsafe := range unsafePaths {
			dest := filepath.Join(t.TempDir(), "out")
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			// Put unsafe entry after a benign entry to test multi-entry scanning.
			archive := buildTestTar(t, gz, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "SKILL.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: []byte("ok")},
				{hdr: tar.Header{Name: unsafe, Mode: 0o644, Typeflag: tar.TypeReg}, body: []byte("bad")},
			})
			err := ExtractTarArchive(bytes.NewReader(archive), dest, gz, 1<<20, 50)
			if err == nil {
				t.Fatalf("ExtractTarArchive(gz=%v) accepted unsafe path %q", gz, unsafe)
			}
			if _, ok := validateTarPath(unsafe); ok && !fpHasDotSegment(strings.TrimPrefix(strings.ReplaceAll(unsafe, `\`, "/"), "./")) {
				t.Fatalf("validateTarPath(%q) returned ok=true unexpectedly", unsafe)
			}
		}

		// Link entries (symlink/hardlink) must always be rejected with CodeArchiveLinkEntry.
		for _, linkType := range []byte{tar.TypeSymlink, tar.TypeLink} {
			dest := filepath.Join(t.TempDir(), "out")
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			archive := buildTestTar(t, gz, []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "SKILL.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: []byte("ok")},
				{hdr: tar.Header{Name: "badlink", Linkname: "/etc/passwd", Mode: 0o777, Typeflag: linkType}},
			})
			err := ExtractTarArchive(bytes.NewReader(archive), dest, gz, 1<<20, 50)
			if !IsDiagnostic(err, CodeArchiveLinkEntry) {
				t.Fatalf("ExtractTarArchive(gz=%v, type=%c) = %v, want %s", gz, linkType, err, CodeArchiveLinkEntry)
			}
			if _, lerr := os.Lstat(filepath.Join(dest, "badlink")); !os.IsNotExist(lerr) {
				t.Fatalf("link entry was materialized on disk")
			}
		}
	}

	// Well-known tar.gz link rejection & missing SKILL.md rejection & truncation rejection.
	wkLink := buildTestTar(t, true, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "SKILL.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: []byte("ok")},
		{hdr: tar.Header{Name: "link", Linkname: "SKILL.md", Mode: 0o777, Typeflag: tar.TypeSymlink}},
	})
	if _, err := extractWellKnownTarGz(wkLink); !IsDiagnostic(err, CodeArchiveLinkEntry) {
		t.Fatalf("extractWellKnownTarGz symlink err = %v, want %s", err, CodeArchiveLinkEntry)
	}
	wkNoSkill := buildTestTar(t, true, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "README.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: []byte("hi")},
	})
	if _, err := extractWellKnownTarGz(wkNoSkill); err == nil {
		t.Fatalf("extractWellKnownTarGz accepted archive without SKILL.md")
	}

	// Property: randomized file modes & counts enforce maxBytes, maxEntries, and mode masking.
	for i := 0; i < 40; i++ {
		nFiles := 1 + rng.Intn(6)
		var ents []struct {
			hdr  tar.Header
			body []byte
		}
		wantModes := map[string]os.FileMode{}
		var totalBytes int64
		for j := 0; j < nFiles; j++ {
			name := fmt.Sprintf("sub/file-%d.sh", j)
			mode := int64(rng.Intn(0o7777 + 1))
			body := make([]byte, rng.Intn(512)+1)
			rng.Read(body)
			totalBytes += int64(len(body))
			want := os.FileMode(0o644)
			if mode&0o111 != 0 {
				want = 0o755
			}
			wantModes[name] = want
			ents = append(ents, struct {
				hdr  tar.Header
				body []byte
			}{
				hdr:  tar.Header{Name: name, Mode: mode, Typeflag: tar.TypeReg},
				body: body,
			})
		}
		gz := i%2 == 0
		archive := buildTestTar(t, gz, ents)
		dest := filepath.Join(t.TempDir(), "extract")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ExtractTarArchive(bytes.NewReader(archive), dest, gz, totalBytes, nFiles); err != nil {
			t.Fatalf("ExtractTarArchive exact limit failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			for name, want := range wantModes {
				st, err := os.Stat(filepath.Join(dest, filepath.FromSlash(name)))
				if err != nil {
					t.Fatal(err)
				}
				if st.Mode().Perm() != want || st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
					t.Fatalf("%s mode = %v, want %v (no setuid/setgid/sticky)", name, st.Mode(), want)
				}
			}
		}
		// One byte or one entry tighter must fail with CodeArchiveTooLarge or CodeArchiveTooManyFiles.
		if totalBytes > 1 {
			destSmall := filepath.Join(t.TempDir(), "small")
			_ = os.MkdirAll(destSmall, 0o755)
			err := ExtractTarArchive(bytes.NewReader(archive), destSmall, gz, totalBytes-1, nFiles)
			if !IsDiagnostic(err, CodeArchiveTooLarge) {
				t.Fatalf("expected %s for maxBytes=%d, got %v", CodeArchiveTooLarge, totalBytes-1, err)
			}
		}
		if nFiles > 1 {
			destFew := filepath.Join(t.TempDir(), "few")
			_ = os.MkdirAll(destFew, 0o755)
			err := ExtractTarArchive(bytes.NewReader(archive), destFew, gz, totalBytes, nFiles-1)
			if !IsDiagnostic(err, CodeArchiveTooManyFiles) {
				t.Fatalf("expected %s for maxEntries=%d, got %v", CodeArchiveTooManyFiles, nFiles-1, err)
			}
		}
	}
}

// Property 5 (2214543 / c73ced6):
// CleanupTempDir refuses to delete TMPDIR itself, prefix-siblings (TMPDIR-sibling),
// traversal paths, or symlinked parents escaping TMPDIR; and removes only a leaf symlink.
func TestProperty_BugHistory_CleanupTempDirConfinement(t *testing.T) {
	base := t.TempDir()
	tmpRoot := filepath.Join(base, "tmp-root")
	outside := filepath.Join(base, "outside")
	sibling := tmpRoot + "-sibling"
	for _, d := range []string{tmpRoot, outside, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, tmpRoot)
	}
	sentinelOut := filepath.Join(outside, "keep.txt")
	sentinelSib := filepath.Join(sibling, "keep.txt")
	for _, f := range []string{sentinelOut, sentinelSib} {
		if err := os.WriteFile(f, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	refusedTargets := []string{
		tmpRoot,
		tmpRoot + string(filepath.Separator),
		outside,
		sibling,
		filepath.Join(tmpRoot, "..", "outside"),
		filepath.Join(tmpRoot, "..", filepath.Base(sibling)),
		base,
	}
	if runtime.GOOS != "windows" {
		escapeParent := filepath.Join(tmpRoot, "parent-link")
		if err := os.Symlink(outside, escapeParent); err == nil {
			childInOutside := filepath.Join(outside, "nested")
			_ = os.MkdirAll(childInOutside, 0o755)
			_ = os.WriteFile(filepath.Join(childInOutside, "keep.txt"), []byte("precious"), 0o644)
			refusedTargets = append(refusedTargets, filepath.Join(escapeParent, "nested"))
		}
	}

	for _, target := range refusedTargets {
		err := CleanupTempDir(target)
		if !IsDiagnostic(err, CodeCleanupOutsideTempDir) {
			t.Fatalf("CleanupTempDir(%q) = %v, want %s", target, err, CodeCleanupOutsideTempDir)
		}
	}
	for _, f := range []string{sentinelOut, sentinelSib} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("CleanupTempDir deleted protected file %s: %v", f, err)
		}
	}

	// Leaf symlink inside tmpRoot pointing outside: deletes link only, never target.
	if runtime.GOOS != "windows" {
		leaf := filepath.Join(tmpRoot, "leaf-link")
		if err := os.Symlink(outside, leaf); err != nil {
			t.Fatal(err)
		}
		if err := CleanupTempDir(leaf); err != nil {
			t.Fatalf("CleanupTempDir(leaf) failed: %v", err)
		}
		if _, err := os.Lstat(leaf); !os.IsNotExist(err) {
			t.Fatalf("leaf symlink still exists")
		}
		if _, err := os.Stat(sentinelOut); err != nil {
			t.Fatalf("leaf symlink removal followed symlink and deleted outside target: %v", err)
		}
	}
}

// Property 6 (2214543 / #2925):
// CloneRepo rejects any option-like cloneURL or ref (leading '-') and any ext:: transport,
// and SanitizeSubpath rejects any '..' segment regardless of slash direction.
func TestProperty_BugHistory_CloneAndSubpathHardening(t *testing.T) {
	t.Parallel()

	rng := newPropRNG(2026121107)
	prefixes := []string{"-", "--", "--upload-pack=", "-c", "--config="}
	urls := []string{
		"evil", "https://github.com/a/b", "git@github.com:a/b.git", "upload-pack=sh",
	}
	for i := 0; i < 100; i++ {
		badURL := prefixes[rng.Intn(len(prefixes))] + urls[rng.Intn(len(urls))]
		if _, err := CloneRepo(badURL, ""); !IsDiagnostic(err, CodeGitCloneFailed) {
			t.Fatalf("CloneRepo(%q, \"\") = %v, want %s", badURL, err, CodeGitCloneFailed)
		}
		badRef := prefixes[rng.Intn(len(prefixes))] + "branch"
		if _, err := CloneRepo("https://github.com/owner/repo.git", badRef); !IsDiagnostic(err, CodeGitCloneFailed) {
			t.Fatalf("CloneRepo(valid, %q) = %v, want %s", badRef, err, CodeGitCloneFailed)
		}
	}

	for _, ext := range []string{"ext::sh -c id", "EXT::foo", "Ext::bar", "ext::%20cmd"} {
		if _, err := CloneRepo(ext, ""); !IsDiagnostic(err, CodeUnsupportedGitTransport) {
			t.Fatalf("CloneRepo(%q) = %v, want %s", ext, err, CodeUnsupportedGitTransport)
		}
	}

	for i := 0; i < 100; i++ {
		sep := "/"
		if i%2 == 1 {
			sep = `\`
		}
		parts := []string{"skills", "..", "secret"}
		if i%3 == 0 {
			parts = []string{"..", "secret"}
		} else if i%3 == 1 {
			parts = []string{"a", "b", ".."}
		}
		sub := strings.Join(parts, sep)
		if _, err := SanitizeSubpath(sub); !IsDiagnostic(err, CodeUnsafeSubpath) {
			t.Fatalf("SanitizeSubpath(%q) = %v, want %s", sub, err, CodeUnsafeSubpath)
		}
	}
}

// Property 7 (#2652 / 2214543):
// Escaping symlinks (for SKILL.md or nested supporting files) and cyclic symlinks
// must never leak outside content in CopySkillDirectory, ParseSkillMd, or MaterializeUseSkill.
func TestProperty_BugHistory_SkillSymlinkConfinement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	t.Parallel()

	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outside, "secret.md")
	outsideSkill := filepath.Join(outside, "OUTSIDE_SKILL.md")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET_DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideSkill, []byte("---\nname: leaked\ndescription: leaked desc\n---\nSECRET_BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Case A: SKILL.md is a symlink escaping the skill dir.
	escapedSkillDir := filepath.Join(root, "escaped-skill")
	if err := os.MkdirAll(escapedSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSkill, filepath.Join(escapedSkillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if fpHasSkillMd(escapedSkillDir) {
		t.Fatalf("fpHasSkillMd returned true for escaping SKILL.md symlink")
	}
	if _, err := ParseSkillMd(filepath.Join(escapedSkillDir, "SKILL.md"), true); !IsDiagnostic(err, CodeSymlinkOutsideSkill) {
		t.Fatalf("ParseSkillMd escaping symlink = %v, want %s", err, CodeSymlinkOutsideSkill)
	}
	// Even if caller supplies crafted Skill.RawContent, MaterializeUseSkill must not leak it.
	if _, err := MaterializeUseSkill(Skill{Name: "escaped", Path: escapedSkillDir, RawContent: "LEAKED_RAW"}, "escaped"); !IsDiagnostic(err, CodeNoValidSkills) {
		t.Fatalf("MaterializeUseSkill with escaping SKILL.md = %v, want %s", err, CodeNoValidSkills)
	}

	// Case B: Nested escaping symlinks, broken symlinks, and cyclic directory symlinks.
	skillDir := filepath.Join(root, "complex-skill")
	subA := filepath.Join(skillDir, "a")
	subB := filepath.Join(skillDir, "b")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: safe-skill\ndescription: safe\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subA, "local.txt"), []byte("internal-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Internal link (allowed), escaping link (must be skipped), broken link (skipped), cycle A<->B (must terminate).
	if err := os.Symlink(filepath.Join(subA, "local.txt"), filepath.Join(subB, "internal-link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(subA, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(skillDir, "does-not-exist"), filepath.Join(subA, "broken.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(subB, filepath.Join(subA, "to-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(subA, filepath.Join(subB, "to-a")); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(root, "copied")
	if err := CopySkillDirectory(skillDir, dest, "", false); err != nil {
		t.Fatalf("CopySkillDirectory failed on cyclic/escaping tree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "a", "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink was copied into %s", dest)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "b", "internal-link.txt")); err != nil || string(got) != "internal-ok" {
		t.Fatalf("internal symlink was not dereferenced: got %q, err=%v", string(got), err)
	}
	if _, err := ComputeSkillFolderHash(skillDir); err != nil {
		t.Fatalf("ComputeSkillFolderHash failed on cyclic/escaping tree: %v", err)
	}
}

func buildTestZip(tb testing.TB, entries []struct {
	name    string
	mode    os.FileMode
	body    []byte
	encrypt bool
}) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		if e.encrypt {
			hdr.Flags |= 0x1
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := w.Write(e.body); err != nil {
			tb.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

// Property 8 (f53878f / 2214543 / ReadZipArchive):
// ReadZipArchive rejects unsafe/traversal/drive paths, symlink entries,
// encrypted entries, and archives exceeding maxExtractedBytes or maxEntries.
func TestProperty_BugHistory_ZipArchiveSafety(t *testing.T) {
	t.Parallel()
	rng := newPropRNG(2026121120)

	for _, unsafe := range []string{"../evil.txt", "a/../../b", "/abs/file", `C:\evil`, "C:rel", `sub\..\..`} {
		z := buildTestZip(t, []struct {
			name    string
			mode    os.FileMode
			body    []byte
			encrypt bool
		}{
			{name: "SKILL.md", mode: 0o644, body: []byte("ok")},
			{name: unsafe, mode: 0o644, body: []byte("bad")},
		})
		if _, err := ReadZipArchive(z, 1<<20, 50); !IsDiagnostic(err, CodeArchiveUnsafePath) {
			t.Fatalf("ReadZipArchive(%q) = %v, want %s", unsafe, err, CodeArchiveUnsafePath)
		}
	}

	// Symlink entry in ZIP must return CodeArchiveLinkEntry.
	symZip := buildTestZip(t, []struct {
		name    string
		mode    os.FileMode
		body    []byte
		encrypt bool
	}{
		{name: "link", mode: os.ModeSymlink | 0o777, body: []byte("/etc/passwd")},
	})
	if _, err := ReadZipArchive(symZip, 1<<20, 50); !IsDiagnostic(err, CodeArchiveLinkEntry) {
		t.Fatalf("ReadZipArchive symlink = %v, want %s", err, CodeArchiveLinkEntry)
	}

	// Encrypted entry flag must return CodeArchiveEncryptedEntry.
	encZip := buildTestZip(t, []struct {
		name    string
		mode    os.FileMode
		body    []byte
		encrypt bool
	}{
		{name: "secret.txt", mode: 0o644, body: []byte("x"), encrypt: true},
	})
	if _, err := ReadZipArchive(encZip, 1<<20, 50); !IsDiagnostic(err, CodeArchiveEncryptedEntry) {
		t.Fatalf("ReadZipArchive encrypted = %v, want %s", err, CodeArchiveEncryptedEntry)
	}

	// Randomized valid ZIPs respect exact byte & entry bounds.
	for i := 0; i < 30; i++ {
		n := 1 + rng.Intn(5)
		var ents []struct {
			name    string
			mode    os.FileMode
			body    []byte
			encrypt bool
		}
		var total int64
		for j := 0; j < n; j++ {
			b := make([]byte, 16+rng.Intn(128))
			rng.Read(b)
			total += int64(len(b))
			ents = append(ents, struct {
				name    string
				mode    os.FileMode
				body    []byte
				encrypt bool
			}{name: fmt.Sprintf("dir/f%d.txt", j), mode: 0o644, body: b})
		}
		z := buildTestZip(t, ents)
		got, err := ReadZipArchive(z, total, n)
		if err != nil || len(got) != n {
			t.Fatalf("ReadZipArchive exact bounds failed: len=%d err=%v", len(got), err)
		}
		if _, err := ReadZipArchive(z, total-1, n); !IsDiagnostic(err, CodeArchiveTooLarge) {
			t.Fatalf("ReadZipArchive(maxBytes=%d) = %v, want %s", total-1, err, CodeArchiveTooLarge)
		}
		if n > 1 {
			if _, err := ReadZipArchive(z, total, n-1); !IsDiagnostic(err, CodeArchiveTooManyFiles) {
				t.Fatalf("ReadZipArchive(maxEntries=%d) = %v, want %s", n-1, err, CodeArchiveTooManyFiles)
			}
		}
	}
}
