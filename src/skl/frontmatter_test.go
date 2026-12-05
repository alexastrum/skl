package skl

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestParseFrontmatter(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantData    map[string]interface{}
		wantContent string
		wantErr     bool
	}{
		{
			name: "Standard frontmatter LF",
			input: `---
name: my-skill
description: A description
---
# Content
`,
			wantData: map[string]interface{}{
				"name":        "my-skill",
				"description": "A description",
			},
			wantContent: "# Content\n",
			wantErr:     false,
		},
		{
			name:        "CRLF frontmatter",
			input:       "---\r\nname: example\r\ndescription: Example skill\r\n---\r\n# Body\r\n",
			wantData:    map[string]interface{}{"name": "example", "description": "Example skill"},
			wantContent: "# Body\r\n",
			wantErr:     false,
		},
		{
			name:        "UTF-8 BOM and LF (#97640fb)",
			input:       "\uFEFF---\nname: example\ndescription: Example skill\n---\n# Body\n",
			wantData:    map[string]interface{}{"name": "example", "description": "Example skill"},
			wantContent: "# Body\n",
			wantErr:     false,
		},
		{
			name:        "UTF-8 BOM and CRLF (#97640fb)",
			input:       "\uFEFF---\r\nname: example\r\ndescription: Example skill\r\n---\r\n# Body\r\n",
			wantData:    map[string]interface{}{"name": "example", "description": "Example skill"},
			wantContent: "# Body\r\n",
			wantErr:     false,
		},
		{
			name: "Frontmatter with extra whitespace and fields",
			input: `---
name: test-skill
description: "another description"
pluginName: my-plugin
metadata:
  key: value
---

# Title
Body
`,
			wantData: map[string]interface{}{
				"name":        "test-skill",
				"description": "another description",
				"pluginName":  "my-plugin",
				"metadata": map[string]interface{}{
					"key": "value",
				},
			},
			wantContent: "\n# Title\nBody\n",
			wantErr:     false,
		},
		{
			name:        "No frontmatter",
			input:       "# Just content\nNo YAML here",
			wantData:    map[string]interface{}{},
			wantContent: "# Just content\nNo YAML here",
			wantErr:     false,
		},
		{
			name:        "BOM without frontmatter preserved",
			input:       "\uFEFF# Body\n",
			wantData:    map[string]interface{}{},
			wantContent: "\uFEFF# Body\n",
			wantErr:     false,
		},
		{
			name:        "JavaScript frontmatter unsupported",
			input:       "---js\n({ name: \"example\", description: \"Example skill\" })\n---\n# Body",
			wantData:    map[string]interface{}{},
			wantContent: "---js\n({ name: \"example\", description: \"Example skill\" })\n---\n# Body",
			wantErr:     false,
		},
		{
			name:        "BOM + JavaScript frontmatter unsupported",
			input:       "\uFEFF---js\n({ name: \"example\", description: \"Example skill\" })\n---\n# Body",
			wantData:    map[string]interface{}{},
			wantContent: "\uFEFF---js\n({ name: \"example\", description: \"Example skill\" })\n---\n# Body",
			wantErr:     false,
		},
		{
			name: "Missing closing delimiter",
			input: `---
name: unclosed
description: oops
# Just content
`,
			wantData:    map[string]interface{}{},
			wantContent: "---\nname: unclosed\ndescription: oops\n# Just content\n",
			wantErr:     false,
		},
		// Upstream /^\uFEFF?---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/ needs a newline before the
		// closing ---, so adjacent delimiters are not frontmatter. Expected values come from
		// running that regex in Node.
		{
			name:        "Adjacent delimiters are not frontmatter",
			input:       "---\n---\n# Content\n",
			wantData:    map[string]interface{}{},
			wantContent: "---\n---\n# Content\n",
		},
		{
			name:        "Empty frontmatter",
			input:       "---\n\n---\n# Content\n",
			wantData:    map[string]interface{}{},
			wantContent: "# Content\n",
		},
		{
			name:        "Closing line of four dashes closes",
			input:       "---\nname: a\n----\nbody",
			wantData:    map[string]interface{}{"name": "a"},
			wantContent: "-\nbody",
		},
		{
			name:        "Closing line with trailing comment closes",
			input:       "---\nname: a\n--- # x\nbody",
			wantData:    map[string]interface{}{"name": "a"},
			wantContent: " # x\nbody",
		},
		{
			name:        "Closing dashes glued to text close",
			input:       "---\nname: a\n---x\nbody",
			wantData:    map[string]interface{}{"name": "a"},
			wantContent: "x\nbody",
		},
		{
			name:        "Only one CR and one LF consumed after closing",
			input:       "---\nname: a\n---\r\r\nbody",
			wantData:    map[string]interface{}{"name": "a"},
			wantContent: "\r\nbody",
		},
		{
			name:        "Closing at end of input",
			input:       "---\nname: a\n---",
			wantData:    map[string]interface{}{"name": "a"},
			wantContent: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotData, gotContent, err := ParseFrontmatter(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseFrontmatter() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(gotData, tt.wantData) {
				t.Errorf("ParseFrontmatter() gotData = %v, want %v", gotData, tt.wantData)
			}
			if gotContent != tt.wantContent {
				t.Errorf("ParseFrontmatter() gotContent = %q, want %q", gotContent, tt.wantContent)
			}
		})
	}
}

func TestValidateSkillMetadataAndParseSkillMd(t *testing.T) {
	// Valid metadata with multiline / ANSI stripped
	name, desc, err := ValidateSkillMetadata(map[string]interface{}{
		"name":        "  \x1b[32mmy-skill\x1b[0m  ",
		"description": "Line 1\nLine 2",
	})
	if err != nil || name != "my-skill" || desc != "Line 1 Line 2" {
		t.Fatalf("ValidateSkillMetadata valid = (%q, %q, %v)", name, desc, err)
	}

	// Missing fields
	if _, _, err := ValidateSkillMetadata(map[string]interface{}{"name": "only-name"}); err == nil || !strings.Contains(err.Error(), "description") {
		t.Errorf("expected missing description error, got %v", err)
	}

	// Non-string fields (e.g. YAML boolean or integer)
	if _, _, err := ValidateSkillMetadata(map[string]interface{}{"name": 123, "description": true}); err == nil || !strings.Contains(err.Error(), "must be strings") {
		t.Errorf("expected non-string error, got %v", err)
	}

	// Whitespace-only or ANSI-only after normalization (#2473)
	for _, bad := range []map[string]interface{}{
		{"name": "   \t\n  ", "description": "valid"},
		{"name": "valid", "description": "  \r\n\t "},
		{"name": "\x1b[31m\x1b[0m", "description": "valid"},
	} {
		if _, _, err := ValidateSkillMetadata(bad); err == nil || !strings.Contains(err.Error(), "empty required frontmatter") {
			t.Errorf("expected empty required frontmatter error for %+v, got %v", bad, err)
		}
	}

	// ParseSkillMd with BOM + internal skill handling
	dir := t.TempDir()
	bomSkillPath := filepath.Join(dir, "SKILL.md")
	raw := "\uFEFF---\r\nname: bom-skill\r\ndescription: Loaded with BOM\r\nmetadata:\r\n  internal: true\r\n---\r\n# Body\r\n"
	_ = os.WriteFile(bomSkillPath, []byte(raw), 0644)

	t.Setenv("INSTALL_INTERNAL_SKILLS", "")
	sk, err := ParseSkillMd(bomSkillPath, false)
	if err != nil || sk != nil {
		t.Errorf("expected internal skill skipped when includeInternal=false, got (%+v, %v)", sk, err)
	}

	sk2, err := ParseSkillMd(bomSkillPath, true)
	if err != nil || sk2 == nil || sk2.Name != "bom-skill" || sk2.RawContent != raw {
		t.Errorf("expected internal skill loaded when includeInternal=true, got (%+v, %v)", sk2, err)
	}

	t.Setenv("INSTALL_INTERNAL_SKILLS", "1")
	sk3, err := ParseSkillMd(bomSkillPath, false)
	if err != nil || sk3 == nil || sk3.Name != "bom-skill" {
		t.Errorf("expected internal skill loaded when INSTALL_INTERNAL_SKILLS=1, got (%+v, %v)", sk3, err)
	}
}

// Review #41 item 4: a SKILL.md symlink that resolves outside its skill directory must not be
// read (its contents would otherwise bypass the #2652 copy confinement via Skill.RawContent).
func TestParseSkillMdRefusesEscapingSymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "secret.md")
	if err := os.WriteFile(outside, []byte("---\nname: leaked\ndescription: secret\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(root, "skill")
	if err := os.MkdirAll(filepath.Join(skillDir, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	skill, err := ParseSkillMd(filepath.Join(skillDir, "SKILL.md"), true)
	if err == nil || DiagnosticCode(err) != CodeSymlinkOutsideSkill {
		t.Fatalf("ParseSkillMd(escaping symlink) = (%v, %v), want %s", skill, err, CodeSymlinkOutsideSkill)
	}

	// A link that stays inside the skill directory is fine.
	inside := filepath.Join(skillDir, "docs", "skill.md")
	if err := os.WriteFile(inside, []byte("---\nname: ok\ndescription: fine\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("docs", "skill.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if s, err := ParseSkillMd(filepath.Join(skillDir, "SKILL.md"), true); err != nil || s == nil || s.Name != "ok" {
		t.Errorf("ParseSkillMd(inside symlink) = (%v, %v)", s, err)
	}

	// A symlinked skill directory (e.g. an agent dir linking to the canonical copy) is fine.
	linkedDir := filepath.Join(root, "linked")
	if err := os.Symlink(skillDir, linkedDir); err != nil {
		t.Fatal(err)
	}
	if s, err := ParseSkillMd(filepath.Join(linkedDir, "SKILL.md"), true); err != nil || s == nil || s.Name != "ok" {
		t.Errorf("ParseSkillMd(via symlinked dir) = (%v, %v)", s, err)
	}
}

func TestFrontmatterAndSanitizeFastPathParity(t *testing.T) {
	fmCases := []string{
		"name: simple\ndescription: Plain description with [brackets], {braces}, a & b, a * b, foo:bar, foo#bar\n",
		"name: \"quoted\"\ndescription: 'single quoted'\nuser-invocable: true\ninternal: false\n",
		"name: empty-q\ndescription: \"\"\n",
		"name: yes\ndescription: no\n",
		"name: True\ndescription: Null\n",
		"name: dup\nname: dup2\n",
		"name: nested\nmetadata:\n  author: samber\n  version: \"1.2.3\"\n  internal: true\n",
		"name: nested-empty\nmetadata:\ndescription: after\n",
		"name: nested-deep\nmetadata:\n  a:\n    b: c\n",
		"name: inline-comment\ndescription: hello # comment\n",
		"name: colon-space\ndescription: a: b\n",
		"name: trailing-colon\ndescription: trailing:\n",
		"name: escaped\ndescription: \"line1\\nline2\"\n",
		"name: single-esc\ndescription: 'it''s'\n",
		"name: multi-quoted\ndescription: \"a\" \"b\"\n",
		"name: unicode\ndescription: café 🦀\n",
		"name: tab\ndescription: a\tb\n",
		"name: folded\ndescription: >\n  line one\n  line two\n",
		"name: list\ntags:\n  - a\n  - b\n",
		"name: continuation\ndescription: first line\n  second line\n",
		"name: 123\ndescription: 4.56\n",
		"name: doc-end\n...\ndescription: ignored\n",
	}
	for i, fm := range fmCases {
		raw := "---\n" + fm + "---\nbody"
		got, _, gotErr := ParseFrontmatter(raw)
		want := make(map[string]interface{})
		wantErr := yaml.Unmarshal([]byte(strings.TrimSuffix(fm, "\n")), &want)
		if (gotErr != nil) != (wantErr != nil) {
			t.Errorf("case %d (%q): err=%v, wantErr=%v", i, fm, gotErr, wantErr)
			continue
		}
		if wantErr == nil && !reflect.DeepEqual(got, want) {
			t.Errorf("case %d (%q): got=%#v, want=%#v", i, fm, got, want)
		}
	}

	// Verify against every real SKILL.md shipped in this repo's .agents/skills (if present).
	matches, _ := filepath.Glob(filepath.Join("..", "..", ".agents", "skills", "*", "SKILL.md"))
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		got, _, gotErr := ParseFrontmatter(string(b))
		trimmed := strings.TrimPrefix(string(b), utf8BOM)
		if idx := strings.Index(trimmed[4:], "\n---"); idx >= 0 {
			fmText := strings.ReplaceAll(trimmed[4:4+idx], "\r\n", "\n")
			want := make(map[string]interface{})
			wantErr := yaml.Unmarshal([]byte(fmText), &want)
			if (gotErr != nil) != (wantErr != nil) || (wantErr == nil && !reflect.DeepEqual(got, want)) {
				t.Errorf("%s: fast-path mismatch got=(%#v,%v) want=(%#v,%v)", p, got, gotErr, want, wantErr)
			}
		}
	}

	// SanitizeName parity against the original regex implementation.
	nonAlnum := regexp.MustCompile(`[^a-z0-9._]+`)
	leadTrail := regexp.MustCompile(`^[.\-]+|[.\-]+$`)
	refSanitize := func(s string) string {
		out := leadTrail.ReplaceAllString(nonAlnum.ReplaceAllString(strings.ToLower(s), "-"), "")
		if len(out) > 255 {
			out = out[:255]
		}
		if out == "" {
			return "unnamed-skill"
		}
		return out
	}
	for _, s := range []string{
		"", ".", "..", "---", ".-.", "golang-benchmark", "golang--benchmark",
		"My Skill: v2.0!", ".hidden", "trail.", "a_b.c-d", "\u212aelvin",
		"café-🦀-test", strings.Repeat("a", 300), strings.Repeat("a", 254) + "--b",
		"..." + strings.Repeat("x", 260) + "...", "\xff\xfeabc\x80",
	} {
		if got, want := SanitizeName(s), refSanitize(s); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", s, got, want)
		}
	}

	// SetFrontmatterName parity with extra dashes and CRLF.
	raw := "\uFEFF---\r\nname: old\r\n  continued\r\ndescription: keep\r\n----\r\nstill-body\r\n---\r\n# Body"
	got := SetFrontmatterName(raw, "true")
	want := "\uFEFF---\r\nname: \"true\"\r\ndescription: keep\r\n----\r\nstill-body\r\n---\r\n# Body"
	if got != want {
		t.Errorf("SetFrontmatterName mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}
