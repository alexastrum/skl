package skl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const utf8BOM = "\uFEFF"

var (
	// YAML 1.2 Core Schema plain-scalar tag pattern matching upstream `yaml` v2 stringify({ name }).
	// yaml.v3 quotes YAML 1.1 booleans (yes/no/on/off/y/n), underscored numbers, binary/octal
	// variants, and ISO dates, and skips quoting >64-bit hex ints; matching YAML 1.2 keeps
	// rewritten SKILL.md bytes and computedHash identical to upstream (#2722).
	yaml12CoreTagRe = regexp.MustCompile(`^(?:~|null|Null|NULL|true|True|TRUE|false|False|FALSE|[-+]?[0-9]+|0o[0-7]+|0x[0-9a-fA-F]+|[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][-+]?[0-9]+)?|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)

	fmReadBufPool = sync.Pool{
		New: func() interface{} {
			b := make([]byte, 4096)
			return &b
		},
	}
)

func isYAML12SafePlain(name string) bool {
	if len(name) == 0 {
		return false
	}
	c0 := name[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9') || c0 == '.' || c0 == '_') {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func isYAML12CoreTag(name string) bool {
	if len(name) == 0 {
		return false
	}
	switch name[0] {
	case '~':
		return name == "~"
	case 'n', 'N':
		return name == "null" || name == "Null" || name == "NULL"
	case 't', 'T':
		return name == "true" || name == "True" || name == "TRUE"
	case 'f', 'F':
		return name == "false" || name == "False" || name == "FALSE"
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', '+', '-', '.':
		return yaml12CoreTagRe.MatchString(name)
	default:
		return false
	}
}

func formatYAML12NameLine(name string) string {
	if isYAML12SafePlain(name) {
		if isYAML12CoreTag(name) {
			return "name: " + strconv.Quote(name)
		}
		return "name: " + name
	}
	if marshaled, err := yaml.Marshal(map[string]string{"name": name}); err == nil {
		return strings.TrimRight(string(marshaled), "\r\n")
	}
	return "name: " + strconv.Quote(name)
}

func isFMNameKeyLine(line string) bool {
	if !strings.HasPrefix(line, "name") {
		return false
	}
	i := 4
	for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\f' || line[i] == '\r') {
		i++
	}
	return i < len(line) && line[i] == ':'
}

// SetFrontmatterName returns raw with its frontmatter `name` set to name, replacing the
// existing value (including continuation lines of a multi-line scalar) or inserting it
// first. Everything outside the name line is preserved byte for byte. Without frontmatter,
// raw is returned unchanged (#2722).
func SetFrontmatterName(raw, name string) string {
	off := 0
	if strings.HasPrefix(raw, utf8BOM) {
		off = len(utf8BOM)
	}
	if !strings.HasPrefix(raw[off:], "---") {
		return raw
	}
	afterDashes := off + 3
	var eol string
	var bodyStart int
	if strings.HasPrefix(raw[afterDashes:], "\r\n") {
		eol = "\r\n"
		bodyStart = afterDashes + 2
	} else if strings.HasPrefix(raw[afterDashes:], "\n") {
		eol = "\n"
		bodyStart = afterDashes + 1
	} else {
		return raw
	}

	// Match lazy closing (\r?\n---(?:\r?\n|$)).
	searchFrom := bodyStart
	closeStart := -1
	wholeEnd := -1
	for {
		idx := strings.Index(raw[searchFrom:], "\n---")
		if idx < 0 {
			return raw
		}
		nlPos := searchFrom + idx
		afterClose := nlPos + 4
		if afterClose == len(raw) {
			closeStart = nlPos
			wholeEnd = afterClose
			break
		}
		if raw[afterClose] == '\n' {
			closeStart = nlPos
			wholeEnd = afterClose + 1
			break
		}
		if strings.HasPrefix(raw[afterClose:], "\r\n") {
			closeStart = nlPos
			wholeEnd = afterClose + 2
			break
		}
		searchFrom = nlPos + 1
	}
	if closeStart > bodyStart && raw[closeStart-1] == '\r' {
		closeStart--
	}

	open := raw[:bodyStart]
	body := raw[bodyStart:closeStart]
	closeDelim := raw[closeStart:wholeEnd]
	nameLine := formatYAML12NameLine(name)

	// Fast line split on \r?\n into a stack-backed slice for typical small headers.
	var lineBuf [16]string
	lines := lineBuf[:0]
	for start := 0; ; {
		nl := strings.IndexByte(body[start:], '\n')
		if nl < 0 {
			lines = append(lines, body[start:])
			break
		}
		end := start + nl
		if end > start && body[end-1] == '\r' {
			lines = append(lines, body[start:end-1])
		} else {
			lines = append(lines, body[start:end])
		}
		start = start + nl + 1
	}

	pos := -1
	for i, line := range lines {
		if isFMNameKeyLine(line) {
			pos = i
			break
		}
	}

	var b strings.Builder
	b.Grow(len(raw) + len(nameLine) + len(eol))
	b.WriteString(open)
	if pos == -1 {
		b.WriteString(nameLine)
		for _, line := range lines {
			b.WriteString(eol)
			b.WriteString(line)
		}
	} else {
		isContinuation := func(line string) bool {
			return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		}
		isBlank := func(line string) bool {
			for i := 0; i < len(line); i++ {
				if line[i] != ' ' && line[i] != '\t' && line[i] != '\r' {
					return false
				}
			}
			return true
		}
		end := pos + 1
		for end < len(lines) {
			if isBlank(lines[end]) {
				next := end + 1
				for next < len(lines) && isBlank(lines[next]) {
					next++
				}
				if next < len(lines) && isContinuation(lines[next]) {
					end = next + 1
					continue
				}
				break
			}
			if isContinuation(lines[end]) {
				end++
				continue
			}
			break
		}
		first := true
		writeLine := func(s string) {
			if !first {
				b.WriteString(eol)
			}
			first = false
			b.WriteString(s)
		}
		for i := 0; i < pos; i++ {
			writeLine(lines[i])
		}
		writeLine(nameLine)
		for i := end; i < len(lines); i++ {
			writeLine(lines[i])
		}
	}
	b.WriteString(closeDelim)
	b.WriteString(raw[wholeEnd:])
	return b.String()
}

func isYAML11Keyword(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	var lower [5]byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	switch string(lower[:len(s)]) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null", "nan", "inf":
		return true
	}
	return false
}

func isSimpleYAMLKey(s string) bool {
	if len(s) == 0 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') || c0 == '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return !isYAML11Keyword(s)
}

func parseSimpleYAMLScalar(val string) (interface{}, bool) {
	if len(val) == 0 {
		return nil, false
	}
	for i := 0; i < len(val); i++ {
		if val[i] < 0x20 || val[i] > 0x7e {
			return nil, false
		}
	}
	if val[0] == '"' {
		if len(val) < 2 || val[len(val)-1] != '"' {
			return nil, false
		}
		inner := val[1 : len(val)-1]
		if strings.IndexByte(inner, '\\') >= 0 || strings.IndexByte(inner, '"') >= 0 {
			return nil, false
		}
		return inner, true
	}
	if val[0] == '\'' {
		if len(val) < 2 || val[len(val)-1] != '\'' {
			return nil, false
		}
		inner := val[1 : len(val)-1]
		if strings.IndexByte(inner, '\'') >= 0 {
			return nil, false
		}
		return inner, true
	}
	if val == "true" {
		return true, true
	}
	if val == "false" {
		return false, true
	}
	c0 := val[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z')) {
		return nil, false
	}
	if isYAML11Keyword(val) {
		return nil, false
	}
	if val[len(val)-1] == ':' {
		return nil, false
	}
	for i := 0; i < len(val)-1; i++ {
		if val[i] == ':' && val[i+1] == ' ' {
			return nil, false
		}
		if val[i] == ' ' && val[i+1] == '#' {
			return nil, false
		}
	}
	return val, true
}

// tryParseSimpleFrontmatter parses common printable-ASCII flat or 1-level-nested YAML
// mappings without invoking gopkg.in/yaml.v3. Any non-trivial syntax returns ok=false
// so the caller falls back to yaml.Unmarshal with identical semantics.
func tryParseSimpleFrontmatter(fm string) (map[string]interface{}, bool) {
	data := make(map[string]interface{}, 6)
	var nested map[string]interface{}
	var nestedKey string
	nestedIndent := 0
	inNested := false

	for pos := 0; pos <= len(fm); {
		nl := strings.IndexByte(fm[pos:], '\n')
		var line string
		if nl < 0 {
			line = fm[pos:]
			pos = len(fm) + 1
		} else {
			line = fm[pos : pos+nl]
			pos += nl + 1
		}
		if strings.IndexByte(line, '\r') >= 0 {
			return nil, false
		}
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		if indent < len(line) && line[indent] == '\t' {
			return nil, false
		}
		rest := line[indent:]
		if len(rest) == 0 || rest[0] == '#' {
			continue
		}
		if indent == 0 && (rest == "---" || rest == "..." || strings.HasPrefix(rest, "--- ") || strings.HasPrefix(rest, "... ")) {
			return nil, false
		}

		if indent == 0 {
			if inNested {
				if len(nested) == 0 {
					return nil, false
				}
				data[nestedKey] = nested
				nested = nil
				nestedKey = ""
				nestedIndent = 0
				inNested = false
			}
		} else {
			if !inNested {
				return nil, false
			}
			if nestedIndent == 0 {
				nestedIndent = indent
			} else if indent != nestedIndent {
				return nil, false
			}
		}

		colon := strings.IndexByte(rest, ':')
		if colon <= 0 {
			return nil, false
		}
		key := rest[:colon]
		if !isSimpleYAMLKey(key) {
			return nil, false
		}
		afterColon := rest[colon+1:]
		// Trim trailing ASCII spaces only.
		end := len(afterColon)
		for end > 0 && afterColon[end-1] == ' ' {
			end--
		}
		afterColon = afterColon[:end]

		if len(afterColon) == 0 {
			if inNested {
				return nil, false
			}
			if _, dup := data[key]; dup {
				return nil, false
			}
			inNested = true
			nestedKey = key
			nestedIndent = 0
			nested = make(map[string]interface{}, 4)
			continue
		}
		if afterColon[0] != ' ' {
			return nil, false
		}
		valStart := 1
		for valStart < len(afterColon) && afterColon[valStart] == ' ' {
			valStart++
		}
		parsed, ok := parseSimpleYAMLScalar(afterColon[valStart:])
		if !ok {
			return nil, false
		}
		target := data
		if inNested {
			target = nested
		}
		if _, dup := target[key]; dup {
			return nil, false
		}
		target[key] = parsed
	}

	if inNested {
		if len(nested) == 0 {
			return nil, false
		}
		data[nestedKey] = nested
	}
	return data, true
}

// ParseFrontmatter parses YAML frontmatter delimited by `---` from a raw markdown string.
// It matches upstream's /^\uFEFF?---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/ exactly: after an
// opening `---` line, the frontmatter ends at the first newline followed by `---`, even when the
// line continues (`----`, `--- # x`); at most one \r and one \n after that `---` are consumed.
// The closing `---` must follow a newline, so `---\n---\n` is not frontmatter (content returned
// raw), while `---\n\n---\n` is empty frontmatter.
// Leading UTF-8 BOM (\uFEFF) is stripped when matching frontmatter (#97640fb).
// JavaScript frontmatter (e.g. `---js`) is intentionally not supported to prevent RCE.
// It returns the parsed metadata map, the remaining markdown content, and any YAML parse error.
func ParseFrontmatter(raw string) (map[string]interface{}, string, error) {
	trimmedBOM := strings.TrimPrefix(raw, utf8BOM)

	// Opening delimiter must be exact "---" followed by \n or \r\n
	var afterOpen string
	if strings.HasPrefix(trimmedBOM, "---\r\n") {
		afterOpen = trimmedBOM[len("---\r\n"):]
	} else if strings.HasPrefix(trimmedBOM, "---\n") {
		afterOpen = trimmedBOM[len("---\n"):]
	} else {
		return make(map[string]interface{}), raw, nil
	}

	// The lazy group ends at the first "\n---" (or "\r\n---", which starts one byte earlier).
	closeIdx := strings.Index(afterOpen, "\n---")
	if closeIdx < 0 {
		return make(map[string]interface{}), raw, nil
	}
	fmEnd := closeIdx
	if fmEnd > 0 && afterOpen[fmEnd-1] == '\r' {
		fmEnd--
	}
	frontmatterText := afterOpen[:fmEnd]
	remainingContent := afterOpen[closeIdx+len("\n---"):]
	remainingContent = strings.TrimPrefix(remainingContent, "\r")
	remainingContent = strings.TrimPrefix(remainingContent, "\n")

	normalizedFM := frontmatterText
	if strings.IndexByte(frontmatterText, '\r') >= 0 {
		normalizedFM = strings.ReplaceAll(frontmatterText, "\r\n", "\n")
	}
	if strings.TrimSpace(normalizedFM) == "" {
		return make(map[string]interface{}), remainingContent, nil
	}

	if fast, ok := tryParseSimpleFrontmatter(normalizedFM); ok {
		return fast, remainingContent, nil
	}

	data := make(map[string]interface{})
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(normalizedFM), &doc); err != nil {
		return make(map[string]interface{}), remainingContent, err
	}
	if doc.Kind != 0 {
		normalizeYAML12CoreScalars(&doc)
		if err := doc.Decode(&data); err != nil {
			return make(map[string]interface{}), remainingContent, err
		}
	}

	if data == nil {
		data = make(map[string]interface{})
	}

	return data, remainingContent, nil
}

// normalizeYAML12CoreScalars keeps implicit plain scalars that YAML 1.1 / yaml.v3 tags
// as timestamps or extended numbers (e.g. 2024-01-01, 1_000, 0b101, 0o-7, 1.0_0) as
// strings, matching YAML 1.2 Core Schema and formatYAML12NameLine.
func normalizeYAML12CoreScalars(n *yaml.Node) {
	if n == nil {
		return
	}
	if n.Kind == yaml.ScalarNode && n.Style == 0 {
		switch n.ShortTag() {
		case "!!timestamp":
			n.Tag = "!!str"
		case "!!int", "!!float", "!!bool", "!!null":
			if n.Value != "" && !isYAML12CoreTag(n.Value) {
				n.Tag = "!!str"
			}
		}
	}
	for _, c := range n.Content {
		normalizeYAML12CoreScalars(c)
	}
}

// ValidateSkillMetadata validates and normalizes `name` and `description` from parsed frontmatter (#2473).
// Both fields must exist, be YAML strings, and remain non-empty after terminal-escape stripping
// and whitespace normalization via SanitizeMetadata.
func ValidateSkillMetadata(data map[string]interface{}) (string, string, error) {
	if data == nil {
		return "", "", errors.New("missing required frontmatter field(s): name, description")
	}

	rawName, hasName := data["name"]
	rawDesc, hasDesc := data["description"]

	var missing []string
	if !hasName || rawName == nil || rawName == "" {
		missing = append(missing, "name")
	}
	if !hasDesc || rawDesc == nil || rawDesc == "" {
		missing = append(missing, "description")
	}
	if len(missing) > 0 {
		return "", "", fmt.Errorf("missing required frontmatter field(s): %s", strings.Join(missing, ", "))
	}

	nameStr, nameOk := rawName.(string)
	descStr, descOk := rawDesc.(string)
	if !nameOk || !descOk {
		return "", "", fmt.Errorf("frontmatter \"name\" and \"description\" must be strings (got %T and %T)", rawName, rawDesc)
	}

	name := SanitizeMetadata(nameStr)
	desc := SanitizeMetadata(descStr)

	var empty []string
	if name == "" {
		empty = append(empty, "name")
	}
	if desc == "" {
		empty = append(empty, "description")
	}
	if len(empty) > 0 {
		return "", "", fmt.Errorf("empty required frontmatter field(s): %s", strings.Join(empty, ", "))
	}

	return name, desc, nil
}

// ShouldInstallInternalSkills reports whether INSTALL_INTERNAL_SKILLS enables internal skills.
func ShouldInstallInternalSkills() bool {
	v := os.Getenv("INSTALL_INTERNAL_SKILLS")
	return v == "1" || v == "true"
}

// ParseSkillMd reads and validates a SKILL.md file from disk, matching parseSkillMd in src/skills.ts.
// Returns (nil, nil) if the skill is marked `metadata.internal: true` and includeInternal is false
// (unless INSTALL_INTERNAL_SKILLS=1/true is set).
// A SKILL.md that is a symlink resolving outside its skill directory is refused with
// SKILLS_SYMLINK_OUTSIDE_SKILL instead of being read (skl hardening, matching the #2652 copy
// confinement; upstream reads through the link).
func ParseSkillMd(skillMdPath string, includeInternal bool) (*Skill, error) {
	if err := checkSkillMdConfined(skillMdPath); err != nil {
		return nil, err
	}
	rawBytes, err := os.ReadFile(skillMdPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	raw := string(rawBytes)

	data, _, err := ParseFrontmatter(raw)
	if err != nil {
		return nil, fmt.Errorf("YAML parse error: %w", err)
	}

	name, description, err := ValidateSkillMetadata(data)
	if err != nil {
		return nil, err
	}

	var metadata map[string]interface{}
	if m, ok := data["metadata"].(map[string]interface{}); ok {
		metadata = m
	}

	if IsInternalSkill(metadata) && !includeInternal && !ShouldInstallInternalSkills() {
		return nil, nil
	}

	return &Skill{
		Name:        name,
		Description: description,
		Path:        filepath.Dir(skillMdPath),
		RawContent:  raw,
		Metadata:    metadata,
	}, nil
}

// readFrontmatterPrefix reads just enough of skillMdPath to cover the closing "\n---"
// delimiter (avoiding reading large markdown bodies when callers only need metadata).
func readFrontmatterPrefix(skillMdPath string) (string, error) {
	f, err := os.Open(skillMdPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	bp := fmReadBufPool.Get().(*[]byte)
	buf := *bp
	defer fmReadBufPool.Put(bp)

	// Single read first; avoids a second read() syscall when closing "\n---" is in the first 4 KiB.
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return "", err
	}
	if n < 8 && err != io.EOF {
		more, merr := io.ReadFull(f, buf[n:])
		n += more
		if merr != nil && merr != io.EOF && merr != io.ErrUnexpectedEOF {
			return "", merr
		}
		if merr == io.EOF || merr == io.ErrUnexpectedEOF {
			err = io.EOF
		}
	}
	chunk := buf[:n]
	if bytes.HasPrefix(chunk, []byte(utf8BOM)) {
		chunk = chunk[len(utf8BOM):]
	}
	openLen := 0
	if bytes.HasPrefix(chunk, []byte("---\r\n")) {
		openLen = 5
	} else if bytes.HasPrefix(chunk, []byte("---\n")) {
		openLen = 4
	} else {
		return "", nil
	}
	if idx := bytes.Index(chunk[openLen:], []byte("\n---")); idx >= 0 {
		return string(buf[:n]), nil
	}
	if err == io.EOF {
		return string(buf[:n]), nil
	}
	// Frontmatter exceeds 4 KiB; read the remainder.
	rest, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	full := make([]byte, n+len(rest))
	copy(full, buf[:n])
	copy(full[n:], rest)
	return string(full), nil
}

// parseSkillMdMetadataOnly parses a SKILL.md without reading the full markdown body.
// The returned Skill leaves RawContent empty.
func parseSkillMdMetadataOnly(skillMdPath string, includeInternal bool) (*Skill, error) {
	if err := checkSkillMdConfined(skillMdPath); err != nil {
		return nil, err
	}
	prefix, err := readFrontmatterPrefix(skillMdPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	data, _, err := ParseFrontmatter(prefix)
	if err != nil {
		return nil, fmt.Errorf("YAML parse error: %w", err)
	}
	name, description, err := ValidateSkillMetadata(data)
	if err != nil {
		return nil, err
	}
	var metadata map[string]interface{}
	if m, ok := data["metadata"].(map[string]interface{}); ok {
		metadata = m
	}
	if IsInternalSkill(metadata) && !includeInternal && !ShouldInstallInternalSkills() {
		return nil, nil
	}
	return &Skill{
		Name:        name,
		Description: description,
		Path:        filepath.Dir(skillMdPath),
		Metadata:    metadata,
	}, nil
}

// IsInternalSkill reports whether a skill's metadata marks it as internal (#2702).
// Accepts boolean true as well as string "true" and "1" (agentskills.io specifies
// metadata as string -> string).
func IsInternalSkill(metadata interface{}) bool {
	if metadata == nil {
		return false
	}
	var internal interface{}
	switch m := metadata.(type) {
	case map[string]interface{}:
		internal = m["internal"]
	case map[string]string:
		internal = m["internal"]
	default:
		return false
	}
	switch v := internal.(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	default:
		return false
	}
}

// checkSkillMdConfined returns SKILLS_SYMLINK_OUTSIDE_SKILL when skillMdPath is a symlink whose
// real path is outside the real path of its directory. Regular files, and links that stay inside
// the skill directory (including when the skill directory itself is a symlink), pass.
func checkSkillMdConfined(skillMdPath string) error {
	info, err := os.Lstat(skillMdPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return nil // missing files are reported by the read; regular files cannot escape
	}
	realDir, err := filepath.EvalSymlinks(filepath.Dir(skillMdPath))
	if err != nil {
		return nil
	}
	realFile, err := filepath.EvalSymlinks(skillMdPath)
	if err != nil {
		return nil // broken link: the read reports it
	}
	if absDir, err := filepath.Abs(realDir); err == nil {
		realDir = absDir
	}
	if absFile, err := filepath.Abs(realFile); err == nil {
		realFile = absFile
	}
	rel, err := filepath.Rel(realDir, realFile)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return NewDiagnostic(CodeSymlinkOutsideSkill,
			fmt.Sprintf("Skipping symlink that points outside the skill directory: %s", skillMdPath), "")
	}
	return nil
}
