package skl

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// ErrInvalidLocalLock is returned when skills-lock.json exists on disk but is malformed,
// contains merge conflicts, or uses an unsupported schema version.
var ErrInvalidLocalLock = errors.New("SKILLS_INVALID_LOCAL_LOCK")

// SkillLockEntry represents a single installed skill entry in the global lock file (.skill-lock.json).
// Field order is the JSON key order upstream writes: addSkillToLock spreads the caller's entry
// ({source, sourceType, sourceUrl, ref, commit, skillPath, skillName, skillFolderHash, pluginName,
// sourceBaseUrl, wellKnownDigest, installMode}) and then appends installedAt and updatedAt, so the
// timestamps always come last.
type SkillLockEntry struct {
	Source          string `json:"source"`
	SourceType      string `json:"sourceType"`
	SourceUrl       string `json:"sourceUrl"`
	Ref             string `json:"ref,omitempty"`
	Commit          string `json:"commit,omitempty"`
	SkillPath       string `json:"skillPath,omitempty"`
	SkillName       string `json:"skillName,omitempty"`
	SkillFolderHash string `json:"skillFolderHash"`
	PluginName      string `json:"pluginName,omitempty"`
	SourceBaseUrl   string `json:"sourceBaseUrl,omitempty"`
	WellKnownDigest string `json:"wellKnownDigest,omitempty"`
	InstallMode     string `json:"installMode,omitempty"`
	InstalledAt     string `json:"installedAt"`
	UpdatedAt       string `json:"updatedAt"`
}

// lockTimestampFormat matches JavaScript's Date.prototype.toISOString() (UTC, milliseconds).
const lockTimestampFormat = "2006-01-02T15:04:05.000Z"

// DismissedPrompts tracks dismissed interactive prompts in the global lock file.
type DismissedPrompts struct {
	FindSkillsPrompt bool `json:"findSkillsPrompt,omitempty"`
}

// SkillLockFile represents the global lock file (~/.agents/.skill-lock.json or $XDG_STATE_HOME/skills/.skill-lock.json).
type SkillLockFile struct {
	Version            int                       `json:"version"`
	Skills             map[string]SkillLockEntry `json:"skills"`
	Dismissed          *DismissedPrompts         `json:"dismissed,omitempty"`
	LastSelectedAgents []string                  `json:"lastSelectedAgents,omitempty"`

	// orig is the file as read from disk. WriteSkillLock uses it to keep what upstream's
	// JSON.parse/JSON.stringify round trip keeps: unknown top-level and per-entry fields,
	// key order, and the existing order of skills.
	orig *globalLockOrig
}

// globalLockOrig records the parsed on-disk global lock alongside its typed decoding.
type globalLockOrig struct {
	top    *jsonObject
	skills map[string]SkillLockEntry
}

// LocalSkillLockEntry represents a single entry in the project lock file (skills-lock.json).
type LocalSkillLockEntry struct {
	Source          string   `json:"source"`
	SourceUrl       string   `json:"sourceUrl,omitempty"`
	Ref             string   `json:"ref,omitempty"`
	Commit          string   `json:"commit,omitempty"`
	SourceType      string   `json:"sourceType"`
	SkillPath       string   `json:"skillPath,omitempty"`
	Version         string   `json:"version,omitempty"`
	Via             string   `json:"via,omitempty"`
	ComputedHash    string   `json:"computedHash"`
	SkillName       string   `json:"skillName,omitempty"`
	Subagents       []string `json:"subagents,omitempty"`
	WellKnownDigest string   `json:"wellKnownDigest,omitempty"`
	InstallMode     string   `json:"installMode,omitempty"`
}

// LocalSkillLockFile represents the local project lock file (skills-lock.json).
type LocalSkillLockFile struct {
	Version int                            `json:"version"`
	Skills  map[string]LocalSkillLockEntry `json:"skills"`
}

// SkillsBySourceGroup groups global locked skill names that share the same source.
type SkillsBySourceGroup struct {
	Skills []string
	Entry  SkillLockEntry
}

// SkillTreeFile represents a single text file inside a skill folder for skills.sh tree hashing.
type SkillTreeFile struct {
	Path     string
	Contents string
}

const (
	GlobalLockFile     = ".skill-lock.json"
	LocalLockFile      = "skills-lock.json"
	GlobalLockVer      = 3
	LocalLockVer       = 2
	legacyLocalLockVer = 1
)

// marshalPrettyJSON serializes v the way JavaScript's JSON.stringify(v, null, 2) does: no
// HTML or U+2028/U+2029 escaping, ECMAScript number formatting, and integer-like object keys
// first. Struct fields keep their declaration order; Go map keys are sorted.
func marshalPrettyJSON(v interface{}, trailingNewline bool) ([]byte, error) {
	switch lock := v.(type) {
	case LocalSkillLockFile:
		return marshalPrettyLocalLock(lock, trailingNewline), nil
	case *LocalSkillLockFile:
		if lock != nil {
			return marshalPrettyLocalLock(*lock, trailingNewline), nil
		}
	}
	compact, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	parsed, err := parseOrderedJSON(compact)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(compact) + len(compact)/2)
	writeJSONStringifyDepth(&buf, parsed, 0)
	if trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func appendJSQuotedString(dst []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '"':
				dst = append(dst, '\\', '"')
			case '\\':
				dst = append(dst, '\\', '\\')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = utf8.AppendRune(dst, utf8.RuneError)
			i++
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func appendJSONStringField(dst []byte, first *bool, prefix, val string) []byte {
	if !*first {
		dst = append(dst, ',', '\n')
	}
	*first = false
	dst = append(dst, prefix...)
	return appendJSQuotedString(dst, val)
}

func marshalPrettyLocalLock(lock LocalSkillLockFile, trailingNewline bool) []byte {
	out := make([]byte, 0, 64+len(lock.Skills)*340)
	out = append(out, "{\n  \"version\": "...)
	out = strconv.AppendInt(out, int64(lock.Version), 10)
	out = append(out, ",\n  \"skills\": "...)
	switch {
	case lock.Skills == nil:
		out = append(out, "null"...)
	case len(lock.Skills) == 0:
		out = append(out, "{}"...)
	default:
		keys := make([]string, 0, len(lock.Skills))
		for k := range lock.Skills {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		keys = jsOrderKeys(keys)
		out = append(out, "{\n"...)
		for i, k := range keys {
			if i > 0 {
				out = append(out, ',', '\n')
			}
			out = append(out, "    "...)
			out = appendJSQuotedString(out, k)
			out = append(out, ": {\n"...)
			e := lock.Skills[k]
			first := true
			out = appendJSONStringField(out, &first, "      \"source\": ", e.Source)
			if e.SourceUrl != "" {
				out = appendJSONStringField(out, &first, "      \"sourceUrl\": ", e.SourceUrl)
			}
			if e.Ref != "" {
				out = appendJSONStringField(out, &first, "      \"ref\": ", e.Ref)
			}
			if e.Commit != "" {
				out = appendJSONStringField(out, &first, "      \"commit\": ", e.Commit)
			}
			out = appendJSONStringField(out, &first, "      \"sourceType\": ", e.SourceType)
			if e.SkillPath != "" {
				out = appendJSONStringField(out, &first, "      \"skillPath\": ", e.SkillPath)
			}
			if e.Version != "" {
				out = appendJSONStringField(out, &first, "      \"version\": ", e.Version)
			}
			if e.Via != "" {
				out = appendJSONStringField(out, &first, "      \"via\": ", e.Via)
			}
			out = appendJSONStringField(out, &first, "      \"computedHash\": ", e.ComputedHash)
			if e.SkillName != "" {
				out = appendJSONStringField(out, &first, "      \"skillName\": ", e.SkillName)
			}
			if len(e.Subagents) > 0 {
				out = append(out, ",\n      \"subagents\": [\n"...)
				for si, sa := range e.Subagents {
					if si > 0 {
						out = append(out, ',', '\n')
					}
					out = append(out, "        "...)
					out = appendJSQuotedString(out, sa)
				}
				out = append(out, "\n      ]"...)
			}
			if e.WellKnownDigest != "" {
				out = appendJSONStringField(out, &first, "      \"wellKnownDigest\": ", e.WellKnownDigest)
			}
			if e.InstallMode != "" {
				out = appendJSONStringField(out, &first, "      \"installMode\": ", e.InstallMode)
			}
			out = append(out, "\n    }"...)
		}
		out = append(out, "\n  }"...)
	}
	out = append(out, "\n}"...)
	if trailingNewline {
		out = append(out, '\n')
	}
	return out
}

// GetSkillLockPath returns the path to the global skill lock file.
func GetSkillLockPath() string {
	xdgStateHome := os.Getenv("XDG_STATE_HOME")
	if xdgStateHome != "" {
		return filepath.Join(xdgStateHome, "skills", GlobalLockFile)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", GlobalLockFile)
}

// GetLocalLockPath returns the path to the local skill lock file.
func GetLocalLockPath(cwd string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return filepath.Join(cwd, LocalLockFile)
}

// GetGitHubToken returns an explicit GitHub token from GITHUB_TOKEN or GH_TOKEN, or "".
func GetGitHubToken() string {
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		return tok
	}
	if tok := os.Getenv("GH_TOKEN"); tok != "" {
		return tok
	}
	return ""
}

// ComputeContentHash computes the SHA-256 hex digest of a string.
func ComputeContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ReadSkillLock reads the global skill lock file.
func ReadSkillLock() (SkillLockFile, error) {
	path := GetSkillLockPath()
	return readGlobalLockPath(path)
}

func readGlobalLockPath(path string) (SkillLockFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return createEmptyGlobalLock(), nil
		}
		return SkillLockFile{}, err
	}
	parsed, err := parseOrderedJSON(data)
	if err != nil {
		return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
	}
	top, ok := parsed.(*jsonObject)
	if !ok {
		return SkillLockFile{}, ErrInvalidGlobalLockFile(path, `expected an object with "version" and "skills"`)
	}
	verVal, hasVer := top.get("version")
	verNum, okVer := verVal.(json.Number)
	skillsVal, hasSkills := top.get("skills")
	_, okSkills := skillsVal.(*jsonObject)
	if !hasVer || !okVer || !hasSkills || !okSkills {
		return SkillLockFile{}, ErrInvalidGlobalLockFile(path, `expected an object with "version" and "skills"`)
	}
	verFloat, err := verNum.Float64()
	if err != nil {
		return SkillLockFile{}, ErrInvalidGlobalLockFile(path, `expected an object with "version" and "skills"`)
	}
	if verFloat < float64(GlobalLockVer) {
		return createEmptyGlobalLock(), nil
	}
	lock, ok := decodeGlobalLockFromOrdered(top)
	if !ok {
		var rawShape map[string]json.RawMessage
		if err := json.Unmarshal(data, &rawShape); err != nil {
			return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
		}
		if err := json.Unmarshal(rawShape["version"], &lock.Version); err != nil {
			return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
		}
		if err := json.Unmarshal(rawShape["skills"], &lock.Skills); err != nil {
			return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
		}
		if rawDismissed, has := rawShape["dismissed"]; has {
			if err := json.Unmarshal(rawDismissed, &lock.Dismissed); err != nil {
				return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
			}
		}
		if rawAgents, has := rawShape["lastSelectedAgents"]; has {
			if err := json.Unmarshal(rawAgents, &lock.LastSelectedAgents); err != nil {
				return SkillLockFile{}, ErrInvalidGlobalLockFile(path, err.Error())
			}
		}
		if lock.Skills == nil {
			lock.Skills = make(map[string]SkillLockEntry)
		}
	}
	typed := make(map[string]SkillLockEntry, len(lock.Skills))
	for k, v := range lock.Skills {
		typed[k] = v
	}
	lock.orig = &globalLockOrig{top: top, skills: typed}
	return lock, nil
}

func decodeGlobalLockFromOrdered(top *jsonObject) (SkillLockFile, bool) {
	var lock SkillLockFile
	for _, k := range top.keys {
		v := top.vals[k]
		switch k {
		case "version":
			num, ok := v.(json.Number)
			if !ok {
				return SkillLockFile{}, false
			}
			iv, err := strconv.Atoi(string(num))
			if err != nil {
				return SkillLockFile{}, false
			}
			lock.Version = iv
		case "skills":
			if v == nil {
				lock.Skills = make(map[string]SkillLockEntry)
				continue
			}
			so, ok := v.(*jsonObject)
			if !ok {
				return SkillLockFile{}, false
			}
			skills := make(map[string]SkillLockEntry, len(so.keys))
			for _, sk := range so.keys {
				sv := so.vals[sk]
				if sv == nil {
					skills[sk] = SkillLockEntry{}
					continue
				}
				eo, ok := sv.(*jsonObject)
				if !ok {
					return SkillLockFile{}, false
				}
				entry, ok := decodeSkillLockEntryOrdered(eo)
				if !ok {
					return SkillLockFile{}, false
				}
				skills[sk] = entry
			}
			lock.Skills = skills
		case "dismissed":
			if v == nil {
				continue
			}
			do, ok := v.(*jsonObject)
			if !ok {
				return SkillLockFile{}, false
			}
			d := &DismissedPrompts{}
			for _, dk := range do.keys {
				dv := do.vals[dk]
				if dk == "findSkillsPrompt" {
					if dv == nil {
						continue
					}
					b, ok := dv.(bool)
					if !ok {
						return SkillLockFile{}, false
					}
					d.FindSkillsPrompt = b
				}
			}
			lock.Dismissed = d
		case "lastSelectedAgents":
			if v == nil {
				continue
			}
			arr, ok := v.([]interface{})
			if !ok {
				return SkillLockFile{}, false
			}
			agents := make([]string, len(arr))
			for i, item := range arr {
				if item == nil {
					continue
				}
				s, ok := item.(string)
				if !ok {
					return SkillLockFile{}, false
				}
				agents[i] = s
			}
			lock.LastSelectedAgents = agents
		}
	}
	if lock.Skills == nil {
		lock.Skills = make(map[string]SkillLockEntry)
	}
	return lock, true
}

func decodeSkillLockEntryOrdered(eo *jsonObject) (SkillLockEntry, bool) {
	var e SkillLockEntry
	for _, k := range eo.keys {
		v := eo.vals[k]
		var dst *string
		switch k {
		case "source":
			dst = &e.Source
		case "sourceType":
			dst = &e.SourceType
		case "sourceUrl":
			dst = &e.SourceUrl
		case "ref":
			dst = &e.Ref
		case "commit":
			dst = &e.Commit
		case "skillPath":
			dst = &e.SkillPath
		case "skillName":
			dst = &e.SkillName
		case "skillFolderHash":
			dst = &e.SkillFolderHash
		case "pluginName":
			dst = &e.PluginName
		case "sourceBaseUrl":
			dst = &e.SourceBaseUrl
		case "wellKnownDigest":
			dst = &e.WellKnownDigest
		case "installMode":
			dst = &e.InstallMode
		case "installedAt":
			dst = &e.InstalledAt
		case "updatedAt":
			dst = &e.UpdatedAt
		default:
			continue
		}
		if v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return SkillLockEntry{}, false
		}
		*dst = s
	}
	return e, true
}

func skillLockEntryToJSONObject(e SkillLockEntry) *jsonObject {
	o := newJSONObjectWithCap(14)
	o.set("source", e.Source)
	o.set("sourceType", e.SourceType)
	o.set("sourceUrl", e.SourceUrl)
	if e.Ref != "" {
		o.set("ref", e.Ref)
	}
	if e.Commit != "" {
		o.set("commit", e.Commit)
	}
	if e.SkillPath != "" {
		o.set("skillPath", e.SkillPath)
	}
	if e.SkillName != "" {
		o.set("skillName", e.SkillName)
	}
	o.set("skillFolderHash", e.SkillFolderHash)
	if e.PluginName != "" {
		o.set("pluginName", e.PluginName)
	}
	if e.SourceBaseUrl != "" {
		o.set("sourceBaseUrl", e.SourceBaseUrl)
	}
	if e.WellKnownDigest != "" {
		o.set("wellKnownDigest", e.WellKnownDigest)
	}
	if e.InstallMode != "" {
		o.set("installMode", e.InstallMode)
	}
	o.set("installedAt", e.InstalledAt)
	o.set("updatedAt", e.UpdatedAt)
	return o
}

func createEmptyGlobalLock() SkillLockFile {
	return SkillLockFile{
		Version:   GlobalLockVer,
		Skills:    make(map[string]SkillLockEntry),
		Dismissed: &DismissedPrompts{},
	}
}

// origSkillsObject returns the on-disk "skills" object, or nil.
func (lock SkillLockFile) origSkillsObject() *jsonObject {
	if lock.orig == nil || lock.orig.top == nil {
		return nil
	}
	v, _ := lock.orig.top.get("skills")
	obj, _ := v.(*jsonObject)
	return obj
}

// orderedSkillNames returns the skill names in the order JSON.stringify writes them: names
// already in the file keep their position, new names are appended (sorted, for determinism),
// and integer-like names move to the front as JavaScript objects order them.
func (lock SkillLockFile) orderedSkillNames() []string {
	names := make([]string, 0, len(lock.Skills))
	seen := make(map[string]bool, len(lock.Skills))
	if obj := lock.origSkillsObject(); obj != nil {
		for _, k := range obj.keys {
			if _, ok := lock.Skills[k]; ok && !seen[k] {
				names = append(names, k)
				seen[k] = true
			}
		}
	}
	var added []string
	for k := range lock.Skills {
		if !seen[k] {
			added = append(added, k)
		}
	}
	sort.Strings(added)
	return jsOrderKeys(append(names, added...))
}

// globalLockJSON builds the ordered JSON document for lock, matching what upstream's
// writeSkillLock produces after a readSkillLock/mutate cycle.
func globalLockJSON(lock SkillLockFile) (*jsonObject, error) {
	known := map[string]interface{}{
		"version": json.Number(strconv.Itoa(lock.Version)),
	}

	skills := newJSONObjectWithCap(len(lock.Skills))
	origSkills := lock.origSkillsObject()
	for _, name := range lock.orderedSkillNames() {
		entry := lock.Skills[name]
		if origSkills != nil {
			if prev, ok := lock.orig.skills[name]; ok && prev == entry {
				if raw, ok := origSkills.get(name); ok {
					skills.set(name, raw)
					continue
				}
			}
		}
		skills.set(name, skillLockEntryToJSONObject(entry))
	}
	known["skills"] = skills

	var origTop *jsonObject
	if lock.orig != nil {
		origTop = lock.orig.top
	}
	if lock.Dismissed != nil {
		dismissed := newJSONObject()
		if origTop != nil {
			if v, ok := origTop.get("dismissed"); ok {
				if obj, ok := v.(*jsonObject); ok {
					dismissed = obj.clone()
				}
			}
		}
		cur, _ := dismissed.get("findSkillsPrompt")
		if lock.Dismissed.FindSkillsPrompt && cur != true {
			dismissed.set("findSkillsPrompt", true)
		} else if !lock.Dismissed.FindSkillsPrompt && cur == true {
			dismissed.del("findSkillsPrompt")
		}
		known["dismissed"] = dismissed
	}
	if lock.LastSelectedAgents != nil {
		arr := make([]interface{}, len(lock.LastSelectedAgents))
		for i, a := range lock.LastSelectedAgents {
			arr[i] = a
		}
		known["lastSelectedAgents"] = arr
	}

	out := newJSONObject()
	if origTop != nil {
		for _, k := range origTop.keys {
			switch k {
			case "version", "skills", "dismissed", "lastSelectedAgents":
				if v, ok := known[k]; ok {
					out.set(k, v)
				}
			default:
				v, _ := origTop.get(k)
				out.set(k, v)
			}
		}
	}
	for _, k := range []string{"version", "skills", "dismissed", "lastSelectedAgents"} {
		if v, ok := known[k]; ok && !out.has(k) {
			out.set(k, v)
		}
	}
	return out, nil
}

// WriteSkillLock writes the global skill lock file atomically, writing through a
// symlink when the lock path is symlinked, and returning any filesystem error (#2606, #2779).
// Like upstream (JSON.stringify(lock, null, 2)), there is no trailing newline.
func WriteSkillLock(lock SkillLockFile) error {
	path := GetSkillLockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create lock directory %s: %w", filepath.Dir(path), err)
	}
	if lock.Skills == nil {
		lock.Skills = make(map[string]SkillLockEntry)
	}
	doc, err := globalLockJSON(lock)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.Grow(128 + len(lock.Skills)*380)
	writeJSONStringifyDepth(&buf, doc, 0)
	target := path
	if real, err := filepath.EvalSymlinks(path); err == nil {
		target = real
	}
	if err := writeFileAtomic(target, buf.Bytes()); err != nil {
		return fmt.Errorf("write global skill lock %s: %w", path, err)
	}
	return nil
}

type globalLockMutation struct {
	name  string
	entry SkillLockEntry
}

func addSkillsToLock(items []globalLockMutation) error {
	if len(items) == 0 {
		return nil
	}
	lock, err := ReadSkillLock()
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(lockTimestampFormat)
	for _, it := range items {
		entry := it.entry
		existing, ok := lock.Skills[it.name]
		if ok && existing.InstalledAt != "" {
			entry.InstalledAt = existing.InstalledAt
		} else if entry.InstalledAt == "" {
			entry.InstalledAt = now
		}
		entry.UpdatedAt = now
		lock.Skills[it.name] = entry
	}
	return WriteSkillLock(lock)
}

// AddSkillToLock adds or updates a skill in the global lock file.
func AddSkillToLock(skillName string, entry SkillLockEntry) error {
	return addSkillsToLock([]globalLockMutation{{name: skillName, entry: entry}})
}

func removeSkillsFromLock(skillNames []string) (int, error) {
	if len(skillNames) == 0 {
		return 0, nil
	}
	lock, err := ReadSkillLock()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, name := range skillNames {
		if _, ok := lock.Skills[name]; ok {
			delete(lock.Skills, name)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := WriteSkillLock(lock); err != nil {
		return 0, err
	}
	return removed, nil
}

// RemoveSkillFromLock removes a skill from the global lock file.
func RemoveSkillFromLock(skillName string) (bool, error) {
	n, err := removeSkillsFromLock([]string{skillName})
	return n > 0, err
}

// GetSkillFromLock retrieves a single skill entry from the global lock file, or nil if absent.
func GetSkillFromLock(skillName string) (*SkillLockEntry, error) {
	lock, err := ReadSkillLock()
	if err != nil {
		return nil, err
	}
	entry, ok := lock.Skills[skillName]
	if !ok {
		return nil, nil
	}
	return &entry, nil
}

// GetAllLockedSkills returns all skill entries from the global lock file.
func GetAllLockedSkills() (map[string]SkillLockEntry, error) {
	lock, err := ReadSkillLock()
	if err != nil {
		return nil, err
	}
	return lock.Skills, nil
}

// GetSkillsBySource groups global locked skills by their source identifier, iterating skills in
// lock-file order like upstream's Object.entries(lock.skills).
func GetSkillsBySource() (map[string]SkillsBySourceGroup, error) {
	lock, err := ReadSkillLock()
	if err != nil {
		return nil, err
	}
	bySource := make(map[string]SkillsBySourceGroup)
	for _, skillName := range lock.orderedSkillNames() {
		entry := lock.Skills[skillName]
		if existing, ok := bySource[entry.Source]; ok {
			existing.Skills = append(existing.Skills, skillName)
			bySource[entry.Source] = existing
		} else {
			bySource[entry.Source] = SkillsBySourceGroup{
				Skills: []string{skillName},
				Entry:  entry,
			}
		}
	}
	return bySource, nil
}

// IsPromptDismissed checks whether a prompt key has been marked dismissed in the global lock.
func IsPromptDismissed(promptKey string) bool {
	lock, err := ReadSkillLock()
	if err != nil || lock.Dismissed == nil {
		return false
	}
	if promptKey == "findSkillsPrompt" {
		return lock.Dismissed.FindSkillsPrompt
	}
	return false
}

// DismissPrompt records a dismissed prompt in the global lock file.
func DismissPrompt(promptKey string) error {
	return updateGlobalPreferences(func(lock *SkillLockFile) {
		if lock.Dismissed == nil {
			lock.Dismissed = &DismissedPrompts{}
		}
		if promptKey == "findSkillsPrompt" {
			lock.Dismissed.FindSkillsPrompt = true
		}
	})
}

// GetLastSelectedAgents returns the last selected agents stored in the global lock file.
func GetLastSelectedAgents() ([]string, error) {
	lock, err := ReadSkillLock()
	if err != nil {
		return nil, err
	}
	return lock.LastSelectedAgents, nil
}

// SaveSelectedAgents persists the selected agents list in the global lock file.
func SaveSelectedAgents(agents []string) error {
	return updateGlobalPreferences(func(lock *SkillLockFile) {
		lock.LastSelectedAgents = agents
	})
}

// globalLockWarnWriter is where preference-write warnings go (overridable in tests).
var globalLockWarnWriter io.Writer = os.Stderr

func updateGlobalPreferences(change func(*SkillLockFile)) error {
	lock, err := ReadSkillLock()
	if err != nil {
		if IsDiagnostic(err, CodeInvalidGlobalLock) {
			fmt.Fprintf(globalLockWarnWriter, "%sWarning: %s%s\n", ansiYellow, FormatError(err), ansiReset)
			return nil
		}
		return err
	}
	change(&lock)
	return WriteSkillLock(lock)
}

// ReadLocalLockOptions controls optional migration behavior when reading skills-lock.json.
type ReadLocalLockOptions struct {
	PersistMigration bool
}

// ReadLocalLock reads the local project lock file (skills-lock.json).
// Returns an empty lock when the file does not exist; returns an error wrapping
// ErrInvalidLocalLock when the file exists on disk but is malformed or unsupported.
func ReadLocalLock(cwd string) (LocalSkillLockFile, error) {
	return ReadLocalLockWithOptions(cwd, ReadLocalLockOptions{})
}

func parseLocalLockSlow(data []byte, path string) (LocalSkillLockFile, error) {
	var rawShape map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawShape); err != nil {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: %v", ErrInvalidLocalLock, path, err)
	}
	if rawShape == nil {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: expected an object with \"version\" and \"skills\"", ErrInvalidLocalLock, path)
	}
	verRaw, hasVer := rawShape["version"]
	skillsRaw, hasSkills := rawShape["skills"]
	if !hasVer || !hasSkills {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: expected an object with \"version\" and \"skills\"", ErrInvalidLocalLock, path)
	}

	var versionNum float64
	if bytes.Equal(bytes.TrimSpace(verRaw), []byte("null")) {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: expected numeric \"version\"", ErrInvalidLocalLock, path)
	}
	if err := json.Unmarshal(verRaw, &versionNum); err != nil || versionNum != float64(int(versionNum)) {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: expected numeric \"version\"", ErrInvalidLocalLock, path)
	}

	var skillsObj map[string]json.RawMessage
	if err := json.Unmarshal(skillsRaw, &skillsObj); err != nil || skillsObj == nil {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: expected an object with \"version\" and \"skills\"", ErrInvalidLocalLock, path)
	}

	var lock LocalSkillLockFile
	if err := json.Unmarshal(verRaw, &lock.Version); err != nil {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: %v", ErrInvalidLocalLock, path, err)
	}
	if err := json.Unmarshal(skillsRaw, &lock.Skills); err != nil {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: %v", ErrInvalidLocalLock, path, err)
	}
	return lock, nil
}

func parseLocalLockFast(data []byte) (LocalSkillLockFile, bool) {
	p := fastJSONParser{src: string(data)}
	p.skipWS()
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return LocalSkillLockFile{}, false
	}
	p.pos++
	p.skipWS()
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		return LocalSkillLockFile{}, false
	}
	var (
		hasVer    bool
		hasSkills bool
		version   int
		skills    map[string]LocalSkillLockEntry
	)
	for {
		p.skipWS()
		k, ok := p.parseString()
		if !ok {
			return LocalSkillLockFile{}, false
		}
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return LocalSkillLockFile{}, false
		}
		p.pos++
		p.skipWS()
		switch k {
		case "version":
			v, ok := p.parseValue(1)
			if !ok {
				return LocalSkillLockFile{}, false
			}
			num, ok := v.(json.Number)
			if !ok {
				return LocalSkillLockFile{}, false
			}
			switch string(num) {
			case "2":
				version = 2
			case "1":
				version = 1
			default:
				return LocalSkillLockFile{}, false
			}
			hasVer = true
		case "skills":
			if hasSkills || p.pos >= len(p.src) || p.src[p.pos] != '{' {
				return LocalSkillLockFile{}, false
			}
			p.pos++
			p.skipWS()
			if skills == nil {
				est := len(data) / 260
				if est < 4 {
					est = 4
				}
				skills = make(map[string]LocalSkillLockEntry, est)
			}
			if p.pos < len(p.src) && p.src[p.pos] == '}' {
				p.pos++
				hasSkills = true
			} else {
				for {
					p.skipWS()
					sk, ok := p.parseString()
					if !ok {
						return LocalSkillLockFile{}, false
					}
					p.skipWS()
					if p.pos >= len(p.src) || p.src[p.pos] != ':' {
						return LocalSkillLockFile{}, false
					}
					p.pos++
					p.skipWS()
					if p.pos >= len(p.src) || p.src[p.pos] != '{' {
						return LocalSkillLockFile{}, false
					}
					p.pos++
					p.skipWS()
					var e LocalSkillLockEntry
					if p.pos < len(p.src) && p.src[p.pos] == '}' {
						p.pos++
					} else {
						for {
							p.skipWS()
							fk, ok := p.parseString()
							if !ok {
								return LocalSkillLockFile{}, false
							}
							p.skipWS()
							if p.pos >= len(p.src) || p.src[p.pos] != ':' {
								return LocalSkillLockFile{}, false
							}
							p.pos++
							p.skipWS()
							switch fk {
							case "source":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.Source = s
							case "sourceUrl":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.SourceUrl = s
							case "ref":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.Ref = s
							case "commit":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.Commit = s
							case "sourceType":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.SourceType = s
							case "skillPath":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.SkillPath = s
							case "version":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.Version = s
							case "via":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.Via = s
							case "computedHash":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.ComputedHash = s
							case "skillName":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.SkillName = s
							case "wellKnownDigest":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.WellKnownDigest = s
							case "installMode":
								s, ok := p.parseString()
								if !ok {
									return LocalSkillLockFile{}, false
								}
								e.InstallMode = s
							case "subagents":
								if p.pos >= len(p.src) || p.src[p.pos] != '[' {
									return LocalSkillLockFile{}, false
								}
								p.pos++
								p.skipWS()
								var subs []string
								if p.pos < len(p.src) && p.src[p.pos] == ']' {
									p.pos++
									subs = []string{}
								} else {
									for {
										p.skipWS()
										sa, ok := p.parseString()
										if !ok {
											return LocalSkillLockFile{}, false
										}
										subs = append(subs, sa)
										p.skipWS()
										if p.pos >= len(p.src) {
											return LocalSkillLockFile{}, false
										}
										if p.src[p.pos] == ',' {
											p.pos++
											continue
										}
										if p.src[p.pos] == ']' {
											p.pos++
											break
										}
										return LocalSkillLockFile{}, false
									}
								}
								e.Subagents = subs
							default:
								return LocalSkillLockFile{}, false
							}
							p.skipWS()
							if p.pos >= len(p.src) {
								return LocalSkillLockFile{}, false
							}
							if p.src[p.pos] == ',' {
								p.pos++
								continue
							}
							if p.src[p.pos] == '}' {
								p.pos++
								break
							}
							return LocalSkillLockFile{}, false
						}
					}
					skills[sk] = e
					p.skipWS()
					if p.pos >= len(p.src) {
						return LocalSkillLockFile{}, false
					}
					if p.src[p.pos] == ',' {
						p.pos++
						continue
					}
					if p.src[p.pos] == '}' {
						p.pos++
						hasSkills = true
						break
					}
					return LocalSkillLockFile{}, false
				}
			}
		default:
			if strings.EqualFold(k, "version") || strings.EqualFold(k, "skills") {
				return LocalSkillLockFile{}, false
			}
			if _, ok := p.parseValue(1); !ok {
				return LocalSkillLockFile{}, false
			}
		}
		p.skipWS()
		if p.pos >= len(p.src) {
			return LocalSkillLockFile{}, false
		}
		if p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return LocalSkillLockFile{}, false
	}
	p.skipWS()
	if p.pos != len(p.src) || !hasVer || !hasSkills {
		return LocalSkillLockFile{}, false
	}
	return LocalSkillLockFile{Version: version, Skills: skills}, true
}

// ReadLocalLockWithOptions reads skills-lock.json and optionally persists a v1 -> v2
// migration back to disk (#2685).
func ReadLocalLockWithOptions(cwd string, opts ReadLocalLockOptions) (LocalSkillLockFile, error) {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	path := GetLocalLockPath(cwd)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return createEmptyLocalLock(), nil
		}
		return LocalSkillLockFile{}, err
	}

	lock, ok := parseLocalLockFast(data)
	if !ok {
		lock, err = parseLocalLockSlow(data, path)
		if err != nil {
			return LocalSkillLockFile{}, err
		}
	}

	if lock.Version != LocalLockVer && lock.Version != legacyLocalLockVer {
		return LocalSkillLockFile{}, fmt.Errorf("%w: Invalid %s: unsupported lock version %d (expected %d)", ErrInvalidLocalLock, path, lock.Version, LocalLockVer)
	}
	if lock.Skills == nil {
		lock.Skills = make(map[string]LocalSkillLockEntry)
	}

	wasLegacy := lock.Version == legacyLocalLockVer
	if wasLegacy {
		for name, entry := range lock.Skills {
			installedDir := GetCanonicalPath(name, false, cwd)
			entry.ComputedHash = migrateComputedHash(installedDir, entry.ComputedHash)
			lock.Skills[name] = entry
		}
		lock.Version = LocalLockVer
	}

	for name, entry := range lock.Skills {
		if entry.SourceType == "local" && entry.Source != "" && !filepath.IsAbs(entry.Source) {
			entry.Source = filepath.Clean(filepath.Join(cwd, filepath.FromSlash(entry.Source)))
			lock.Skills[name] = entry
		}
	}

	if wasLegacy && opts.PersistMigration {
		_ = WriteLocalLock(lock, cwd)
	}

	return lock, nil
}

func migrateComputedHash(installedDir, v1Hash string) string {
	if v1Hash == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(installedDir, "SKILL.md")); err != nil {
		return ""
	}
	legacy, err := ComputeLegacySkillFolderHash(installedDir)
	if err != nil || legacy != v1Hash {
		return ""
	}
	v2, err := ComputeSkillFolderHash(installedDir)
	if err != nil {
		return ""
	}
	return v2
}

// GetLockedSkillState compares an installed skill directory against its local lock entry (#2685).
// Returns "missing", "tracked", or "modified".
func GetLockedSkillState(skillName string, entry LocalSkillLockEntry, cwd, dir string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if dir == "" {
		dir = GetCanonicalPath(skillName, false, cwd)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
		return "missing"
	}
	if entry.ComputedHash == "" {
		return "modified"
	}
	h, err := ComputeSkillFolderHash(dir)
	if err == nil && h == entry.ComputedHash {
		return "tracked"
	}
	return "modified"
}

func createEmptyLocalLock() LocalSkillLockFile {
	return LocalSkillLockFile{
		Version: LocalLockVer,
		Skills:  make(map[string]LocalSkillLockEntry),
	}
}

func getPortableLocalSource(source, lockDir string) string {
	absLockDir, err := filepath.Abs(lockDir)
	if err != nil {
		absLockDir = filepath.Clean(lockDir)
	}
	var absSource string
	if filepath.IsAbs(source) {
		absSource = filepath.Clean(source)
	} else {
		absSource = filepath.Clean(filepath.Join(absLockDir, filepath.FromSlash(source)))
	}

	rel, err := filepath.Rel(absLockDir, absSource)
	if err != nil || filepath.IsAbs(rel) {
		return filepath.ToSlash(absSource)
	}

	portable := filepath.ToSlash(rel)
	if portable == "" || portable == "." {
		return "."
	}
	if portable == ".." || strings.HasPrefix(portable, "../") {
		return portable
	}
	return "./" + portable
}

// The lock is held only for one read and one write, so a lock older than
// localLockStaleAge was left by a crashed process. It must be shorter than
// localLockAcquireTimeout, or a waiter gives up before it may break the stale lock (#2750).
var (
	localLockAcquireTimeout = 10 * time.Second
	localLockStaleAge       = 5 * time.Second
)

func lockRandomHex(n int) string {
	if n <= 16 {
		var raw [16]byte
		var out [32]byte
		_, _ = rand.Read(raw[:n])
		hex.Encode(out[:n*2], raw[:n])
		return string(out[:n*2])
	}
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func lockJitterMs(max int) int {
	var b [1]byte
	_, _ = rand.Read(b[:])
	return int(b[0]) % max
}

// statWithFileID stats path and eagerly populates its platform file ID so os.SameFile
// remains valid after path is renamed (on Windows, os.Stat loads file IDs lazily by path).
func statWithFileID(path string) (os.FileInfo, error) {
	st, err := os.Stat(path)
	if err == nil {
		_ = os.SameFile(st, st)
	}
	return st, err
}

// breakStaleLock removes a stale companion lock file without removing a live one (#2750).
// Moving it to a unique name lets only one waiter claim it; if another waiter broke it
// first and a new holder took the lock in between, the moved file is that live lock and
// is linked back.
func breakStaleLock(mutexPath string, stale os.FileInfo) {
	if stale != nil {
		_ = os.SameFile(stale, stale)
	}
	staleData, _ := os.ReadFile(mutexPath)
	claimed := fmt.Sprintf("%s.%d.%s.stale", mutexPath, os.Getpid(), lockRandomHex(6))
	if err := os.Rename(mutexPath, claimed); err != nil {
		return
	}
	if moved, err := statWithFileID(claimed); err == nil {
		movedData, _ := os.ReadFile(claimed)
		if !os.SameFile(moved, stale) || !moved.ModTime().Equal(stale.ModTime()) || !bytes.Equal(movedData, staleData) {
			_ = os.Link(claimed, mutexPath)
		}
	}
	_ = os.Remove(claimed)
}

// withLocalLock serializes local lockfile mutations both in-process and across OS processes
// using an exclusive companion lock file (#2750).
func withLocalLock(lockPath string, fn func() error) error {
	absPath, err := filepath.Abs(lockPath)
	if err != nil {
		absPath = filepath.Clean(lockPath)
	}
	mutexPath := absPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(mutexPath), 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", filepath.Dir(mutexPath), err)
	}
	deadline := time.Now().Add(localLockAcquireTimeout)
	token := fmt.Sprintf("%d:%s", os.Getpid(), lockRandomHex(8))
	var ownedInfo os.FileInfo
	for {
		f, err := os.OpenFile(mutexPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if err == nil {
			_, _ = f.WriteString(token)
			ownedInfo, _ = f.Stat()
			if ownedInfo != nil {
				_ = os.SameFile(ownedInfo, ownedInfo)
			}
			_ = f.Close()
			break
		}
		if !os.IsExist(err) {
			return err
		}
		if !time.Now().Before(deadline) {
			return ErrLocalLockBusy(mutexPath, err)
		}
		if st, statErr := statWithFileID(mutexPath); statErr == nil && time.Since(st.ModTime()) > localLockStaleAge {
			breakStaleLock(mutexPath, st)
			continue
		}
		time.Sleep(time.Duration(10+lockJitterMs(15)) * time.Millisecond)
	}
	defer func() {
		if ownedInfo == nil {
			_ = os.Remove(mutexPath)
			return
		}
		if cur, err := statWithFileID(mutexPath); err == nil && os.SameFile(cur, ownedInfo) {
			if data, rerr := os.ReadFile(mutexPath); rerr == nil && string(data) == token {
				_ = os.Remove(mutexPath)
			}
		}
	}()
	return fn()
}

func isRetryableRenameErr(err error) bool {
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EBUSY) {
		return true
	}
	// On Windows, ERROR_SHARING_VIOLATION (32) and ERROR_LOCK_VIOLATION (33)
	// correspond to Node's EBUSY when another process briefly holds the file.
	var errno syscall.Errno
	if errors.As(err, &errno) && (errno == 32 || errno == 33) {
		return true
	}
	return false
}

func renameWithWindowsRetry(src, dest string) error {
	maxAttempts := 1
	if runtime.GOOS == "windows" {
		maxAttempts = 5
	}
	for attempt := 1; ; attempt++ {
		err := os.Rename(src, dest)
		if err == nil {
			return nil
		}
		if attempt < maxAttempts && isRetryableRenameErr(err) {
			time.Sleep(time.Duration(attempt*15) * time.Millisecond)
			continue
		}
		return err
	}
}

func writeFileAtomic(path string, data []byte) error {
	// Preserve write-permission errors on read-only lock files across POSIX (where rename
	// mutates the parent directory rather than checking target file permissions).
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		_ = f.Close()
	} else if !os.IsNotExist(err) {
		return err
	}

	tempPath := fmt.Sprintf("%s.%d.%s.tmp", path, os.Getpid(), lockRandomHex(6))
	if err := os.WriteFile(tempPath, data, 0o666); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := renameWithWindowsRetry(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

func writeLocalLockUnlocked(lock LocalSkillLockFile, cwd, path string) error {
	skills := lock.Skills
	needsNorm := false
	for _, entry := range lock.Skills {
		if entry.SourceType == "local" && entry.Source != "" {
			needsNorm = true
			break
		}
	}
	if needsNorm {
		normalizedSkills := make(map[string]LocalSkillLockEntry, len(lock.Skills))
		for k, entry := range lock.Skills {
			if entry.SourceType == "local" && entry.Source != "" {
				entry.Source = getPortableLocalSource(entry.Source, cwd)
			}
			normalizedSkills[k] = entry
		}
		skills = normalizedSkills
	}

	outLock := LocalSkillLockFile{
		Version: lock.Version,
		Skills:  skills,
	}
	if outLock.Version == 0 {
		outLock.Version = LocalLockVer
	}

	data := marshalPrettyLocalLock(outLock, true)

	if err := writeFileAtomic(path, data); err != nil {
		return fmt.Errorf("write local lock %s: %w", path, err)
	}
	return nil
}

// WriteLocalLock writes the local project lock file with deterministically sorted skill keys,
// serialized and atomically replaced (#2606, #2750).
func WriteLocalLock(lock LocalSkillLockFile, cwd string) error {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	path := GetLocalLockPath(cwd)
	return withLocalLock(path, func() error {
		return writeLocalLockUnlocked(lock, cwd, path)
	})
}

type localLockMutation struct {
	name  string
	entry LocalSkillLockEntry
}

func addSkillsToLocalLock(items []localLockMutation, cwd string) error {
	if len(items) == 0 {
		return nil
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	path := GetLocalLockPath(cwd)
	return withLocalLock(path, func() error {
		lock, err := ReadLocalLock(cwd)
		if err != nil {
			return err
		}
		for _, it := range items {
			lock.Skills[it.name] = it.entry
		}
		return writeLocalLockUnlocked(lock, cwd, path)
	})
}

// AddSkillToLocalLock adds or updates a skill in the local project lock file under the lock (#2750).
func AddSkillToLocalLock(skillName string, entry LocalSkillLockEntry, cwd string) error {
	return addSkillsToLocalLock([]localLockMutation{{name: skillName, entry: entry}}, cwd)
}

func removeSkillsFromLocalLock(skillNames []string, cwd string) (int, error) {
	if len(skillNames) == 0 {
		return 0, nil
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	path := GetLocalLockPath(cwd)
	removed := 0
	err := withLocalLock(path, func() error {
		lock, err := ReadLocalLock(cwd)
		if err != nil {
			return err
		}
		count := 0
		for _, name := range skillNames {
			if _, ok := lock.Skills[name]; ok {
				delete(lock.Skills, name)
				count++
			}
		}
		if count == 0 {
			return nil
		}
		if err := writeLocalLockUnlocked(lock, cwd, path); err != nil {
			return err
		}
		removed = count
		return nil
	})
	return removed, err
}

// RemoveSkillFromLocalLock removes a skill from the local project lock file under the lock (#2750).
func RemoveSkillFromLocalLock(skillName string, cwd string) (bool, error) {
	n, err := removeSkillsFromLocalLock([]string{skillName}, cwd)
	return n > 0, err
}

// LockChangeReason explains why recording entry for skillName would mutate skills-lock.json,
// or returns "" when it matches the existing locked entry (used for --frozen-lockfile).
func LockChangeReason(lock LocalSkillLockFile, skillName string, entry LocalSkillLockEntry) string {
	locked, ok := lock.Skills[skillName]
	if !ok {
		return fmt.Sprintf("%s is not in skills-lock.json", skillName)
	}
	if locked.ComputedHash == "" {
		return fmt.Sprintf("%s has no content hash in skills-lock.json (migrated from version 1, and the installed skill was missing or did not match)", skillName)
	}
	if locked.ComputedHash != entry.ComputedHash {
		return fmt.Sprintf("%s has changed since skills-lock.json was written", skillName)
	}
	if locked.Version != entry.Version {
		newVer := entry.Version
		if newVer == "" {
			newVer = "unknown"
		}
		oldVer := locked.Version
		if oldVer == "" {
			oldVer = "unknown"
		}
		return fmt.Sprintf("%s comes from version %s, skills-lock.json has %s", skillName, newVer, oldVer)
	}
	return ""
}

// FrozenLockfileError formats a --frozen-lockfile drift failure message matching upstream.
func FrozenLockfileError(changes []string) error {
	lines := make([]string, 0, len(changes)+2)
	lines = append(lines, "Cannot install with --frozen-lockfile because skills-lock.json is not up to date:")
	for _, c := range changes {
		lines = append(lines, "  "+c)
	}
	lines = append(lines, "Run again with --no-frozen-lockfile to update it.")
	return errors.New(strings.Join(lines, "\n"))
}

// HashedFile is a relative slash path and its raw bytes for HashSkillFiles (#2685).
type HashedFile struct {
	Path    string
	Content []byte
}

var (
	skillHashExcludeFiles = map[string]bool{
		"metadata.json": true,
	}
	skillHashExcludeDirs = map[string]bool{
		".git":           true,
		"__pycache__":    true,
		"__pypackages__": true,
	}
)

// IsExcluded reports whether a directory entry is excluded from installed skills and hashes.
func IsExcluded(name string, isDir bool) bool {
	if isDir {
		return skillHashExcludeDirs[name]
	}
	return skillHashExcludeFiles[name] || strings.HasPrefix(name, "_")
}

// IsExcludedPath reports whether a slash-separated or native relative path inside a skill
// should be excluded from installation and hashing.
func IsExcludedPath(relPath string) bool {
	parts := strings.FieldsFunc(strings.ReplaceAll(relPath, `\`, "/"), func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return false
	}
	for i := 0; i < len(parts)-1; i++ {
		if IsExcluded(parts[i], true) {
			return true
		}
	}
	return IsExcluded(parts[len(parts)-1], false)
}

var hashReadBufPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, 0, 32*1024)
		return &b
	},
}

func readFileInto(path string, buf []byte) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return buf, err
	}
	defer f.Close()
	buf = buf[:0]
	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		n, rerr := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if rerr != nil {
			if rerr == io.EOF {
				return buf, nil
			}
			return buf, rerr
		}
	}
}

func countCRLFToStrip(content []byte) int {
	if bytes.IndexByte(content, 0) >= 0 || bytes.IndexByte(content, '\r') < 0 {
		return 0
	}
	count := 0
	rem := content
	for {
		idx := bytes.IndexByte(rem, '\r')
		if idx < 0 || idx+1 >= len(rem) {
			break
		}
		if rem[idx+1] == '\n' {
			count++
			rem = rem[idx+2:]
		} else {
			rem = rem[idx+1:]
		}
	}
	return count
}

func writeFramedSkillFile(w io.Writer, path string, content []byte, hdrBuf []byte) {
	crlf := countCRLFToStrip(content)
	normLen := len(content) - crlf
	hdr := hdrBuf[:0]
	hdr = append(hdr, path...)
	hdr = append(hdr, 0)
	hdr = strconv.AppendInt(hdr, int64(normLen), 10)
	hdr = append(hdr, 0)
	_, _ = w.Write(hdr)
	if crlf == 0 {
		_, _ = w.Write(content)
		return
	}
	rem := content
	for {
		idx := bytes.IndexByte(rem, '\r')
		if idx < 0 || idx+1 >= len(rem) {
			if len(rem) > 0 {
				_, _ = w.Write(rem)
			}
			break
		}
		if rem[idx+1] == '\n' {
			if idx > 0 {
				_, _ = w.Write(rem[:idx])
			}
			// Skip '\r'; '\n' stays at the start of the next span.
			rem = rem[idx+1:]
		} else {
			_, _ = w.Write(rem[:idx+1])
			rem = rem[idx+1:]
		}
	}
}

// HashSkillFiles computes the portable v2 SHA-256 content digest for a set of skill files (#2685):
//   - Paths use forward slashes and are sorted by UTF-8 byte order.
//   - Text files (no NUL byte) normalize CRLF to LF.
//   - Each file is framed as "<path>\0<byteLength>\0<content>".
func HashSkillFiles(files []HashedFile) string {
	type normFile struct {
		path    string
		content []byte
	}
	entries := make([]normFile, len(files))
	for i, f := range files {
		p := f.Path
		if strings.IndexByte(p, '\\') >= 0 {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		entries[i] = normFile{path: p, content: f.Content}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].path < entries[j].path
	})
	h := sha256.New()
	var hdrStack [256]byte
	for _, e := range entries {
		writeFramedSkillFile(h, e.path, e.content, hdrStack[:0])
	}
	var sum [sha256.Size]byte
	var hexOut [sha256.Size * 2]byte
	h.Sum(sum[:0])
	hex.Encode(hexOut[:], sum[:])
	return string(hexOut[:])
}

func isWithinSkillRoot(root, candidate string) bool {
	if candidate == root {
		return true
	}
	if filepath.IsAbs(root) && filepath.IsAbs(candidate) {
		r := strings.TrimSuffix(filepath.Clean(root), string(filepath.Separator))
		c := filepath.Clean(candidate)
		return c == r || strings.HasPrefix(c, r+string(filepath.Separator))
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." {
		return true
	}
	if filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type skillFolderFileRef struct {
	relPath  string
	fullPath string
}

func walkSkillFolderFileRefs(skillDir string) ([]skillFolderFileRef, error) {
	root, err := filepath.EvalSymlinks(skillDir)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(root) {
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
	} else {
		root = filepath.Clean(root)
	}
	var refs []skillFolderFileRef
	ancestors := make(map[string]bool, 4)
	var walk func(dir, realDir, prefix string) error
	walk = func(dir, realDir, prefix string) error {
		if ancestors[realDir] {
			return nil
		}
		ancestors[realDir] = true
		defer delete(ancestors, realDir)

		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			typ := entry.Type()
			isDir := typ.IsDir()
			fullPath := filepath.Join(dir, name)
			relPath := prefix + name
			childReal := ""

			if typ&os.ModeSymlink != 0 {
				target, err := filepath.EvalSymlinks(fullPath)
				if err != nil {
					continue
				}
				if !filepath.IsAbs(target) {
					if abs, err := filepath.Abs(target); err == nil {
						target = abs
					}
				} else {
					target = filepath.Clean(target)
				}
				if !isWithinSkillRoot(root, target) {
					continue
				}
				st, err := os.Stat(target)
				if err != nil {
					continue
				}
				isDir = st.IsDir()
				if !isDir && !st.Mode().IsRegular() {
					continue
				}
				if IsExcluded(name, isDir) {
					continue
				}
				childReal = target
			} else {
				if IsExcluded(name, isDir) {
					continue
				}
				if isDir {
					childReal = filepath.Join(realDir, name)
				} else if !typ.IsRegular() {
					continue
				}
			}

			if isDir {
				if err := walk(fullPath, childReal, relPath+"/"); err != nil {
					return err
				}
			} else {
				refs = append(refs, skillFolderFileRef{relPath: relPath, fullPath: fullPath})
			}
		}
		return nil
	}
	if err := walk(root, root, ""); err != nil {
		return nil, err
	}
	return refs, nil
}

// ComputeSkillFolderHash computes the portable v2 SHA-256 hash of a skill directory (#2685),
// matching computeSkillFolderHash in upstream src/skill-hash.ts.
func ComputeSkillFolderHash(skillDir string) (string, error) {
	refs, err := walkSkillFolderFileRefs(skillDir)
	if err != nil {
		return "", err
	}
	for i := range refs {
		if strings.IndexByte(refs[i].relPath, '\\') >= 0 {
			refs[i].relPath = strings.ReplaceAll(refs[i].relPath, `\`, "/")
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].relPath < refs[j].relPath
	})
	bp := hashReadBufPool.Get().(*[]byte)
	buf := *bp
	defer func() {
		if cap(buf) <= 4<<20 {
			*bp = buf[:0]
			hashReadBufPool.Put(bp)
		}
	}()
	h := sha256.New()
	var hdrStack [256]byte
	for _, r := range refs {
		buf, err = readFileInto(r.fullPath, buf)
		if err != nil {
			return "", err
		}
		writeFramedSkillFile(h, r.relPath, buf, hdrStack[:0])
	}
	var sum [sha256.Size]byte
	var hexOut [sha256.Size * 2]byte
	h.Sum(sum[:0])
	hex.Encode(hexOut[:], sum[:])
	return string(hexOut[:]), nil
}

// CollectSkillFolderFiles returns the files ComputeSkillFolderHash hashes for skillDir (#2722).
func CollectSkillFolderFiles(skillDir string) ([]HashedFile, error) {
	refs, err := walkSkillFolderFileRefs(skillDir)
	if err != nil {
		return nil, err
	}
	files := make([]HashedFile, 0, len(refs))
	for _, r := range refs {
		content, err := os.ReadFile(r.fullPath)
		if err != nil {
			return nil, err
		}
		files = append(files, HashedFile{Path: r.relPath, Content: content})
	}
	return files, nil
}

// ComputeLegacySkillFolderHash computes the legacy lock v1 SHA-256 hash used only to verify
// and migrate version 1 skills-lock.json files (#2685).
func ComputeLegacySkillFolderHash(skillDir string) (string, error) {
	var files []struct {
		relPath string
		content []byte
	}
	err := filepath.Walk(skillDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" || info.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		files = append(files, struct {
			relPath string
			content []byte
		}{rel, content})
		return nil
	})
	if err != nil {
		return "", err
	}

	coll := newLocaleCollator()
	sort.SliceStable(files, func(i, j int) bool {
		return localePathCompare(coll, files[i].relPath, files[j].relPath) < 0
	})

	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.relPath))
		h.Write(f.content)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var skillsShBinaryExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true,
	".pdf": true, ".zip": true, ".gz": true, ".tgz": true,
	".mp4": true, ".mov": true, ".mp3": true, ".wav": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".wasm": true,
	".parquet": true, ".arrow": true, ".pickle": true, ".pkl": true,
	".npy": true, ".npz": true, ".model": true, ".onnx": true,
	".pt": true, ".pth": true, ".h5": true, ".hdf5": true, ".safetensors": true,
}

var skillsShExcludedSegments = map[string]bool{
	".git":         true,
	"node_modules": true,
	".next":        true,
	"dist":         true,
	"build":        true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

func skillsShExtname(slashPath string) string {
	base := slashPath
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 {
		return ""
	}
	ext := base[dot:]
	for i := 0; i < len(ext); i++ {
		if ext[i] >= 'A' && ext[i] <= 'Z' {
			return strings.ToLower(ext)
		}
	}
	return ext
}

func nextUTF16Unit(s string, pos int, pending uint16) (unit uint16, nextPos int, nextPending uint16, ok bool) {
	if pending != 0 {
		return pending, pos, 0, true
	}
	if pos >= len(s) {
		return 0, pos, 0, false
	}
	c := s[pos]
	if c < 0x80 {
		return uint16(c), pos + 1, 0, true
	}
	r, size := utf8.DecodeRuneInString(s[pos:])
	if r >= 0x10000 && r <= 0x10FFFF {
		r1, r2 := utf16.EncodeRune(r)
		return uint16(r1), pos + size, uint16(r2), true
	}
	if r >= 0xD800 && r <= 0xDFFF {
		r = utf8.RuneError
	}
	return uint16(r), pos + size, 0, true
}

func utf16CodeUnitLess(a, b string) bool {
	// Zero-alloc ASCII fast path.
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] < 0x80 && b[i] < 0x80 {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
		i++
	}
	if i == len(a) || i == len(b) {
		return len(a) < len(b)
	}
	pa, pb := i, i
	var penda, pendb uint16
	for {
		ua, npa, npea, oka := nextUTF16Unit(a, pa, penda)
		ub, npb, npeb, okb := nextUTF16Unit(b, pb, pendb)
		if !oka || !okb {
			return !oka && okb
		}
		if ua != ub {
			return ua < ub
		}
		pa, penda = npa, npea
		pb, pendb = npb, npeb
	}
}

func collectSkillsShDir(dir, prefix string, out *[]SkillTreeFile) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		typ := entry.Type()
		if typ&os.ModeSymlink != 0 {
			continue
		}
		full := filepath.Join(dir, name)
		if typ.IsDir() {
			if !skillsShExcludedSegments[name] {
				if err := collectSkillsShDir(full, prefix+name+"/", out); err != nil {
					return err
				}
			}
		} else if typ.IsRegular() {
			slashRel := prefix + name
			if skillsShBinaryExtensions[skillsShExtname(name)] {
				continue
			}
			raw, err := os.ReadFile(full)
			if err != nil {
				return err
			}
			*out = append(*out, SkillTreeFile{
				Path:     slashRel,
				Contents: decodeUTF8WHATWG(raw),
			})
		}
	}
	return nil
}

// CollectSkillsShFiles collects text files in dir as skills.sh reads them (skipping symlinks,
// binary extensions, and excluded build/dependency directories), matching src/skills-sh-hash.ts.
func CollectSkillsShFiles(dir string) ([]SkillTreeFile, error) {
	files := []SkillTreeFile{}
	if err := collectSkillsShDir(dir, "", &files); err != nil {
		return nil, err
	}
	return files, nil
}

// ComputeSkillsShTreeHashFromFiles computes the unambiguous skills-sh-tree-v2 SHA-256 tree hash
// matching computeSkillsShTreeHash in upstream src/skills-sh-hash.ts.
func ComputeSkillsShTreeHashFromFiles(files []SkillTreeFile) string {
	sorted := make([]SkillTreeFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool {
		return utf16CodeUnitLess(sorted[i].Path, sorted[j].Path)
	})

	h := sha256.New()
	var numBuf [64]byte
	hdr := append(numBuf[:0], "skills-sh-tree-v2\n"...)
	hdr = strconv.AppendInt(hdr, int64(len(sorted)), 10)
	hdr = append(hdr, '\n')
	h.Write(hdr)
	for _, f := range sorted {
		ln := strconv.AppendInt(numBuf[:0], int64(len(f.Path)), 10)
		ln = append(ln, '\n')
		h.Write(ln)
		_, _ = io.WriteString(h, f.Path)
		ln = strconv.AppendInt(numBuf[:0], int64(len(f.Contents)), 10)
		ln = append(ln, '\n')
		h.Write(ln)
		_, _ = io.WriteString(h, f.Contents)
	}
	var sum [sha256.Size]byte
	var hexOut [sha256.Size * 2]byte
	h.Sum(sum[:0])
	hex.Encode(hexOut[:], sum[:])
	return string(hexOut[:])
}

// ComputeSkillsShTreeHash reads dir via CollectSkillsShFiles and returns its skills-sh-tree-v2 hash.
func ComputeSkillsShTreeHash(dir string) (string, error) {
	type fileRef struct {
		slashRel string
		full     string
	}
	var refs []fileRef
	var walk func(cur, prefix string) error
	walk = func(cur, prefix string) error {
		entries, err := os.ReadDir(cur)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			typ := entry.Type()
			if typ&os.ModeSymlink != 0 {
				continue
			}
			full := filepath.Join(cur, name)
			if typ.IsDir() {
				if !skillsShExcludedSegments[name] {
					if err := walk(full, prefix+name+"/"); err != nil {
						return err
					}
				}
			} else if typ.IsRegular() {
				if skillsShBinaryExtensions[skillsShExtname(name)] {
					continue
				}
				refs = append(refs, fileRef{slashRel: prefix + name, full: full})
			}
		}
		return nil
	}
	if err := walk(dir, ""); err != nil {
		return "", err
	}
	sort.Slice(refs, func(i, j int) bool {
		return utf16CodeUnitLess(refs[i].slashRel, refs[j].slashRel)
	})
	bp := hashReadBufPool.Get().(*[]byte)
	buf := *bp
	defer func() {
		if cap(buf) <= 4<<20 {
			*bp = buf[:0]
			hashReadBufPool.Put(bp)
		}
	}()
	h := sha256.New()
	var numBuf [64]byte
	hdr := append(numBuf[:0], "skills-sh-tree-v2\n"...)
	hdr = strconv.AppendInt(hdr, int64(len(refs)), 10)
	hdr = append(hdr, '\n')
	h.Write(hdr)
	for _, r := range refs {
		var err error
		buf, err = readFileInto(r.full, buf)
		if err != nil {
			return "", err
		}
		ln := strconv.AppendInt(numBuf[:0], int64(len(r.slashRel)), 10)
		ln = append(ln, '\n')
		h.Write(ln)
		_, _ = io.WriteString(h, r.slashRel)
		if utf8.Valid(buf) {
			ln = strconv.AppendInt(numBuf[:0], int64(len(buf)), 10)
			ln = append(ln, '\n')
			h.Write(ln)
			h.Write(buf)
		} else {
			decoded := decodeUTF8WHATWG(buf)
			ln = strconv.AppendInt(numBuf[:0], int64(len(decoded)), 10)
			ln = append(ln, '\n')
			h.Write(ln)
			_, _ = io.WriteString(h, decoded)
		}
	}
	var sum [sha256.Size]byte
	var hexOut [sha256.Size * 2]byte
	h.Sum(sum[:0])
	hex.Encode(hexOut[:], sum[:])
	return string(hexOut[:]), nil
}

// ComputeSkillTreeHash computes the skills.sh tree hash (skills-sh-tree-v2) for dir.
func ComputeSkillTreeHash(dir string) (string, error) {
	return ComputeSkillsShTreeHash(dir)
}

var emptyGitTreeSHA1 = sha1.Sum([]byte("tree 0\x00"))

func gitBlobSHA1(data []byte) [20]byte {
	h := sha1.New()
	var hdr [32]byte
	b := append(hdr[:0], "blob "...)
	b = strconv.AppendInt(b, int64(len(data)), 10)
	b = append(b, 0)
	h.Write(b)
	h.Write(data)
	var out [20]byte
	h.Sum(out[:0])
	return out
}

func computeGitTreeSHA1Raw(dir string, readBuf *[]byte) ([20]byte, bool, error) {
	var zero [20]byte
	entries, err := os.ReadDir(dir)
	if err != nil {
		return zero, false, err
	}

	type treeItem struct {
		mode    string
		name    string
		sortKey string
		sha     [20]byte
	}
	items := make([]treeItem, 0, len(entries))

	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		full := filepath.Join(dir, name)
		typ := entry.Type()
		switch {
		case typ&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return zero, false, err
			}
			items = append(items, treeItem{
				mode:    "120000",
				name:    name,
				sortKey: name,
				sha:     gitBlobSHA1([]byte(filepath.ToSlash(target))),
			})
		case typ.IsDir():
			subSHA, nonEmpty, err := computeGitTreeSHA1Raw(full, readBuf)
			if err != nil {
				return zero, false, err
			}
			if !nonEmpty {
				continue
			}
			items = append(items, treeItem{
				mode:    "40000",
				name:    name,
				sortKey: name + "/",
				sha:     subSHA,
			})
		case typ.IsRegular():
			info, err := entry.Info()
			if err != nil {
				return zero, false, err
			}
			*readBuf, err = readFileInto(full, *readBuf)
			if err != nil {
				return zero, false, err
			}
			gitMode := "100644"
			if info.Mode()&0111 != 0 {
				gitMode = "100755"
			}
			items = append(items, treeItem{
				mode:    gitMode,
				name:    name,
				sortKey: name,
				sha:     gitBlobSHA1(*readBuf),
			})
		}
	}

	if len(items) == 0 && dir != "" {
		// Empty tree object in Git is `tree 0\x00` when at root, or omitted as a subdirectory.
		return emptyGitTreeSHA1, false, nil
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].sortKey < items[j].sortKey
	})

	bodyLen := 0
	for _, it := range items {
		bodyLen += len(it.mode) + 1 + len(it.name) + 1 + 20
	}
	h := sha1.New()
	var hdr [32]byte
	hb := append(hdr[:0], "tree "...)
	hb = strconv.AppendInt(hb, int64(bodyLen), 10)
	hb = append(hb, 0)
	h.Write(hb)
	var lineBuf [256]byte
	for _, it := range items {
		lb := lineBuf[:0]
		lb = append(lb, it.mode...)
		lb = append(lb, ' ')
		lb = append(lb, it.name...)
		lb = append(lb, 0)
		lb = append(lb, it.sha[:]...)
		h.Write(lb)
	}
	var out [20]byte
	h.Sum(out[:0])
	return out, true, nil
}

// ComputeGitTreeHash computes the Git tree SHA-1 hex digest of dir in pure Go,
// matching Git's native `git write-tree` / GitHub Trees API folder SHA.
func ComputeGitTreeHash(dir string) (string, error) {
	bp := hashReadBufPool.Get().(*[]byte)
	buf := *bp
	defer func() {
		if cap(buf) <= 4<<20 {
			*bp = buf[:0]
			hashReadBufPool.Put(bp)
		}
	}()
	sha, _, err := computeGitTreeSHA1Raw(dir, &buf)
	if err != nil {
		return "", err
	}
	var hexOut [40]byte
	hex.Encode(hexOut[:], sha[:])
	return string(hexOut[:]), nil
}

// GetGitRepoTreeHash resolves HEAD:<folderPath> via git rev-parse in a cloned repository,
// matching getGitTreeHash(repoDir, skillPath) in upstream src/git.ts. It delegates to
// GetGitTreeHash (source_parser.go), which applies the clone timeout and hardened git env.
func GetGitRepoTreeHash(repoDir, skillPath string) string {
	return GetGitTreeHash(repoDir, skillPath)
}

// --- JavaScript-compatible collation (String.prototype.localeCompare) ---

// newLocaleCollator returns a collator that approximates Node's default
// String.prototype.localeCompare: CLDR root collation, tertiary strength, punctuation and
// whitespace not ignorable. The golang.org/x/text tables (Unicode 6.2, CLDR 23) are older than
// Node's ICU data, so characters added or reordered since then can sort differently (see the
// known approximations in AGENTS.md). A Collator is not safe for concurrent use, so callers
// create one per sort.
func newLocaleCollator() *collate.Collator {
	return collate.New(language.Und)
}

// localePathCompare orders paths with c and breaks collation ties (strings Node also treats
// as equal, such as NFC and NFD spellings) by byte order, so the result is deterministic.
func localePathCompare(c *collate.Collator, a, b string) int {
	if r := c.CompareString(a, b); r != 0 {
		return r
	}
	return strings.Compare(a, b)
}

// decodeUTF8WHATWG decodes b like Node's buffer.toString('utf8'): each maximal subpart of an
// ill-formed sequence becomes one U+FFFD (WHATWG Encoding Standard UTF-8 decoder). This
// differs from both string(b) and strings.ToValidUTF8.
func decodeUTF8WHATWG(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 8)
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			sb.WriteByte(c)
			i++
			continue
		}
		need := 0
		lower, upper := byte(0x80), byte(0xBF)
		switch {
		case c >= 0xC2 && c <= 0xDF:
			need = 1
		case c >= 0xE0 && c <= 0xEF:
			need = 2
			if c == 0xE0 {
				lower = 0xA0
			} else if c == 0xED {
				upper = 0x9F
			}
		case c >= 0xF0 && c <= 0xF4:
			need = 3
			if c == 0xF0 {
				lower = 0x90
			} else if c == 0xF4 {
				upper = 0x8F
			}
		default:
			sb.WriteString("\uFFFD")
			i++
			continue
		}
		j := i + 1
		ok := true
		for k := 0; k < need; k++ {
			if j >= len(b) || b[j] < lower || b[j] > upper {
				ok = false
				break
			}
			lower, upper = 0x80, 0xBF
			j++
		}
		if !ok {
			// The byte at j (if any) is not consumed; it starts the next sequence.
			sb.WriteString("\uFFFD")
			i = j
			continue
		}
		sb.Write(b[i:j])
		i = j
	}
	return sb.String()
}

// --- Order-preserving JSON compatible with JSON.parse / JSON.stringify ---

// jsonObject is a JSON object that keeps key insertion order. Values are nil, bool,
// json.Number, string, []interface{} or *jsonObject.
type jsonObject struct {
	keys []string
	vals map[string]interface{}
}

func newJSONObject() *jsonObject {
	return &jsonObject{vals: make(map[string]interface{})}
}

func newJSONObjectWithCap(n int) *jsonObject {
	return &jsonObject{
		keys: make([]string, 0, n),
		vals: make(map[string]interface{}, n),
	}
}

func (o *jsonObject) has(k string) bool {
	_, ok := o.vals[k]
	return ok
}

func (o *jsonObject) get(k string) (interface{}, bool) {
	v, ok := o.vals[k]
	return v, ok
}

// set assigns k, keeping the position of an existing key (as JavaScript property assignment
// and JSON.parse with duplicate keys do).
func (o *jsonObject) set(k string, v interface{}) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *jsonObject) del(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// clone returns a shallow copy of o.
func (o *jsonObject) clone() *jsonObject {
	c := &jsonObject{keys: append([]string(nil), o.keys...), vals: make(map[string]interface{}, len(o.vals))}
	for k, v := range o.vals {
		c.vals[k] = v
	}
	return c
}

// fastJSONParser slices printable-ASCII unescaped strings directly out of a single
// string copy of the input file, eliminating per-token string allocations.
type fastJSONParser struct {
	src string
	pos int
}

func (p *fastJSONParser) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *fastJSONParser) parseString() (string, bool) {
	if p.pos >= len(p.src) || p.src[p.pos] != '"' {
		return "", false
	}
	p.pos++
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '"' {
			s := p.src[start:p.pos]
			p.pos++
			return s, true
		}
		if c == '\\' || c < 0x20 || c >= 0x80 {
			// Fall back to encoding/json for escapes, control chars, or non-ASCII UTF-8 validation.
			return "", false
		}
		p.pos++
	}
	return "", false
}

func (p *fastJSONParser) parseValue(depth int) (interface{}, bool) {
	if depth > 128 {
		return nil, false
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, false
	}
	switch p.src[p.pos] {
	case '"':
		return p.parseString()
	case '{':
		p.pos++
		p.skipWS()
		obj := newJSONObjectWithCap(8)
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return obj, true
		}
		for {
			p.skipWS()
			k, ok := p.parseString()
			if !ok {
				return nil, false
			}
			p.skipWS()
			if p.pos >= len(p.src) || p.src[p.pos] != ':' {
				return nil, false
			}
			p.pos++
			v, ok := p.parseValue(depth + 1)
			if !ok {
				return nil, false
			}
			obj.set(k, v)
			p.skipWS()
			if p.pos >= len(p.src) {
				return nil, false
			}
			if p.src[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.src[p.pos] == '}' {
				p.pos++
				return obj, true
			}
			return nil, false
		}
	case '[':
		p.pos++
		p.skipWS()
		arr := []interface{}{}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			return arr, true
		}
		for {
			v, ok := p.parseValue(depth + 1)
			if !ok {
				return nil, false
			}
			arr = append(arr, v)
			p.skipWS()
			if p.pos >= len(p.src) {
				return nil, false
			}
			if p.src[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.src[p.pos] == ']' {
				p.pos++
				return arr, true
			}
			return nil, false
		}
	case 't':
		if p.pos+4 <= len(p.src) && p.src[p.pos:p.pos+4] == "true" {
			p.pos += 4
			return true, true
		}
		return nil, false
	case 'f':
		if p.pos+5 <= len(p.src) && p.src[p.pos:p.pos+5] == "false" {
			p.pos += 5
			return false, true
		}
		return nil, false
	case 'n':
		if p.pos+4 <= len(p.src) && p.src[p.pos:p.pos+4] == "null" {
			p.pos += 4
			return nil, true
		}
		return nil, false
	default:
		// Strict RFC 8259 integer/number scan (fall back on anything unusual).
		start := p.pos
		if p.src[p.pos] == '-' {
			p.pos++
			if p.pos >= len(p.src) {
				return nil, false
			}
		}
		if p.src[p.pos] == '0' {
			p.pos++
		} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
			for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
				p.pos++
			}
		} else {
			return nil, false
		}
		if p.pos < len(p.src) && p.src[p.pos] == '.' {
			p.pos++
			if p.pos >= len(p.src) || p.src[p.pos] < '0' || p.src[p.pos] > '9' {
				return nil, false
			}
			for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
				p.pos++
			}
		}
		if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
			p.pos++
			if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
				p.pos++
			}
			if p.pos >= len(p.src) || p.src[p.pos] < '0' || p.src[p.pos] > '9' {
				return nil, false
			}
			for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
				p.pos++
			}
		}
		return json.Number(p.src[start:p.pos]), true
	}
}

// parseOrderedJSON parses data into ordered values (see jsonObject).
func parseOrderedJSON(data []byte) (interface{}, error) {
	fp := fastJSONParser{src: string(data)}
	if v, ok := fp.parseValue(0); ok {
		fp.skipWS()
		if fp.pos == len(fp.src) {
			return v, nil
		}
	}
	return parseOrderedJSONSlow(data)
}

func parseOrderedJSONSlow(data []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeOrderedJSON(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: unexpected data after top-level value")
	}
	return v, nil
}

func decodeOrderedJSON(dec *json.Decoder) (interface{}, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := newJSONObject()
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := kt.(string)
			if !ok {
				return nil, fmt.Errorf("invalid JSON object key %v", kt)
			}
			v, err := decodeOrderedJSON(dec)
			if err != nil {
				return nil, err
			}
			obj.set(key, v)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return obj, nil
	case '[':
		arr := []interface{}{}
		for dec.More() {
			v, err := decodeOrderedJSON(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return arr, nil
	}
	return nil, fmt.Errorf("invalid JSON delimiter %v", delim)
}

// isJSArrayIndexKey reports whether k is a canonical array index ("0".."4294967294"), which
// JavaScript objects enumerate before all other string keys, in ascending numeric order.
func isJSArrayIndexKey(k string) bool {
	n := len(k)
	if n == 0 || n > 10 || (n > 1 && k[0] == '0') {
		return false
	}
	var val uint64
	for i := 0; i < n; i++ {
		c := k[i]
		if c < '0' || c > '9' {
			return false
		}
		val = val*10 + uint64(c-'0')
	}
	return val < 4294967295
}

// jsOrderKeys returns keys in JavaScript property enumeration order: array-index keys first
// (ascending), then the remaining keys in insertion order.
func jsOrderKeys(keys []string) []string {
	hasIdx := false
	for _, k := range keys {
		if len(k) > 0 && k[0] >= '0' && k[0] <= '9' && isJSArrayIndexKey(k) {
			hasIdx = true
			break
		}
	}
	if !hasIdx {
		return keys
	}
	idx := make([]string, 0, 4)
	rest := make([]string, 0, len(keys))
	for _, k := range keys {
		if isJSArrayIndexKey(k) {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.SliceStable(idx, func(i, j int) bool {
		a, _ := strconv.ParseUint(idx[i], 10, 64)
		b, _ := strconv.ParseUint(idx[j], 10, 64)
		return a < b
	})
	return append(idx, rest...)
}

const jsonIndentSpaces = "                                                                "

func writeJSONIndent(buf *bytes.Buffer, depth int) {
	n := depth * 2
	for n > len(jsonIndentSpaces) {
		buf.WriteString(jsonIndentSpaces)
		n -= len(jsonIndentSpaces)
	}
	buf.WriteString(jsonIndentSpaces[:n])
}

// writeJSONStringify writes v as JSON.stringify(v, null, 2) would, starting at indent.
func writeJSONStringify(buf *bytes.Buffer, v interface{}, indent string) {
	if indent == "" {
		writeJSONStringifyDepth(buf, v, 0)
		return
	}
	writeJSONStringifyDepth(buf, v, len(indent)/2)
}

func writeJSONStringifyDepth(buf *bytes.Buffer, v interface{}, depth int) {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(formatJSNumber(string(t)))
	case string:
		writeJSQuotedString(buf, t)
	case []interface{}:
		if len(t) == 0 {
			buf.WriteString("[]")
			return
		}
		buf.WriteString("[\n")
		for i, item := range t {
			if i > 0 {
				buf.WriteString(",\n")
			}
			writeJSONIndent(buf, depth+1)
			writeJSONStringifyDepth(buf, item, depth+1)
		}
		buf.WriteByte('\n')
		writeJSONIndent(buf, depth)
		buf.WriteByte(']')
	case *jsonObject:
		if len(t.keys) == 0 {
			buf.WriteString("{}")
			return
		}
		buf.WriteString("{\n")
		for i, k := range jsOrderKeys(t.keys) {
			if i > 0 {
				buf.WriteString(",\n")
			}
			writeJSONIndent(buf, depth+1)
			writeJSQuotedString(buf, k)
			buf.WriteString(": ")
			writeJSONStringifyDepth(buf, t.vals[k], depth+1)
		}
		buf.WriteByte('\n')
		writeJSONIndent(buf, depth)
		buf.WriteByte('}')
	default:
		buf.WriteString("null")
	}
}

// writeJSQuotedString quotes s like JSON.stringify: only '"', '\\' and C0 controls are escaped
// (U+2028, U+2029 and HTML characters are written verbatim).
func writeJSQuotedString(buf *bytes.Buffer, s string) {
	const hexDigits = "0123456789abcdef"
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				buf.WriteString(s[start:i])
			}
			switch b {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				buf.WriteByte(hexDigits[b>>4])
				buf.WriteByte(hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				buf.WriteString(s[start:i])
			}
			buf.WriteRune(utf8.RuneError)
			i++
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		buf.WriteString(s[start:])
	}
	buf.WriteByte('"')
}

// formatJSNumber formats a JSON number literal the way JavaScript's Number::toString does after
// JSON.parse (e.g. "1.0" -> "1", "1e2" -> "100", "1e21" -> "1e+21"). Out-of-range values become
// "null", as JSON.stringify writes Infinity.
func formatJSNumber(lit string) string {
	f, err := strconv.ParseFloat(lit, 64)
	if (err != nil && !errors.Is(err, strconv.ErrRange)) || math.IsInf(f, 0) || math.IsNaN(f) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	ePos := strings.IndexByte(s, 'e')
	digits := strings.Replace(s[:ePos], ".", "", 1)
	exp, _ := strconv.Atoi(s[ePos+1:])
	k, n := len(digits), exp+1
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits
	}
	e := n - 1
	expSign := "+"
	if e < 0 {
		expSign = "-"
		e = -e
	}
	mant := digits[:1]
	if k > 1 {
		mant += "." + digits[1:]
	}
	return sign + mant + "e" + expSign + strconv.Itoa(e)
}
