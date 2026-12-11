package skl

import (
	"archive/tar"
	"bytes"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzBugHistory_StripTerminalEscapesAndSanitizeName(f *testing.F) {
	seeds := []string{
		"",
		"\x1b[31mred\x1b[0m",
		"\x1b]0;title\x07body",
		"\x1bP1$r\x1b\\",
		"\x1blone",
		"\xc2\x85\x9f\x7f\x00\r\n",
		"../../etc/passwd",
		`C:\Windows\System32`,
		strings.Repeat("a", 300),
		"...",
		"---",
		"日本語スキル",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c1 := StripTerminalEscapes(s)
		if StripTerminalEscapes(c1) != c1 {
			t.Fatalf("StripTerminalEscapes not idempotent on %q", s)
		}
		if strings.IndexByte(c1, 0x1b) >= 0 || strings.IndexByte(c1, 0x7f) >= 0 {
			t.Fatalf("unsafe byte left in %q -> %q", s, c1)
		}
		m1 := SanitizeMetadata(s)
		if SanitizeMetadata(m1) != m1 || strings.ContainsAny(m1, "\r\n") {
			t.Fatalf("SanitizeMetadata invariant failed on %q -> %q", s, m1)
		}
		name := SanitizeName(s)
		if name == "" || len(name) > 255 || name == "." || name == ".." ||
			strings.ContainsAny(name, `/\:`+"\x00") ||
			SanitizeName(name) != name ||
			ValidateRename(name, "--rename") != nil {
			t.Fatalf("SanitizeName invariant failed on %q -> %q", s, name)
		}
	})
}

func FuzzBugHistory_ParseSkillsShPaths(f *testing.F) {
	seeds := []string{
		`{"paths":["./skills","./tools/skills/","../escape","./a\\..\\b","./."]}`,
		`{"paths":[]}`,
		`null`,
		`{"paths":["./a/b/../c","./a/c"]}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got := ParseSkillsShPaths(raw)
		seen := map[string]bool{}
		for _, p := range got {
			if p == "" || p == "." || p == ".." || strings.Contains(p, `\`) ||
				strings.HasPrefix(p, "../") || path.IsAbs(p) || seen[p] {
				t.Fatalf("ParseSkillsShPaths(%q) emitted invalid/dup path %q", raw, p)
			}
			if norm := strings.TrimRight(path.Clean("./"+p), "/"); norm != p {
				t.Fatalf("ParseSkillsShPaths(%q) emitted unnormalized %q", raw, p)
			}
			seen[p] = true
		}
	})
}

func FuzzBugHistory_ParseFrontmatterAndValidate(f *testing.F) {
	seeds := []string{
		"---\nname: alpha\ndescription: desc\n---\n# body\n",
		"\uFEFF---\r\nname: alpha\r\ndescription: desc\r\n---\r\n# body\r\n",
		"---\n\n---\n",
		"---\n---\n",
		"---\nname: \"   \"\ndescription: ok\n---\n",
		"---js\nconsole.log(1)\n---\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		data, _, err := ParseFrontmatter(raw)
		if err != nil {
			return
		}
		if name, desc, verr := ValidateSkillMetadata(data); verr == nil {
			if name == "" || desc == "" ||
				strings.ContainsAny(name, "\r\n") || strings.ContainsAny(desc, "\r\n") ||
				strings.IndexByte(name, 0x1b) >= 0 || strings.IndexByte(desc, 0x1b) >= 0 {
				t.Fatalf("ValidateSkillMetadata returned unsanitized values (%q, %q)", name, desc)
			}
		}
	})
}

func FuzzBugHistory_ParseCLIArgs(f *testing.F) {
	seeds := []string{
		"-gy\x00--rename=alpha\x00owner/repo",
		"-a\x00claude-code\x00--skill\x00s1\x00s2\x00--\x00--global\x00-gy",
		"--unknown\x00-a=\x00--rename",
		"-a\x00bogus",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	spec := map[string]CLIOptionSpec{
		"global": {Type: CLIOptionBoolean, Short: "g"},
		"yes":    {Type: CLIOptionBoolean, Short: "y"},
		"agent":  {Type: CLIOptionList, Short: "a", Value: "an agent name"},
		"skill":  {Type: CLIOptionList, Short: "s", Value: "a skill name"},
		"rename": {Type: CLIOptionString, Short: "r", Value: "a skill name"},
	}
	f.Fuzz(func(t *testing.T, joined string) {
		args := strings.Split(joined, "\x00")
		res := ParseCLIArgs(args, spec)
		_ = ParseAddCLIOptions(args)
		_ = ParseUpdateOptions(args)
		_ = ParseSyncOptions(args)
		if res.SawTerminator {
			// Ensure `--` never left TrailingListOption set.
			if res.TrailingListOption != "" {
				t.Fatalf("SawTerminator=true yet TrailingListOption=%q", res.TrailingListOption)
			}
		}
	})
}

func FuzzBugHistory_DecodeUTF8WHATWG(f *testing.F) {
	seeds := [][]byte{
		{},
		[]byte("hello world"),
		{0x61, 0xe2, 0x82, 0x41, 0xff, 0xff},
		{0xed, 0xa0, 0x80}, // UTF-16 surrogate
		{0xf4, 0x90, 0x80, 0x80},
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		out := decodeUTF8WHATWG(raw)
		if !utf8.ValidString(out) {
			t.Fatalf("decodeUTF8WHATWG(%x) produced invalid UTF-8 %q", raw, out)
		}
		if utf8.Valid(raw) && out != string(raw) {
			t.Fatalf("decodeUTF8WHATWG(%q) modified valid UTF-8 to %q", string(raw), out)
		}
	})
}

func FuzzBugHistory_ExtractTarArchive(f *testing.F) {
	validTar := buildTestTar(f, false, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "SKILL.md", Mode: 0o755, Typeflag: tar.TypeReg}, body: []byte("# hi\n")},
	})
	f.Add(validTar, false)
	f.Add([]byte("not a tar archive"), false)
	f.Add([]byte{0x1f, 0x8b, 0x08, 0x00}, true)

	f.Fuzz(func(t *testing.T, data []byte, gz bool) {
		dest := filepath.Join(t.TempDir(), "out")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = ExtractTarArchive(bytes.NewReader(data), dest, gz, 64*1024, 32)
		// Invariant: nothing may ever escape dest.
		_ = filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				t.Fatalf("ExtractTarArchive created symlink %s", p)
			}
			if !fpIsPathWithin(dest, p) {
				t.Fatalf("ExtractTarArchive wrote outside dest: %s", p)
			}
			return nil
		})
	})
}

func FuzzBugHistory_ParseSource(f *testing.F) {
	seeds := []string{
		"owner/repo",
		"owner/repo/sub/dir@skill",
		"github:owner/repo#main@skill",
		"gitlab:group/sub/repo#dev",
		"https://github.com/owner/repo/tree/main/skills/a",
		"https://mirror.example.com/github.com/owner/repo/tree/main/skills/a",
		"git@github.com:owner/repo/tree/dev/sub",
		"https://example.com/.well-known/skills/index.json",
		"./local/path",
		`..\win\rel`,
		"https://github.com/owner/repo/archive/refs/heads/main.zip",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	cwd := f.TempDir()
	f.Fuzz(func(t *testing.T, raw string) {
		if strings.ContainsRune(raw, 0) {
			return
		}
		parsed, err := ParseSource(raw, ParseSourceOptions{Cwd: cwd, GitHubHost: "github.com"})
		if err != nil {
			return
		}
		// Subpath must never contain '..' segments.
		for _, seg := range strings.Split(strings.ReplaceAll(parsed.Subpath, `\`, "/"), "/") {
			if seg == ".." {
				t.Fatalf("ParseSource(%q) returned unsafe Subpath %q", raw, parsed.Subpath)
			}
		}
	})
}

func FuzzBugHistory_ReadZipArchive(f *testing.F) {
	validZip := buildTestZip(f, []struct {
		name    string
		mode    os.FileMode
		body    []byte
		encrypt bool
	}{
		{name: "SKILL.md", mode: 0o644, body: []byte("# zip skill\n")},
	})
	f.Add(validZip)
	f.Add([]byte("PK\x05\x06" + strings.Repeat("\x00", 18)))
	f.Add([]byte("not a zip"))

	f.Fuzz(func(t *testing.T, data []byte) {
		files, err := ReadZipArchive(data, 64*1024, 32)
		if err != nil {
			return
		}
		for name := range files {
			if _, ok := normalizeZipPath(name); !ok {
				t.Fatalf("ReadZipArchive emitted unsafe path %q", name)
			}
		}
	})
}
