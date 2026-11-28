package inst

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parseOne(t *testing.T, line string) Entry {
	t.Helper()
	entries, bad, err := ParseIDB(strings.NewReader(line + "\n"))
	if err != nil || len(bad) != 0 || len(entries) != 1 {
		t.Fatalf("ParseIDB(%q) = %v, %v, %v", line, entries, bad, err)
	}
	return entries[0]
}

func TestFields(t *testing.T) {
	for _, typ := range "fdlbcpsX" {
		if e := parseOne(t, string(typ)+" 0755 root sys usr/bin/x src/x p.i.s"); e.Type != byte(typ) {
			t.Errorf("type %c: got %c", typ, e.Type)
		}
	}
	for in, want := range map[string]uint32{"0755": 0o755, "4755": 0o4755, "644": 0o644, "0": 0, "02755": 0o2755} {
		if e := parseOne(t, "f "+in+" root sys a s p.i.s"); e.Mode != want {
			t.Errorf("mode %s = %o, want %o", in, e.Mode, want)
		}
	}
	e := parseOne(t, "f 0644 root sys usr/share/a.z src/a off(1234) size(100) cmpsize(40) prod.img.sub")
	if e.Owner != "root" || e.Group != "sys" || e.Path != "usr/share/a.z" || e.Source != "src/a" || e.Image() != "img" {
		t.Errorf("fields: %+v", e)
	}
	if e.Offset != 1234 || e.Size != 100 || e.CmpSize != 40 || e.Stored() != 40 {
		t.Errorf("off %d size %d stored %d", e.Offset, e.Size, e.Stored())
	}
	if e := parseOne(t, "l 0777 root sys usr/bin/ls src symval(../../bin/ls.real) p.i.s"); e.Symlink != "../../bin/ls.real" {
		t.Errorf("symlink %q", e.Symlink)
	}
	if e := parseOne(t, "d 0755 root sys usr/bin src p"); e.Offset != -1 || e.Size != 0 || e.Stored() != 0 || e.Image() != "sw" {
		t.Errorf("no attributes: %+v", e)
	}
	// A zero cmpsize, however written, means stored as-is.
	for _, cmp := range []string{"0", "00"} {
		if e := parseOne(t, "f 0644 root sys a s size(9) cmpsize("+cmp+") p.i.s"); e.Stored() != 9 {
			t.Errorf("cmpsize(%s): stored %d", cmp, e.Stored())
		}
	}
}

func TestSubsystemPlacement(t *testing.T) {
	cases := []struct {
		name, tail string
		sub        string
		flags      []string
		attrs      map[string]string
	}{
		{"before attrs", "p.i.s off(1) size(2)", "p.i.s", nil, map[string]string{"off": "1", "size": "2"}},
		{"after attrs", "off(1) size(2) p.i.s", "p.i.s", nil, map[string]string{"off": "1", "size": "2"}},
		{"flag after", "off(1) p.i.s needrqs", "p.i.s", []string{"needrqs"}, map[string]string{"off": "1"}},
		{"flag before", "needrqs off(1) p.i.s", "p.i.s", []string{"needrqs"}, map[string]string{"off": "1"}},
		{"undotted fallback", "needrqs off(1)", "needrqs", nil, map[string]string{"off": "1"}},
		{"spaces in value", "config(update suggest) p.i.s", "p.i.s", nil, map[string]string{"config": "update suggest"}},
		{"empty tail", "", "", nil, map[string]string{}},
		{"mach", "mach(CPUBOARD=IP27) p.i.s", "p.i.s", nil, map[string]string{"mach": "CPUBOARD=IP27"}},
		// A dotted word inside a quoted value must not become the
		// subsystem, and a ')' inside one does not end it.
		{"quoted paren", `p.i.s exitop("if test -n $(ls); then a.b.c; fi")`, "p.i.s", nil, map[string]string{"exitop": `"if test -n $(ls); then a.b.c; fi"`}},
		{"quoted then subsystem", `postop("x) y.z.w") p.i.s`, "p.i.s", nil, map[string]string{"postop": `"x) y.z.w"`}},
		// The shell command is echo '(done)'; the ')' in the quotes does not end the attribute.
		{"single-quoted paren", `p.i.s postop(echo '(done)')`, "p.i.s", nil, map[string]string{"postop": `echo '(done)'`}},
		{"single-quoted paren before subsystem", `postop(echo '(done)') p.i.s`, "p.i.s", nil, map[string]string{"postop": `echo '(done)'`}},
		{"single-quoted subshell", `p.i.s exitop('( if test -f x; then a; fi )')`, "p.i.s", nil, map[string]string{"exitop": `'( if test -f x; then a; fi )'`}},
		{"apostrophes in two attributes", `p.i.s config(don't) other(can't)`, "p.i.s", nil, map[string]string{"config": "don't", "other": "can't"}},
		{"apostrophe then quote", `p.i.s postop(echo it's done) needrqs preop(echo 'a')`, "p.i.s", []string{"needrqs"}, map[string]string{"postop": "echo it's done", "preop": "echo 'a'"}},
		{"quote inside double quotes", `postop(tr -d "'" < x > y) p.i.s config(don't)`, "p.i.s", nil, map[string]string{"postop": `tr -d "'" < x > y`, "config": "don't"}},
		{"escaped quote", `postop(echo \' x) p.i.s config(can't)`, "p.i.s", nil, map[string]string{"postop": `echo \' x`, "config": "can't"}},
		{"unmatched quote after space", `postop(echo 'x) p.i.s config(a 'b)`, "p.i.s", nil, map[string]string{"postop": "echo 'x", "config": "a 'b"}},
		{"unbalanced paren in quotes", `postop(echo ')') p.i.s`, "p.i.s", []string{"')"}, map[string]string{"postop": "echo '"}},
		{"backslash paren", `postop(echo \) x) p.i.s`, "p.i.s", []string{"x)"}, map[string]string{"postop": `echo \`}},
		{"unbalanced paren before a later quote", `postop(echo 'x ( ) p.i.s mach('y)`, "p.i.s", nil, map[string]string{"postop": "echo 'x ( ", "mach": "'y"}},
		{"unbalanced paren in a lone quote pair", `p.i.s postop(' ( ) b(')`, "p.i.s", nil, map[string]string{"postop": "' ( ", "b": "'"}},
		{"cosmoworlds style", `p.i.s exitop('(if [ -x a ]; then b; fi ) >/dev/null 2>&1')`, "p.i.s", nil, map[string]string{"exitop": "'(if [ -x a ]; then b; fi ) >/dev/null 2>&1'"}},
		{"apostrophe", `p.i.s config(don't) needrqs`, "p.i.s", []string{"needrqs"}, map[string]string{"config": "don't"}},
		{"quoted dotted after subsystem", `p.i.s exitop("cd $(dirname a.b.c)")`, "p.i.s", nil, map[string]string{"exitop": `"cd $(dirname a.b.c)"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := parseOne(t, "f 0644 root sys d s "+c.tail)
			if e.Subsystem != c.sub {
				t.Errorf("subsystem %q, want %q", e.Subsystem, c.sub)
			}
			if !reflect.DeepEqual(e.Flags, c.flags) {
				t.Errorf("flags %v, want %v", e.Flags, c.flags)
			}
			if !reflect.DeepEqual(e.Attrs, c.attrs) {
				t.Errorf("attrs %v, want %v", e.Attrs, c.attrs)
			}
		})
	}
}

func TestSkipAndBad(t *testing.T) {
	in := strings.Join([]string{
		"# comment",
		"",
		"   ",
		"f 0644 root sys a s p.i.s",
		"f 0644 root sys a",
		"x 0644 root sys a s p.i.s",
		"f 09 root sys a s p.i.s",
		"d 0755 root sys b s p.i.s",
		`f 0644 root sys c s p.i.s exitop("unterminated`,
		`f 0644 root sys c s p.i.s exitop("x"y)`,
		"f 0644 root sys c s off(13) size(abc) cmpsize(0) p.i.s",
		"f 0644 root sys c s off(13) size(10) cmpsize(abc) p.i.s",
		"f 0644 root sys c s off(-1) size(10) p.i.s",
		"f 0644 root sys c s off(0x10) size(10) p.i.s",
		"f 0644 root sys c s off(13) size(99999999999999999999) p.i.s",
		"f 0644 root sys c s off() size(1) p.i.s",
	}, "\n")
	entries, bad, err := ParseIDB(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Path != "a" || entries[1].Path != "b" {
		t.Errorf("entries %+v", entries)
	}
	wantLines := []int{5, 6, 7, 9, 10, 11, 12, 13, 14, 15, 16}
	if len(bad) != len(wantLines) {
		t.Fatalf("bad %+v", bad)
	}
	for i, b := range bad {
		if b.Line != wantLines[i] || b.Text == "" || b.Reason == "" {
			t.Errorf("bad[%d] = %+v", i, b)
		}
	}
}

func TestNoTrailingNewlineAndCRLF(t *testing.T) {
	entries, bad, err := ParseIDB(strings.NewReader("f 0644 root sys a s p.i.s\r\nd 0755 root sys b s p.i.s"))
	if err != nil || len(bad) != 0 || len(entries) != 2 {
		t.Fatalf("%v %v %v", entries, bad, err)
	}
	if entries[0].Subsystem != "p.i.s" {
		t.Errorf("CR leaked: %q", entries[0].Subsystem)
	}
}

func TestBareCRLineEndings(t *testing.T) {
	// A file with no LF ends its lines in bare CRs; line 3 is bad.
	in := "# header\rf 0644 root sys a s p.i.s\rf 0644 bogus\rl 0777 root sys c s p.i.s symval(a)\r"
	for _, tail := range []string{"", "\n", "\r\n"} { // a final LF changes nothing
		entries, bad, err := ParseIDB(strings.NewReader(in + tail))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 || entries[0].Path != "a" || entries[1].Path != "c" {
			t.Fatalf("%q: entries = %+v", tail, entries)
		}
		if entries[0].Subsystem != "p.i.s" || entries[1].Symlink != "a" {
			t.Errorf("CR leaked into a field: %+v", entries)
		}
		if len(bad) != 1 || bad[0].Line != 3 || bad[0].Text != "f 0644 bogus" {
			t.Errorf("%q: bad = %+v", tail, bad)
		}
	}
}

// A stray CR inside the only entry of a file stays in the entry, with or
// without a final newline, as do CRs in a file whose lines do not all look like entries.
func TestStrayCRInSingleLine(t *testing.T) {
	for _, in := range []string{
		"f 0644 root sys a s p.i.s postop(echo a\rb)",
		"f 0644 root sys a s p.i.s postop(echo a\rb)\n",
		"f 0644 root sys a s p.i.s postop(echo a\rb)\r\n",
		"f 0644 root sys a s p.i.s postop(echo a\rb)\rtext\r",
	} {
		entries, bad, err := ParseIDB(strings.NewReader(in))
		if err != nil || len(entries) != 1 || len(bad) != 0 || entries[0].Attrs["postop"] != "echo a\rb" {
			t.Errorf("%q: %+v %+v %v", in, entries, bad, err)
		}
	}
}

// In a file with LFs, a CR inside a line is part of the line, and extra CRs
// before the LF do not add lines.
func TestStrayCRInLFFile(t *testing.T) {
	in := "f 0644 root sys a s p.i.s postop(echo a\rb)\r\r\nbogus\r\nd 0755 root sys c s p.i.s\nbogus2"
	entries, bad, err := ParseIDB(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Attrs["postop"] != "echo a\rb" || entries[1].Path != "c" {
		t.Fatalf("entries = %+v", entries)
	}
	if len(bad) != 2 || bad[0].Line != 2 || bad[1].Line != 4 || bad[1].Text != "bogus2" {
		t.Errorf("bad = %+v", bad)
	}
}

func TestLongLine(t *testing.T) {
	long := "f 0644 root sys " + strings.Repeat("a", 200000) + " s p.i.s"
	e := parseOne(t, long)
	if len(e.Path) != 200000 {
		t.Errorf("path length %d", len(e.Path))
	}
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestIOError(t *testing.T) {
	if _, _, err := ParseIDB(failReader{}); err == nil {
		t.Fatal("want error")
	}
}

func TestQuotedPaths(t *testing.T) {
	for _, c := range []struct{ name, line, path, src string }{
		{"spaces", `f 0644 root sys "usr/a b/c d.rst" "install/usr/a b/c d.rst" p.sw.eoe sum(1) size(66) off(13)`,
			"usr/a b/c d.rst", "install/usr/a b/c d.rst"},
		{"no spaces", `f 0644 root sys "usr/a/c.rst" "install/usr/a/c.rst" p.sw.eoe sum(1) size(66) off(13)`,
			"usr/a/c.rst", "install/usr/a/c.rst"},
		{"quoted path, plain source", `f 0644 root sys "usr/a b" src p.sw.eoe size(66) off(13)`, "usr/a b", "src"},
	} {
		e := parseOne(t, c.line)
		if e.Path != c.path || e.Source != c.src || e.Subsystem != "p.sw.eoe" || e.Size != 66 || e.Offset != 13 {
			t.Errorf("%s: %+v", c.name, e)
		}
	}
	// A CR between fields separates them, as it did before quotes were read.
	if e := parseOne(t, "f 0644 root sys a\rxs p.sw.eoe"); e.Path != "a" || e.Source != "xs" || e.Subsystem != "p.sw.eoe" {
		t.Errorf("CR between fields: %+v", e)
	}
	for _, sp := range []string{"\r", "\v", "\f"} { // the tail splits on the same space as the head
		if e := parseOne(t, "f 0644 root sys u/x u/x"+sp+"p.i.s size(1)"); e.Subsystem != "p.i.s" || e.Size != 1 {
			t.Errorf("%q before the tail: %+v", sp, e)
		}
	}
	// A quote with no partner, and an empty pair, are ordinary words.
	if e := parseOne(t, `f 0644 root sys "a b p.i.s`); e.Path != `"a` {
		t.Errorf("unclosed quote: %+v", e)
	}
	if e := parseOne(t, `f 0644 root sys "" "src" p.sw.base size(1)`); e.Path != `""` || e.Source != "src" {
		t.Errorf("empty quotes: %+v", e)
	}
}

// A damaged value is skipped whole, and what comes after it is the line's own:
// a size inside the value must not replace the line's.
func TestGarbledValueDoesNotChangeTheSize(t *testing.T) {
	e := parseOne(t, `f 0444 root sys usr/b src size(4) postop("x"  size(999) cmpsize(7) y) p.sw.base`)
	if e.Size != 4 || e.CmpSize != 7 || e.Recovered == "" || !e.SizeUnsure {
		t.Errorf("a cmpsize first seen after the damage is used but not trusted: %+v", e)
	}
	e = parseOne(t, `f 0444 root sys usr/b src size(4) cmpsize(3) postop("x"  size(999) cmpsize(7) y) p.sw.base`)
	if e.Size != 4 || e.CmpSize != 3 || e.Recovered == "" || !e.SizeUnsure {
		t.Errorf("values before the damage stand: %+v", e)
	}
	e = parseOne(t, `f 0444 root sys usr/b src postop("x"  y) size(4) p.sw.base`)
	if e.Size != 4 || !e.SizeUnsure {
		t.Errorf("a size first seen after the damage: %+v", e)
	}
	// With no closing quote the damage runs to the end of the line.
	e = parseOne(t, `f 0444 root sys usr/b src p.sw.base size(4) postop("x size(999) cmpsize(7) y)`)
	if e.Size != 4 || e.CmpSize != 0 || e.Subsystem != "p.sw.base" {
		t.Errorf("an unterminated value: %+v", e)
	}
	if _, bad, _ := ParseIDB(strings.NewReader(`f 0444 root sys usr/b src size(4) postop("x p.sw.base` + "\n")); len(bad) != 1 {
		t.Error("a subsystem inside an unterminated value was taken")
	}
}

// A garbled line is kept only with a size() and a subsystem outside the damage,
// taken as the last clean word shaped like one; clean flags such as delhist stay.
func TestSalvagedLine(t *testing.T) {
	for _, c := range []struct {
		line, sub string // no sub: a bad line
		flags     []string
	}{
		{line: `f 0444 root sys a src p.sw.base postop("x"  y)`},
		{line: `f 0444 root sys a src size(3) postop("x"  y)`},
		{line: `d 0755 root sys a src p.sw.base size(3) postop("x"  y)`},
		{`f 0444 root sys usr/b src p.sw.base size(4) postop("rm -f libx.so.1 oops 'x"')`, "p.sw.base", nil},
		{`f 0444 root sys usr/b src size(4) postop("rm -f libx.so.1 oops"  x) p.sw.base`, "p.sw.base", nil},
		{`f 0444 root sys usr/b src size(4) postop("rm -f libx.so.1 oops 'x"') p.sw.base`, "p.sw.base", nil},
		{`f 0444 root sys usr/b src delhist p.sw.base size(4) postop("x"  y) nostrip`, "p.sw.base", []string{"delhist", "nostrip"}},
	} {
		entries, bad, err := ParseIDB(strings.NewReader(c.line + "\n"))
		if c.sub == "" {
			if err != nil || len(entries) != 0 || len(bad) != 1 {
				t.Errorf("%q: %v %v %v", c.line, entries, bad, err)
			}
		} else if err != nil || len(entries) != 1 || entries[0].Subsystem != c.sub || entries[0].Recovered == "" || !reflect.DeepEqual(entries[0].Flags, c.flags) {
			t.Errorf("%q: %+v %v %v", c.line, entries, bad, err)
		}
	}
}

// A line that lost its terminator runs into the next entry. The second entry
// used to overwrite the first's attributes and was never an entry of its own.
func TestTwoEntriesOnOneLine(t *testing.T) {
	in := "f 0755 bin bin a src/a p.sw.tools sum(1) size(10) f(5) cmpsize(5) f 0755 bin bin b src/b p.sw.tools sum(2) size(20) cmpsize(7) l 0777 bin bin c src/c p.sw.tools symval(b)\n" +
		"d 0755 bin bin d src/d p.sw.tools\n"
	entries, bad, err := ParseIDB(strings.NewReader(in))
	if err != nil || len(bad) != 0 || len(entries) != 4 {
		t.Fatalf("%+v %+v %v", entries, bad, err)
	}
	for i, w := range []struct {
		path      string
		size, cmp int64
	}{{"a", 10, 5}, {"b", 20, 7}, {"c", 0, 0}, {"d", 0, 0}} {
		e := entries[i]
		if e.Path != w.path || e.Size != w.size || e.CmpSize != w.cmp || e.Subsystem != "p.sw.tools" {
			t.Errorf("entry %d = %+v", i, e)
		}
	}
	if entries[0].Recovered == "" || entries[1].Recovered == "" || entries[3].Recovered != "" {
		t.Errorf("recovered marks: %q %q %q", entries[0].Recovered, entries[1].Recovered, entries[3].Recovered)
	}
}

// Words that only look like the start of an entry do not split one.
func TestPhantomEntriesAreNotMade(t *testing.T) {
	for _, line := range []string{
		"f 0644 root sys a s p.i.s nostrip f 0644 x",
		"f 0644 root sys a s p.i.s nostrip f 0644 a b c d",
		"f 0644 root sys a s p.i.s nostrip f 0644 root sys c d",
		`f 0644 root sys a s p.i.s exitop('x') f 0755 usr/lib/x y z w`,
	} {
		e := parseOne(t, line)
		if e.Recovered != "" || e.Path != "a" {
			t.Errorf("%q: %+v", line, e)
		}
	}
}

// One line holding thousands of entries is parsed in time proportional to its
// length, and stops at maxLineEntries with a bad line of one entry's text.
func TestLongMergedLineIsParsedInLinearTime(t *testing.T) {
	line := strings.Repeat("f 0644 root sys a b size(1) p.sw.x ", 8000)
	start := time.Now()
	entries, bad, err := ParseIDB(strings.NewReader(line + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("parsing %d bytes took %v", len(line), d)
	}
	if len(entries) != maxLineEntries || len(bad) != 1 || !strings.Contains(bad[0].Reason, "more than") || strings.Count(bad[0].Text, "f 0644") != 1 {
		t.Errorf("%d entries, bad %d", len(entries), len(bad))
	}
	// Each head of a very long line costs a fixed amount.
	big := "f 0644 root sys a b size(1) p.sw.x " + strings.Repeat("x ", 200000)
	start = time.Now()
	for i := 0; i < 2000; i++ {
		splitHead(big)
		entryStart(big)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("2000 heads of a long line took %v", d)
	}
}

// A valid value longer than any scan window is one attribute, as on a clean
// parse before this branch: the size(999) inside it is not an attribute.
func TestLongValidValueIsOneAttribute(t *testing.T) {
	big := strings.Repeat("echo ok; ", 8000)
	for _, c := range []struct{ key, value string }{
		{"exitop", "'" + big + " size(999)'"},
		{"postop", `"` + big + ` size(999)"`},
	} {
		e := parseOne(t, "f 0444 root sys usr/b src p.sw.base size(4) "+c.key+"("+c.value+") nostrip cmpsize(3)")
		want := Entry{Type: 'f', Mode: 0o444, Owner: "root", Group: "sys", Path: "usr/b", Source: "src", Subsystem: "p.sw.base",
			Offset: -1, Size: 4, CmpSize: 3, Flags: []string{"nostrip"},
			Attrs: map[string]string{"size": "4", "cmpsize": "3", c.key: c.value}}
		if !reflect.DeepEqual(e, want) {
			t.Errorf("%s: size %d cmpsize %d flags %q subsystem %q recovered %q attrs %d", c.key, e.Size, e.CmpSize, e.Flags, e.Subsystem, e.Recovered, len(e.Attrs))
		}
	}
}

// A line both garbled and merged says both, and a bad line holds only its own
// text, so the entries after it are not repeated in it.
func TestMergedLineAfterDamage(t *testing.T) {
	entries, bad, _ := ParseIDB(strings.NewReader(`f 0644 root sys a src p.sw.base size(3) postop("x"  y) f 0644 root sys b src p.sw.base size(4)` + "\n"))
	if len(entries) != 2 || !strings.Contains(entries[0].Recovered, "postop(") || !strings.HasSuffix(entries[0].Recovered, "; two entries on one line") {
		t.Errorf("garbled and merged: %+v %+v", entries, bad)
	}
	entries, bad, _ = ParseIDB(strings.NewReader(`d 0755 root sys dd src p.sw.base postop("x"  y) f 0644 root sys b src p.sw.base size(4)` + "\n"))
	if len(entries) != 1 || entries[0].Path != "b" || len(bad) != 1 || strings.Contains(bad[0].Text, "f 0644") {
		t.Errorf("a damaged d line before an entry: %+v %+v", entries, bad)
	}
	entries, bad, _ = ParseIDB(strings.NewReader(`f 0644 root sys a src p.sw.base size(3) postop("x f 0644 root sys b src p.sw.base size(4)` + "\n"))
	if len(entries) != 2 || entries[1].Path != "b" || len(bad) != 0 {
		t.Errorf("an unterminated value before an entry: %+v %+v", entries, bad)
	}
}

// The work on unreadable values is capped, so a hostile line is a bad line,
// quickly, and the entry after it is still found.
func TestEntriesAfterAScanThatGaveUp(t *testing.T) {
	line := "f 0644 root sys a b p.sw.base size(1) " + strings.Repeat(`a(" b( `, 1<<20/7) + " f 0644 root sys z src p.sw.last"
	start := time.Now()
	entries, bad, _ := ParseIDB(strings.NewReader(line + "\n"))
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
	if len(entries) != 1 || entries[0].Path != "z" || len(bad) != 1 || len(bad[0].Text) > len(line)-20 {
		t.Errorf("%d entries, %d bad", len(entries), len(bad))
	}
}

// An entry with a bad type or mode does not hide the entries after it on the
// same line, and \v and \f separate the words of an entry head as elsewhere.
func TestEntriesAfterABadHead(t *testing.T) {
	for _, line := range []string{
		"f 0999 root sys a src p.sw.base size(1) f 0644 root sys b src p.sw.base size(2)",
		"Z 0644 root sys a src p.sw.base size(1) f 0644 root sys b src p.sw.base size(2)",
		"f 0644 root sys a src p.sw.base size(1) f\v0644\froot sys b src p.sw.base size(2)",
	} {
		entries, bad, _ := ParseIDB(strings.NewReader(line + "\n"))
		if len(entries) < 1 || entries[len(entries)-1].Path != "b" || len(entries)+len(bad) != 2 {
			t.Errorf("%q: %d entries, %d bad", line, len(entries), len(bad))
		}
		for _, b := range bad {
			if strings.Contains(b.Text, "path b") || strings.Contains(b.Text, " b src") {
				t.Errorf("%q: bad line holds the next entry: %q", line, b.Text)
			}
		}
	}
}
