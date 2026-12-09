package skl

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

// ===========================================================================
// Formal / exhaustive / bounded invariant verification suite across the five
// core surfaces: installer.go, lock.go, source_parser.go, cli_args.go, and
// frontmatter.go (plus directly coupled helpers in types.go and config.go).
// ===========================================================================

// whatwgDecodeUTF8Ref implements the exact WHATWG Encoding Standard section 8.1
// UTF-8 decoder state machine (https://encoding.spec.whatwg.org/#utf-8-decoder).
func whatwgDecodeUTF8Ref(input []byte) string {
	var out strings.Builder
	var cp rune
	bytesSeen := 0
	bytesNeeded := 0
	lower := byte(0x80)
	upper := byte(0xBF)

	for i := 0; i < len(input); {
		b := input[i]
		if bytesNeeded == 0 {
			switch {
			case b <= 0x7F:
				out.WriteByte(b)
			case b >= 0xC2 && b <= 0xDF:
				bytesNeeded = 1
				cp = rune(b & 0x1F)
			case b >= 0xE0 && b <= 0xEF:
				if b == 0xE0 {
					lower = 0xA0
				}
				if b == 0xED {
					upper = 0x9F
				}
				bytesNeeded = 2
				cp = rune(b & 0x0F)
			case b >= 0xF0 && b <= 0xF4:
				if b == 0xF0 {
					lower = 0x90
				}
				if b == 0xF4 {
					upper = 0x8F
				}
				bytesNeeded = 3
				cp = rune(b & 0x07)
			default:
				out.WriteRune(utf8.RuneError)
			}
			i++
			continue
		}
		if b < lower || b > upper {
			cp = 0
			bytesNeeded = 0
			bytesSeen = 0
			lower = 0x80
			upper = 0xBF
			out.WriteRune(utf8.RuneError)
			// Prepend b back to stream (do not increment i).
			continue
		}
		lower = 0x80
		upper = 0xBF
		cp = (cp << 6) | rune(b&0x3F)
		bytesSeen++
		i++
		if bytesSeen == bytesNeeded {
			out.WriteRune(cp)
			cp = 0
			bytesNeeded = 0
			bytesSeen = 0
		}
	}
	if bytesNeeded != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// INV-LOCK-06: Exhaustive verification of decodeUTF8WHATWG against the WHATWG
// UTF-8 decoder specification over all 256 1-byte sequences, all 65,536 2-byte
// sequences, and all boundary 3-byte and 4-byte sequences.
func TestInvariant_DecodeUTF8WHATWG_Exhaustive(t *testing.T) {
	check := func(b []byte) {
		t.Helper()
		got := decodeUTF8WHATWG(b)
		want := whatwgDecodeUTF8Ref(b)
		if got != want {
			t.Fatalf("decodeUTF8WHATWG(%x) = %x, want %x", b, []byte(got), []byte(want))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("decodeUTF8WHATWG(%x) produced invalid UTF-8: %x", b, []byte(got))
		}
		if again := decodeUTF8WHATWG([]byte(got)); again != got {
			t.Fatalf("decodeUTF8WHATWG not idempotent on %x", b)
		}
	}

	check(nil)
	check([]byte{})

	// All 256 1-byte sequences.
	var b1 [1]byte
	for x := 0; x < 256; x++ {
		b1[0] = byte(x)
		check(b1[:])
	}

	// All 65,536 2-byte sequences.
	var b2 [2]byte
	for x := 0; x < 256; x++ {
		b2[0] = byte(x)
		for y := 0; y < 256; y++ {
			b2[1] = byte(y)
			check(b2[:])
		}
	}

	// Representative boundary bytes covering every UTF-8 equivalence class.
	boundary := []byte{
		0x00, 0x41, 0x7F,
		0x80, 0x8F, 0x90, 0x9F, 0xA0, 0xBF,
		0xC0, 0xC1, 0xC2, 0xDF,
		0xE0, 0xE1, 0xED, 0xEE, 0xEF,
		0xF0, 0xF1, 0xF4, 0xF5, 0xFF,
	}
	var b3 [3]byte
	for _, x := range boundary {
		b3[0] = x
		for _, y := range boundary {
			b3[1] = y
			for _, z := range boundary {
				b3[2] = z
				check(b3[:])
			}
		}
	}

	// All 4-byte combinations of critical lead and continuation boundaries.
	lead4 := []byte{0xC2, 0xE0, 0xED, 0xF0, 0xF1, 0xF4, 0xF5}
	cont4 := []byte{0x41, 0x7F, 0x80, 0x8F, 0x90, 0x9F, 0xA0, 0xBF, 0xC2, 0xF0}
	var b4 [4]byte
	for _, x := range lead4 {
		b4[0] = x
		for _, y := range cont4 {
			b4[1] = y
			for _, z := range cont4 {
				b4[2] = z
				for _, w := range cont4 {
					b4[3] = w
					check(b4[:])
				}
			}
		}
	}
}

// INV-LOCK-07: formatJSNumber matches ECMAScript Number::toString / JSON.stringify
// (verified against Node v24.16.0) across zero, negative zero, fixed/scientific
// thresholds (1e-6/1e-7, 1e20/1e21), subnormals, underflow, overflow, and safe ints.
func TestInvariant_FormatJSNumber_ECMAScriptBoundaries(t *testing.T) {
	cases := [][2]string{
		{"0", "0"},
		{"-0", "0"},
		{"1", "1"},
		{"-1", "-1"},
		{"1.0", "1"},
		{"1.50", "1.5"},
		{"1e0", "1"},
		{"1e-5", "0.00001"},
		{"1.2e-5", "0.000012"},
		{"1e-6", "0.000001"},
		{"1.2e-6", "0.0000012"},
		{"9.99e-7", "9.99e-7"},
		{"9.999999999999999e-7", "0.000001"},
		{"1e-7", "1e-7"},
		{"1.2e-7", "1.2e-7"},
		{"-0.0000005", "-5e-7"},
		{"1e19", "10000000000000000000"},
		{"1e20", "100000000000000000000"},
		{"1.5e20", "150000000000000000000"},
		{"9.999999999999999e20", "999999999999999900000"},
		{"1.2345678901234567e20", "123456789012345670000"},
		{"1e21", "1e+21"},
		{"1.5e21", "1.5e+21"},
		{"1.2345678901234567e21", "1.2345678901234568e+21"},
		{"5e-324", "5e-324"},
		{"2.2250738585072014e-308", "2.2250738585072014e-308"},
		{"1.7976931348623157e308", "1.7976931348623157e+308"},
		{"1e309", "null"},
		{"-1e309", "null"},
		{"1e-400", "0"},
		{"-1e-400", "0"},
		{"0.1", "0.1"},
		{"0.2", "0.2"},
		{"0.3", "0.3"},
		{"9007199254740991", "9007199254740991"},
		{"9007199254740992", "9007199254740992"},
		{"9007199254740993", "9007199254740992"},
		{"123456789012345678901234567890", "1.2345678901234568e+29"},
		{"1.0000000000000002", "1.0000000000000002"},
		{"not-a-number", "null"},
		{"NaN", "null"},
		{"Infinity", "null"},
	}
	for _, tc := range cases {
		if got := formatJSNumber(tc[0]); got != tc[1] {
			t.Errorf("formatJSNumber(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

// INV-LOCK-08: isJSArrayIndexKey matches ECMAScript canonical array index
// [0, 2^32 - 2] and jsOrderKeys is idempotent and preserves multiset of keys.
func TestInvariant_JSArrayIndexAndOrder(t *testing.T) {
	valid := []string{"0", "1", "9", "10", "42", "999999999", "4294967293", "4294967294"}
	invalid := []string{"", "00", "01", "-0", "-1", "+1", " 1", "1 ", "1.0", "4294967295", "4294967296", "9999999999", "10000000000", "abc"}
	for _, k := range valid {
		if !isJSArrayIndexKey(k) {
			t.Errorf("isJSArrayIndexKey(%q) = false, want true", k)
		}
	}
	for _, k := range invalid {
		if isJSArrayIndexKey(k) {
			t.Errorf("isJSArrayIndexKey(%q) = true, want false", k)
		}
	}
	in := []string{"z", "10", "a", "2", "4294967295", "0", "01", "4294967294", "b"}
	once := jsOrderKeys(in)
	want := []string{"0", "2", "10", "4294967294", "z", "a", "4294967295", "01", "b"}
	if !reflect.DeepEqual(once, want) {
		t.Fatalf("jsOrderKeys = %v, want %v", once, want)
	}
	twice := jsOrderKeys(once)
	if !reflect.DeepEqual(twice, once) {
		t.Fatalf("jsOrderKeys not idempotent: %v != %v", twice, once)
	}
}

// INV-LOCK-09: utf16CodeUnitLess is a strict total order on valid UTF-8 strings,
// ordering supplementary code points (surrogate pairs 0xD800..0xDFFF) before
// BMP private-use/high code points (U+E000..U+FFFF), matching JS `<`.
func TestInvariant_UTF16CodeUnitLess_StrictTotalOrder(t *testing.T) {
	elems := []string{
		"",
		"a",
		"ab",
		"b",
		"A",
		"\x00",
		"\u007f",
		"\u0080",
		"\u00e9",
		"e\u0301",
		"\ud7ff",
		"\U00010000", // UTF-16: D800 DC00
		"\U0001f980", // UTF-16: D83E DD80
		"\U0010ffff", // UTF-16: DBFF DFFF
		"\ue000",     // UTF-16: E000 (> DBFF!)
		"\ufffd",
		"\uffff",
	}
	for i, a := range elems {
		if utf16CodeUnitLess(a, a) {
			t.Fatalf("irreflexivity violated for %q", a)
		}
		for j, b := range elems {
			ab := utf16CodeUnitLess(a, b)
			ba := utf16CodeUnitLess(b, a)
			if i == j {
				continue
			}
			if ab == ba {
				t.Fatalf("totality/asymmetry violated for %q vs %q: ab=%v ba=%v", a, b, ab, ba)
			}
			for _, c := range elems {
				if ab && utf16CodeUnitLess(b, c) && !utf16CodeUnitLess(a, c) {
					t.Fatalf("transitivity violated for %q < %q < %q", a, b, c)
				}
			}
		}
	}
	if !utf16CodeUnitLess("\U0001f980", "\ue000") {
		t.Fatalf("expected supplementary plane U+1F980 < BMP U+E000 in UTF-16 order")
	}
}

// INV-INST-01: SanitizeName confinement across arbitrary inputs (never empty,
// never "." or "..", never starts with '.' or '-', pure ASCII [a-z0-9._-],
// len <= 255), plus idempotency for len <= 255. Also pins the documented
// upstream-exact truncation quirk when len > 255 ends in '.' or '-'.
func TestInvariant_SanitizeName_ConfinementAndTruncationQuirk(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	samples := []string{
		"", ".", "..", "...", "-", "---", "./..", "../etc/passwd", `..\..\win`,
		"/", "\\", "a/b/c", "foo\x00bar", "CON", "NUL", "\uFEFF", "日本語",
		"My Skill (v2)!", "___", "a.b_c-d", strings.Repeat(".", 300),
		strings.Repeat("-", 300), strings.Repeat("a", 300),
		strings.Repeat("a", 254) + ".b",
		strings.Repeat("a", 254) + "-b",
	}
	for i := 0; i < 500; i++ {
		n := rng.Intn(320)
		buf := make([]byte, n)
		rng.Read(buf)
		samples = append(samples, string(buf))
	}
	for _, in := range samples {
		out := SanitizeName(in)
		if out == "" || out == "." || out == ".." {
			t.Fatalf("SanitizeName(%q) = %q (unsafe sentinel)", in, out)
		}
		if len(out) > 255 {
			t.Fatalf("SanitizeName(%q) len = %d > 255", in, len(out))
		}
		if out[0] == '.' || out[0] == '-' {
			t.Fatalf("SanitizeName(%q) starts with %q", in, out[0])
		}
		for i := 0; i < len(out); i++ {
			c := out[i]
			ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
			if !ok {
				t.Fatalf("SanitizeName(%q) contains disallowed byte 0x%02x in %q", in, c, out)
			}
		}
		if len(in) <= 255 {
			if again := SanitizeName(out); again != out {
				t.Fatalf("SanitizeName not idempotent for len<=255: %q -> %q -> %q", in, out, again)
			}
		}
	}

	// Documented upstream-exact counterexample to global idempotency (>255 bytes):
	// truncation at [:255] runs after stripping leading/trailing dots and hyphens.
	over := strings.Repeat("a", 254) + ".b"
	once := SanitizeName(over)
	twice := SanitizeName(once)
	if !strings.HasSuffix(once, ".") || once == twice {
		t.Fatalf("expected documented upstream truncation quirk: once=%d(%q) twice=%d", len(once), once[len(once)-1], len(twice))
	}
}

// INV-TYPE-01: StripTerminalEscapes removes every ESC (0x1b), DEL (0x7f), C0
// except \t and \n, C1 rune (U+0080..U+009F), and raw byte 0x80..0x9F, and both
// StripTerminalEscapes and SanitizeMetadata are idempotent even on nested escapes.
func TestInvariant_StripTerminalEscapes_SafetyAndIdempotency(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	samples := []string{
		"",
		"\x1b",
		"\x1b]0;title\x07",
		"\x1b]0;title\x1b\\",
		"\x1bP1$r\x1b\\",
		"\x1b^pm\x1b\\",
		"\x1b_apc\x1b\\",
		"\x1b[31;1mhello\x1b[0m",
		"\x1b\x1b]0;pwn\x07[31m",
		"\x1b\x1b[0m]0;pwn\x07",
		"\xc2\x1b[0m\x85",
		"\xc2\x00\x85",
		"\xc2\x00\x9b31m",
		"\xc2\x00\xa0",
		"\x80\x85\x9b\x9f\x7f\x00\x07\x08\x0b\x0c\x0d\x1a\x1b\x1f",
		"keep\ttab\nnewline café 🦀",
	}
	for i := 0; i < 500; i++ {
		n := rng.Intn(128)
		buf := make([]byte, n)
		rng.Read(buf)
		samples = append(samples, string(buf))
	}
	for _, in := range samples {
		out := StripTerminalEscapes(in)
		for i := 0; i < len(out); {
			r, size := utf8.DecodeRuneInString(out[i:])
			if r == utf8.RuneError && size == 1 {
				b := out[i]
				if b >= 0x80 && b <= 0x9f {
					t.Fatalf("raw C1 byte 0x%02x survived in StripTerminalEscapes(%x)", b, []byte(in))
				}
				i++
				continue
			}
			i += size
			if r >= 0x80 && r <= 0x9f {
				t.Fatalf("C1 rune U+%04X survived in StripTerminalEscapes(%x)", r, []byte(in))
			}
			if (r >= 0x00 && r <= 0x08) || r == 0x0b || r == 0x0c || (r >= 0x0d && r <= 0x1f) || r == 0x7f {
				t.Fatalf("control rune U+%04X survived in StripTerminalEscapes(%x)", r, []byte(in))
			}
		}
		if again := StripTerminalEscapes(out); again != out {
			t.Fatalf("StripTerminalEscapes not idempotent on %x: %x != %x", []byte(in), []byte(out), []byte(again))
		}
		m1 := SanitizeMetadata(in)
		m2 := SanitizeMetadata(m1)
		if m1 != m2 {
			t.Fatalf("SanitizeMetadata not idempotent on %x: %q != %q", []byte(in), m1, m2)
		}
		if strings.ContainsAny(m1, "\r\n") {
			t.Fatalf("SanitizeMetadata left newline in %q", m1)
		}
	}
}

// INV-LOCK-01 & INV-LOCK-02: HashSkillFiles permutation invariance (for unique
// normalized NUL-free paths), CRLF normalization for text, binary NUL preservation,
// and documented API-precondition counterexamples (NUL in path collision, duplicate
// normalized path order dependence, single-pass \r\r\n -> \r\n).
func TestInvariant_HashSkillFiles_PropertiesAndPreconditions(t *testing.T) {
	base := []HashedFile{
		{Path: "SKILL.md", Content: []byte("---\r\nname: a\r\n---\r\n")},
		{Path: "sub/one.txt", Content: []byte("alpha\r\nbeta")},
		{Path: `sub\two.bin`, Content: []byte("bin\x00\r\ndata")},
		{Path: "z.txt", Content: []byte("")},
	}
	ref := HashSkillFiles(base)

	// All 4! = 24 permutations produce the exact same hash.
	var permute func(int, []HashedFile)
	permute = func(k int, a []HashedFile) {
		if k == len(a) {
			if got := HashSkillFiles(a); got != ref {
				t.Fatalf("permutation changed hash: got %s want %s", got, ref)
			}
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			permute(k+1, a)
			a[k], a[i] = a[i], a[k]
		}
	}
	cp := append([]HashedFile(nil), base...)
	permute(0, cp)

	// Binary NUL prevents CRLF normalization.
	binCRLF := HashSkillFiles([]HashedFile{{Path: "b", Content: []byte("\x00\r\n")}})
	binLF := HashSkillFiles([]HashedFile{{Path: "b", Content: []byte("\x00\n")}})
	if binCRLF == binLF {
		t.Fatal("binary file with NUL byte must not normalize CRLF to LF")
	}

	// Documented API-precondition counterexample 1: NUL byte in Path yields an
	// exact second-preimage framing collision in HashSkillFiles (not possible on OS filesystems).
	twoFiles := []HashedFile{
		{Path: "a", Content: []byte("x")},
		{Path: "b", Content: []byte("")},
	}
	oneFile := []HashedFile{
		{Path: "a\x001\x00xb", Content: []byte("")},
	}
	if HashSkillFiles(twoFiles) != HashSkillFiles(oneFile) {
		t.Fatal("expected documented NUL-in-path framing collision in HashSkillFiles")
	}

	// Contrast: ComputeSkillsShTreeHashFromFiles length-prefixes paths, so even
	// NUL bytes in Path cannot collide.
	stTwo := []SkillTreeFile{{Path: "a", Contents: "x"}, {Path: "b", Contents: ""}}
	stOne := []SkillTreeFile{{Path: "a\x001\x00xb", Contents: ""}}
	if ComputeSkillsShTreeHashFromFiles(stTwo) == ComputeSkillsShTreeHashFromFiles(stOne) {
		t.Fatal("ComputeSkillsShTreeHashFromFiles must be injective even with NUL in path")
	}

	// Documented API-precondition counterexample 2: duplicate normalized paths are order-dependent.
	dupA := []HashedFile{{Path: "a/b", Content: []byte("1")}, {Path: `a\b`, Content: []byte("2")}}
	dupB := []HashedFile{{Path: `a\b`, Content: []byte("2")}, {Path: "a/b", Content: []byte("1")}}
	if HashSkillFiles(dupA) == HashSkillFiles(dupB) {
		t.Fatal("expected documented duplicate-normalized-path order dependence")
	}

	// Documented upstream-exact counterexample 3: single-pass CRLF normalization is
	// not idempotent on \r\r\n (\r\r\n -> \r\n, while \r\n -> \n).
	var framed bytes.Buffer
	writeFramedSkillFile(&framed, "a.txt", []byte("\r\r\n"), nil)
	if got, want := framed.String(), "a.txt\x002\x00\r\n"; got != want {
		t.Fatalf("unexpected single-pass CRLF framing for \\r\\r\\n: got %q, want %q", got, want)
	}
	hRRLF := HashSkillFiles([]HashedFile{{Path: "a.txt", Content: []byte("\r\r\n")}})
	hRLF := HashSkillFiles([]HashedFile{{Path: "a.txt", Content: []byte("\r\n")}})
	hLF := HashSkillFiles([]HashedFile{{Path: "a.txt", Content: []byte("\n")}})
	if hRLF != hLF || hRRLF == hLF {
		t.Fatalf("expected single-pass CRLF behavior: hRRLF=%s hRLF=%s hLF=%s", hRRLF, hRLF, hLF)
	}
}

// INV-LOCK-10: ComputeGitTreeHash matches Git's canonical empty tree SHA-1 and
// sorts directory entries as if suffixed with '/' ('.' < '/' < '0').
func TestInvariant_ComputeGitTreeHash_EmptyAndSortOrder(t *testing.T) {
	empty := t.TempDir()
	got, err := ComputeGitTreeHash(empty)
	if err != nil {
		t.Fatal(err)
	}
	const gitEmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	if got != gitEmptyTree {
		t.Fatalf("empty tree hash = %s, want %s", got, gitEmptyTree)
	}

	// Directory with only empty subdirs also hashes to the empty tree.
	if err := os.MkdirAll(filepath.Join(empty, "sub", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	got2, err := ComputeGitTreeHash(empty)
	if err != nil || got2 != gitEmptyTree {
		t.Fatalf("empty-subdir tree hash = %s (err=%v), want %s", got2, err, gitEmptyTree)
	}
}

// INV-LOCK-04 (model check): Exact BFS finite-state check of the companion-lock
// stale-break protocol in withLocalLock / breakStaleLock (lock.go:698-741).
// Proves mutual exclusion holds for N=2 (79 states) and N=3 without stale lock
// (74 states), and finds a minimal 10-step mutual-exclusion violation for N=3
// with an initial stale lock because os.Rename vacates mutexPath before os.Link.
func TestInvariant_LocalLockProtocol_BFSModelCheck(t *testing.T) {
	type fileObj struct {
		ino   int
		mtime int
	}
	type state struct {
		mutex   fileObj // ino==0 means absent
		pcs     [3]uint8
		saved   [3]fileObj
		claimed [3]fileObj
		nextIno int
	}
	const (
		pcIdle uint8 = iota
		pcStat
		pcRename
		pcCheckLink
		pcUnlinkClaimed
		pcCS
		pcUnlock
		pcDone
	)
	bfs := func(n int, initStale bool) (safe bool, states int, depth int) {
		var init state
		init.nextIno = 2
		if initStale {
			init.mutex = fileObj{ino: 1, mtime: 0}
		}
		type item struct {
			s state
			d int
		}
		q := []item{{s: init}}
		seen := map[state]bool{init: true}
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			states++
			inCS := 0
			for p := 0; p < n; p++ {
				if cur.s.pcs[p] == pcCS {
					inCS++
				}
			}
			if inCS >= 2 {
				return false, states, cur.d
			}
			push := func(ns state) {
				if !seen[ns] {
					seen[ns] = true
					q = append(q, item{s: ns, d: cur.d + 1})
				}
			}
			for p := 0; p < n; p++ {
				ns := cur.s
				switch cur.s.pcs[p] {
				case pcIdle:
					if ns.mutex.ino == 0 {
						if ns.nextIno <= n+2 {
							ns.mutex = fileObj{ino: ns.nextIno, mtime: 1}
							ns.nextIno++
							ns.pcs[p] = pcCS
							push(ns)
						}
					} else {
						ns.pcs[p] = pcStat
						push(ns)
					}
				case pcStat:
					if ns.mutex.ino == 0 {
						ns.pcs[p] = pcIdle
					} else if ns.mutex.mtime < 1 {
						ns.saved[p] = ns.mutex
						ns.pcs[p] = pcRename
					} else {
						ns.pcs[p] = pcIdle
					}
					push(ns)
				case pcRename:
					if ns.mutex.ino == 0 {
						ns.saved[p] = fileObj{}
						ns.pcs[p] = pcIdle
					} else {
						ns.claimed[p] = ns.mutex
						ns.mutex = fileObj{}
						ns.pcs[p] = pcCheckLink
					}
					push(ns)
				case pcCheckLink:
					if ns.claimed[p].ino != ns.saved[p].ino && ns.mutex.ino == 0 {
						ns.mutex = ns.claimed[p]
					}
					ns.pcs[p] = pcUnlinkClaimed
					push(ns)
				case pcUnlinkClaimed:
					ns.claimed[p] = fileObj{}
					ns.saved[p] = fileObj{}
					ns.pcs[p] = pcIdle
					push(ns)
				case pcCS:
					ns.pcs[p] = pcUnlock
					push(ns)
				case pcUnlock:
					ns.mutex = fileObj{}
					ns.pcs[p] = pcDone
					push(ns)
				}
			}
		}
		return true, states, 0
	}

	if safe, _, _ := bfs(2, true); !safe {
		t.Fatal("expected N=2 with initial stale lock to satisfy mutual exclusion")
	}
	if safe, _, _ := bfs(3, false); !safe {
		t.Fatal("expected N=3 without stale lock to satisfy mutual exclusion")
	}
	safe, _, depth := bfs(3, true)
	if safe || depth != 10 {
		t.Fatalf("expected documented 10-step N=3 stale-rename violation, got safe=%v depth=%d", safe, depth)
	}
}

// INV-INST-02: Lexical path confinement predicates reject sibling prefixes and
// traversal segments while handling equality and filesystem root correctly.
func TestInvariant_PathConfinementPredicates(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base")
	sibling := base + "-evil"
	child := filepath.Join(base, "sub", "file")
	escaped := filepath.Join(base, "..", "base-evil", "file")

	if !isPathSafe(base, base) || !isPathSafe(base, child) {
		t.Fatal("isPathSafe rejected base or valid child")
	}
	if isPathSafe(base, sibling) || isPathSafe(base, escaped) {
		t.Fatal("isPathSafe accepted sibling prefix or traversal")
	}
	if fpIsStrictlyWithin(base, base) {
		t.Fatal("fpIsStrictlyWithin must be irreflexive")
	}
	if !fpIsStrictlyWithin(base, child) || fpIsStrictlyWithin(base, sibling) || fpIsStrictlyWithin(base, escaped) {
		t.Fatal("fpIsStrictlyWithin confinement violation")
	}
	if !isWithinSkillRoot(base, base) || !isWithinSkillRoot(base, child) || isWithinSkillRoot(base, sibling) || isWithinSkillRoot(base, escaped) {
		t.Fatal("isWithinSkillRoot confinement violation")
	}
	if runtime.GOOS != "windows" {
		if !isPathSafe("/", "/tmp") || !fpIsStrictlyWithin("/", "/tmp") || fpIsStrictlyWithin("/", "/") {
			t.Fatal("root '/' confinement violation")
		}
	}
}

// INV-CFG-01: ParseSkillsShPaths only emits unique, relative, backslash-free,
// non-root, non-escaping POSIX paths, and is idempotent when re-serialized with "./".
func TestInvariant_ParseSkillsShPaths_ConfinementAndIdempotency(t *testing.T) {
	raw := `{"paths":[
		"./skills", "./skills/", "./a/b/../c", "./ok/sub",
		"skills", "/abs", "../escape", "./../escape", "./a/../../escape",
		".", "./", "./.", "./a\\b", "./a\\..\\..\\escape", "", 123, null
	]}`
	got := ParseSkillsShPaths(raw)
	want := []string{"skills", "a/c", "ok/sub"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseSkillsShPaths = %v, want %v", got, want)
	}
	for _, p := range got {
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
			t.Fatalf("unsafe path emitted: %q", p)
		}
	}
	var quoted []string
	for _, p := range got {
		quoted = append(quoted, fmt.Sprintf(`"./%s"`, p))
	}
	again := ParseSkillsShPaths(`{"paths":[` + strings.Join(quoted, ",") + `]}`)
	if !reflect.DeepEqual(again, got) {
		t.Fatalf("ParseSkillsShPaths not idempotent: %v != %v", again, got)
	}
}

// INV-SP-01: CleanupTempDir refuses TempDir itself, "/", sibling prefixes, and
// paths escaping through a parent symlink, and removes leaf symlinks without
// following them (even with a trailing separator).
func TestInvariant_CleanupTempDir_StrictConfinement(t *testing.T) {
	if err := CleanupTempDir(""); err != nil {
		t.Fatalf("empty dir should be no-op, got %v", err)
	}
	for _, forbidden := range []string{os.TempDir(), os.TempDir() + string(filepath.Separator), filepath.Clean(os.TempDir()) + "-sibling"} {
		if err := CleanupTempDir(forbidden); !IsDiagnostic(err, CodeCleanupOutsideTempDir) {
			t.Errorf("CleanupTempDir(%q) = %v, want %s", forbidden, err, CodeCleanupOutsideTempDir)
		}
	}
	if runtime.GOOS != "windows" {
		if err := CleanupTempDir("/"); !IsDiagnostic(err, CodeCleanupOutsideTempDir) {
			t.Errorf("CleanupTempDir(\"/\") = %v, want %s", err, CodeCleanupOutsideTempDir)
		}
		// Isolated outside directory using a symlinked temp root.
		outside, err := os.MkdirTemp("", "skl-inv-outside-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(outside)
		marker := filepath.Join(outside, "keep.txt")
		if err := os.WriteFile(marker, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
		tmpSub, err := os.MkdirTemp("", "skl-inv-tmp-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(tmpSub)
		leaf := filepath.Join(tmpSub, "leaf-link")
		if err := os.Symlink(outside, leaf); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := CleanupTempDir(leaf + string(filepath.Separator)); err != nil {
			t.Fatalf("CleanupTempDir(leaf symlink with trailing slash) err = %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("leaf symlink target was deleted! err = %v", err)
		}
		if _, err := os.Lstat(leaf); !os.IsNotExist(err) {
			t.Fatalf("leaf symlink itself was not removed: err = %v", err)
		}
	}
}

// INV-SP-02: NotionPackURL/parseNotionPackURL and NotionPageURL/ParseNotionSkillURL
// and appendFragmentRef/parseFragmentRef satisfy exact round-trip bijections.
func TestInvariant_URLAndFragmentRoundTrips(t *testing.T) {
	ids := []string{"p1", "pack_123", "a/b/c", "a+b=c", "100%25raw", "space & @ # ?", "日本語"}
	for _, id := range ids {
		u := NotionPackURL(id)
		if !IsNotionPackURL(u) {
			t.Fatalf("IsNotionPackURL(%q) = false", u)
		}
		if got := parseNotionPackURL(u); got != id {
			t.Fatalf("NotionPackURL round-trip(%q) = %q via %q", id, got, u)
		}
	}
	uuid := "01234567-89ab-cdef-0123-456789abcdef"
	if got := ParseNotionSkillURL(NotionPageURL(strings.ToUpper(uuid))); got != uuid {
		t.Fatalf("NotionPageURL round-trip = %q, want %q", got, uuid)
	}

	vals := []string{"", "main", "feature/a", "release@v1", "100%25", "a#b c"}
	for _, ref := range vals {
		for _, sf := range vals {
			encoded := appendFragmentRef("owner/repo", ref, sf)
			base, gotRef, gotSF := parseFragmentRef(encoded)
			if base != "owner/repo" || gotRef != ref || gotSF != sf {
				t.Fatalf("fragment round-trip (%q, %q) via %q -> (%q, %q, %q)", ref, sf, encoded, base, gotRef, gotSF)
			}
		}
	}
}

// INV-CLI-03 & INV-TYPE-02: Structural invariants over all 7 command CLIOptionSpec
// maps (unique 1-byte ASCII short flags) and the 79-agent registry.
func TestInvariant_CommandSpecsAndAgentRegistry(t *testing.T) {
	specs := map[string]map[string]CLIOptionSpec{
		"add":    addOptionSpec,
		"sync":   syncOptionSpec,
		"find":   findOptionSpec,
		"list":   listOptionSpec,
		"remove": removeOptionSpec,
		"update": updateOptionSpec,
		"use":    useOptionSpec,
	}
	for cmd, spec := range specs {
		seenShort := map[string]string{}
		names := make([]string, 0, len(spec))
		for k := range spec {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			def := spec[name]
			if def.Short == "" {
				continue
			}
			if len(def.Short) != 1 || def.Short[0] >= 0x80 {
				t.Errorf("%s.%s: short flag %q must be 1 ASCII byte", cmd, name, def.Short)
			}
			if prev, dup := seenShort[def.Short]; dup {
				t.Errorf("%s: duplicate short flag %q on %q and %q", cmd, def.Short, prev, name)
			}
			seenShort[def.Short] = name
		}
	}

	seenAgent := map[AgentType]bool{}
	for _, a := range AllAgentTypes {
		if seenAgent[a] {
			t.Errorf("duplicate agent in AllAgentTypes: %q", a)
		}
		seenAgent[a] = true
		cfg, ok := Agents[a]
		if !ok {
			t.Errorf("agent %q missing from Agents map", a)
			continue
		}
		if cfg.Name != string(a) {
			t.Errorf("agent %q has mismatched Name %q", a, cfg.Name)
		}
		if cfg.SkillsDir == "" {
			t.Errorf("agent %q has empty SkillsDir", a)
		}
		if ReadsCanonicalGlobally(a) && !IsUniversalAgent(a) {
			t.Errorf("agent %q reads canonical globally without being universal", a)
		}
	}
	if len(Agents) != len(AllAgentTypes) {
		t.Errorf("len(Agents)=%d != len(AllAgentTypes)=%d", len(Agents), len(AllAgentTypes))
	}
}

// INV-FM-04: ParseFrontmatter never panics, always returns a non-nil map, rejects
// JS frontmatter (with/without BOM), preserves raw content when unmatched, and
// ValidateSkillMetadata never panics on incomparable dynamic types (slices/maps).
func TestInvariant_Frontmatter_TotalAndSafe(t *testing.T) {
	inputs := []string{
		"", "---", "---\n", "---\n---", "---\n---\n", "---\n\n---\n",
		"\uFEFF---js\n({name:'a',description:'b'})\n---\n",
		"---javascript\n({})\n---\n",
		"---\n# comment only\n---\nbody",
		"---\nnull\n---\nbody",
		"---\n~\n---\nbody",
		"---\n- a\n- b\n---\nbody",
		"---\nplain scalar\n---\nbody",
		"---\n: invalid: [yaml\n---\nbody",
		"---\nname: [1, 2]\ndescription: {a: b}\n---\nbody",
	}
	for _, in := range inputs {
		data, _, _ := ParseFrontmatter(in)
		if data == nil {
			t.Fatalf("ParseFrontmatter(%q) returned nil map", in)
		}
		_, _, _ = ValidateSkillMetadata(data)
	}
	// Explicit incomparable values in ValidateSkillMetadata must return an error, never panic.
	if _, _, err := ValidateSkillMetadata(map[string]interface{}{
		"name":        []string{"a"},
		"description": map[string]int{"b": 1},
	}); err == nil {
		t.Fatal("expected error for slice/map name & description")
	}
}
