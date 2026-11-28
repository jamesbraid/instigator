package inst

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jamesbraid/instigator/internal/insttest"
	"github.com/jamesbraid/instigator/unixcompress"
	"github.com/jamesbraid/instigator/unixpack"
)

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func open(t *testing.T, fsys fs.FS) *Dist {
	t.Helper()
	d, err := OpenDist(fsys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func fixture() fstest.MapFS {
	m := insttest.Dist(map[string][]insttest.Entry{
		"eoe": {
			{Path: "usr/a", Sub: "eoe.sw.base", Data: "AAA"},
			{Path: "usr/b", Sub: "eoe.sw.base", Data: "BBBB"},
			{Path: "usr/man/a.1", Sub: "eoe.man.manpages", Data: "man!"},
			{Path: "usr/doc", Sub: "eoe.sw.base", Data: string(insttest.CompressedAB), Compress: true},
			{Path: "usr/def", Sub: "eoe.sw", Data: "zz"}, // no image named: sw
			{Line: "garbage line"},
		},
		"app": {{Path: "opt/x", Sub: "app.sw.base", Data: "xx"}},
	})
	m["orphan.idb"] = &fstest.MapFile{Data: []byte("f 0644 root sys a src orphan.sw.x off(13) size(1)\n")}
	m["eoe.x.idb"] = &fstest.MapFile{Data: []byte("f 0644 root sys a src eoe.x.sw.x off(13) size(1)\n")}
	m["README"] = &fstest.MapFile{Data: []byte("hi")}
	return m
}

func TestOpenDist(t *testing.T) {
	d := open(t, fixture())
	ps := d.Products
	// orphan has no archive, and eoe's images are not eoe.x's, so neither
	// is a product.
	if len(ps) != 2 || ps[0].Name != "app" || ps[1].Name != "eoe" {
		t.Fatalf("products = %+v", ps)
	}
	eoe := ps[1]
	if len(eoe.Bad) != 1 || eoe.Bad[0].Text != "garbage line" {
		t.Errorf("bad = %+v", eoe.Bad)
	}
	// Reads cross images, and the archive's own compression comes off.
	for i, want := range []string{"AAA", "BBBB", "man!", "ab", "zz"} {
		r, err := d.Open("eoe", eoe.Entries[i])
		if err != nil {
			t.Fatalf("%s: %v", eoe.Entries[i].Path, err)
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s = %q, want %q", eoe.Entries[i].Path, got, want)
		}
		r.Close()
	}
	if d := open(t, fstest.MapFS{"x.idb": {}, "y": {}}); len(d.Products) != 0 {
		t.Errorf("products without archives = %+v", d.Products)
	}
}

// A missing archive fails its own entries, every time, and no others.
func TestMissingArchive(t *testing.T) {
	fsys := fixture()
	delete(fsys, "eoe.man")
	d := open(t, fsys)
	eoe := d.Products[1]
	for range 2 {
		if _, err := d.Open("eoe", eoe.Entries[2]); err == nil || !strings.Contains(err.Error(), "eoe.man") {
			t.Errorf("missing archive: err = %v", err)
		}
	}
	if _, err := d.Open("eoe", eoe.Entries[0]); err != nil {
		t.Errorf("entry in a present archive: %v", err)
	}
}

// noReaderAt hides ReadAt, which Open needs to read records by section.
type noReaderAt struct{ fs.FS }

type plainFile struct{ fs.File }

func (n noReaderAt) Open(name string) (fs.File, error) {
	f, err := n.FS.Open(name)
	return plainFile{f}, err
}

func (n noReaderAt) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(n.FS, name) }

func TestOpenWithoutReaderAt(t *testing.T) {
	d := open(t, noReaderAt{fixture()})
	if _, err := d.Open("eoe", d.Products[1].Entries[1]); err == nil || !strings.Contains(err.Error(), "ReaderAt") {
		t.Errorf("err = %v, want one naming ReaderAt", err)
	}
}

// Some products list no off(); their records are found by walking each image in
// .idb order. off() is advisory: a wrong one is fixed by the record's name.
func TestOffsetsWithoutOff(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/bb", ""}, [2]string{"usr/c", "CC"},
		[2]string{"x", "1"}, [2]string{"y", "22"}, [2]string{"z", "333"})
	man, mo := insttest.Archive([2]string{"usr/man/a.1", "man!"}, [2]string{"usr/man/b.1", "page"})
	noOff := func(path, sub string, size int) string {
		return fmt.Sprintf("f 0644 root sys %s src %s size(%d) f(123456789)\n", path, sub, size)
	}
	idb := "d 0755 root sys usr src p.sw.base\n" +
		noOff("usr/a", "p.sw.base", 3) +
		noOff("usr/man/a.1", "p.man.pages", 4) +
		"l 0777 root sys usr/l src p.sw.base symval(a)\n" +
		noOff("usr/bb", "p.sw.base", 0) +
		noOff("usr/man/b.1", "p.man.pages", 4) +
		noOff("usr/c", "p.sw.base", 2) +
		noOff("x", "p.sw.base", 5) + // wrong size: the walk misses y
		noOff("y", "p.sw.base", 2) +
		fmt.Sprintf("f 0644 root sys z src p.sw.base off(%d) size(3)\n", so[5]) +
		noOff("extra", "p.sw.base", 0)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}, "p.man": {Data: man}})
	p := d.Products[0]
	cases := []struct {
		off  int64
		want string // "" for no record or an error; "-" not opened
	}{
		{-1, ""}, {so[0], "AAA"}, {mo[0], "man!"}, {-1, ""}, {so[1], ""}, {mo[1], "page"}, {so[2], "CC"},
		{so[3], "-"}, {so[3] + 2 + 1 + 5, "22"}, {so[5], "333"},
		{int64(len(sw)), ""}, // the walk resumes after z, at the end
	}
	for i, c := range cases {
		e := p.Entries[i]
		if got := e.Offset; got != c.off {
			t.Errorf("%s: offset %d, want %d", e.Path, got, c.off)
		}
		if e.Type != 'f' || e.Path == "usr/bb" || c.want == "-" {
			continue
		}
		r, err := d.Open("p", e)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: opened a record that is not its own", e.Path)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", e.Path, err)
		}
		if got := readAll(t, r); got != c.want {
			t.Errorf("%s = %q, want %q", e.Path, got, c.want)
		}
	}
}

func TestUnwrap(t *testing.T) {
	packed, z := insttest.Packed('A'), insttest.CompressedAB
	cases := []struct {
		name, wantName, wantData string
		in                       []byte
	}{
		{"man.z", "man", "AAAA", packed},
		{"notes.Z", "notes", "ab", z},
		// Without matching magic the data passes through as installed.
		{"plain.z", "plain.z", "not packed", []byte("not packed")},
		{"plain.Z", "plain.Z", "not compressed", []byte("not compressed")},
		{"wrong.Z", "wrong.Z", string(packed), packed},
		{"wrong.z", "wrong.z", string(z), z},
		{"file", "file", string(packed), packed},
		{"short.z", "short.z", "\x1f", []byte{0x1f}},
		{"empty.Z", "empty.Z", "", nil},
	}
	for _, c := range cases {
		name, out, err := Unwrap(c.name, bytes.NewReader(c.in))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := readAll(t, out); name != c.wantName || got != c.wantData {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, name, got, c.wantName, c.wantData)
		}
	}
	if _, _, err := Unwrap("x.z", bytes.NewReader([]byte{0x1f, 0x1e, 0})); !errors.Is(err, unixpack.ErrCorrupt) {
		t.Errorf("corrupt pack: err = %v", err)
	}
	if _, _, err := Unwrap("x.Z", bytes.NewReader([]byte{0x1f, 0x9d})); !errors.Is(err, unixcompress.ErrCorrupt) {
		t.Errorf("corrupt compress: err = %v", err)
	}
}

// bounded fails any read of the archive p.sw outside its signature and
// [lo, hi), to show a record is read by section and the archive never whole.
type bounded struct {
	fstest.MapFS
	lo, hi int64
}

type boundedFile struct {
	fs.File
	b *bounded
}

func (b *bounded) Open(name string) (fs.File, error) {
	f, err := b.MapFS.Open(name)
	if err != nil || name != "p.sw" {
		return f, err
	}
	return boundedFile{f, b}, nil
}

func (f boundedFile) ReadAt(p []byte, off int64) (int, error) {
	if end := off + int64(len(p)); end > 13 && (off < f.b.lo || end > f.b.hi) {
		return 0, fmt.Errorf("read of %d bytes at %d outside [%d,%d)", len(p), off, f.b.lo, f.b.hi)
	}
	return f.File.(io.ReaderAt).ReadAt(p, off)
}

func TestRecordBounds(t *testing.T) {
	data, offs := insttest.Archive([2]string{"usr/pad", strings.Repeat("x", 5000)},
		[2]string{"usr/share/a", "hello"}, [2]string{"usr/pad2", strings.Repeat("y", 5000)})
	end, off := int64(len(data)), offs[1]
	cases := []struct {
		name, path string
		off        int64
		attrs      string
		want       string // stored bytes; "" for an error
	}{
		{"stored", "usr/share/a", off, "size(5)", "hello"},
		{"name mismatch", "usr/share/b", off, "size(5)", ""},
		{"inside signature", "usr/share/a", 3, "size(5)", ""},
		{"offset at end", "usr/share/a", end, "size(5)", ""},
		{"offset past end", "usr/pad2", end + 100, "size(5)", ""},
		{"size past end", "usr/pad2", offs[2], "size(5001)", ""},
		{"size to end", "usr/pad2", offs[2], "size(5000)", strings.Repeat("y", 5000)},
		// Values near the int64 limit must not wrap past the checks.
		{"huge size", "usr/share/a", off, fmt.Sprintf("size(%d)", int64(math.MaxInt64)), ""},
		{"huge cmpsize", "usr/share/a", off, fmt.Sprintf("size(5) cmpsize(%d)", int64(math.MaxInt64-10)), ""},
		{"huge offset", "usr/share/a", math.MaxInt64, "size(5)", ""},
		{"huge offset minus one", "usr/share/a", math.MaxInt64 - 1, "size(5)", ""},
	}
	for _, c := range cases {
		idb := fmt.Sprintf("f 0644 root sys %s src p.sw.base off(%d) %s\n", c.path, c.off, c.attrs)
		b := &bounded{MapFS: fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: data}}, lo: 0, hi: end}
		if c.want != "" {
			b.lo, b.hi = c.off, c.off+2+int64(len(c.path))+int64(len(c.want))
		}
		d := open(t, b)
		r, err := d.Open("p", d.Products[0].Entries[0])
		if c.want == "" {
			if err == nil || !strings.Contains(err.Error(), c.path) {
				t.Errorf("%s: err = %v, want one naming %s", c.name, err, c.path)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := readAll(t, r); got != c.want {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
}

func TestBadArchive(t *testing.T) {
	idb := []byte("f 0644 root sys a src p.sw.base off(13) size(1)\n")
	for _, s := range []string{"", "im001", "xx001V630P00\x00rest", "im001V630P00Xrest", insttest.Signature + "\xff\xffa"} {
		d := open(t, fstest.MapFS{"p.idb": {Data: idb}, "p.sw": {Data: []byte(s)}})
		if _, err := d.Open("p", d.Products[0].Entries[0]); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
}

// A record is named by the install path without the quotes the manifest
// writes a path with spaces in.
func TestQuotedPathOpens(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a b", "AAA"}, [2]string{"usr/c", "CC"}, [2]string{"usr/f", "F"})
	idb := fmt.Sprintf("f 0644 root sys \"usr/a b\" \"install/usr/a b\" p.sw.base size(3) off(%d)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys \"usr/c\" \"install/usr/c\" p.sw.base size(2) off(%d)\n", so[1]) +
		"f 0644 root sys usr/f src p.sw.base size(1)\n"
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	for i, want := range []string{"AAA", "CC", "F"} {
		e := d.Products[0].Entries[i]
		r, err := d.Open("p", e)
		if err != nil {
			t.Fatalf("%s: %v", e.Path, err)
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s = %q, want %q", e.Path, got, want)
		}
	}
}

// A line whose postop() is garbled still says how long its record is; dropping
// it would put every later record of a walked image one early.
func TestGarbledAttributeKeepsTheWalk(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBB"}, [2]string{"usr/c", "CC"}, [2]string{"usr/d", "D"})
	idb := "f 0444 root sys usr/a src p.sw.base size(3) f(1)\n" +
		`f 0444 root sys usr/b src p.sw.unix sum(4242) size(4) postop("echo ran $r/b ok"  junk $r/b || 'x"') nostrip mach(CPUBOARD=IP25) f(2) cmpsize(4)` + "\n" +
		"f 0444 root sys usr/c src p.sw.base size(2) f(3)\n" +
		"f 0444 root sys usr/d src p.sw.base size(1) f(4)\n"
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	p := d.Products[0]
	if len(p.Entries) != 4 {
		t.Fatalf("%d entries kept, want 4 (bad lines: %+v)", len(p.Entries), p.Bad)
	}
	if b := p.Entries[1]; b.Path != "usr/b" || b.Subsystem != "p.sw.unix" || b.Size != 4 || b.CmpSize != 4 || b.Mach != "CPUBOARD=IP25" || b.Recovered == "" {
		t.Errorf("garbled entry = %+v", b)
	}
	if p.Entries[0].Recovered != "" || p.Entries[2].Recovered != "" {
		t.Error("a well-formed line is marked recovered")
	}
	for i, want := range map[int]string{0: "AAA", 2: "CC", 3: "D"} {
		e := p.Entries[i]
		if e.Offset != so[i] {
			t.Errorf("%s: offset %d, want %d", e.Path, e.Offset, so[i])
		}
		r, err := d.Open("p", e)
		if err != nil {
			t.Fatalf("%s: %v", e.Path, err)
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s = %q, want %q", e.Path, got, want)
		}
	}
}

// A size read after the damage may be another attribute's. Bytes it covers
// that run into the next record, or stop where none begins, are refused.
func TestUnsureSizeIsCheckedAgainstTheNextRecord(t *testing.T) {
	sw, so := insttest.Archive([2]string{"a", "AAA"}, [2]string{"b", "BB"})
	line := func(size int) string {
		return fmt.Sprintf("f 0444 root sys a src postop(\"x\"  y) size(%d) p.sw.base off(%d)\nf 0444 root sys b src p.sw.base size(2) off(%d)\n", size, so[0], so[1])
	}
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(line(8))}, "p.sw": {Data: sw}})
	e := d.Products[0].Entries[0]
	if !e.SizeUnsure {
		t.Fatalf("%+v", e)
	}
	if r, err := d.Open("p", e); err == nil {
		t.Errorf("a size of 8 for a 3-byte record returned %q", readAll(t, r))
	}
	d = open(t, fstest.MapFS{"p.idb": {Data: []byte(line(3))}, "p.sw": {Data: sw}})
	if r, err := d.Open("p", d.Products[0].Entries[0]); err != nil || readAll(t, r) != "AAA" {
		t.Errorf("a right size: %v", err)
	}
}

// A truncated garbled line can lose its cmpsize(), leaving a size() that stops
// inside compressed data: the next-record check must still refuse it.
func TestTruncatedGarbledLineDoesNotReturnCompressedBytes(t *testing.T) {
	sw, _ := insttest.Archive([2]string{"usr/a", string(insttest.CompressedAB)})
	idb := `f 0644 root sys usr/a src p.sw.base size(2) postop("touch $r/a ||` + "\n"
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	e := d.Products[0].Entries[0]
	if e.Recovered == "" || !e.SizeUnsure || e.Stored() != 2 {
		t.Fatalf("entry = %+v", e)
	}
	if r, err := d.Open("p", e); err == nil {
		t.Errorf("Open returned %q for a size that ends inside the record", readAll(t, r))
	}
}

// Without off() the next offset follows from this size, so only the next
// entry's record header can show the size is wrong.
func TestUnsureSizeWithoutOffEndsAtTheNextEntry(t *testing.T) {
	sw, _ := insttest.Archive([2]string{"usr/a", "AAAA"}, [2]string{"usr/b", "BB"}, [2]string{"usr/c", "CC"})
	line := func(size int) string {
		return fmt.Sprintf("f 0644 root sys usr/a src p.sw.base postop(\"x\"  y) size(%d)\n", size) +
			"f 0644 root sys usr/b src p.sw.base size(2)\nf 0644 root sys usr/c src p.sw.base size(2)\n"
	}
	for _, c := range []struct {
		name string
		size int
		ok   bool
	}{
		{"right", 4, true},
		{"stops inside the data", 2, false},
		{"ends at another record", 4 + 2 + 5 + 2, false}, // covers b, and ends where c starts
	} {
		d := open(t, fstest.MapFS{"p.idb": {Data: []byte(line(c.size))}, "p.sw": {Data: sw}})
		r, err := d.Open("p", d.Products[0].Entries[0])
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		} else if err == nil && readAll(t, r) != "AAAA" {
			t.Errorf("%s: wrong bytes", c.name)
		}
	}
}

// Two entries on one line are both kept, so the walk of an image that has no
// off() fields stays in step.
func TestMergedLinesKeepTheWalk(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBB"}, [2]string{"usr/c", "CC"})
	idb := "f 0644 root sys usr/a src p.sw.base size(3) f 0644 root sys usr/b src p.sw.base size(4)\n" +
		"f 0644 root sys usr/c src p.sw.base size(2)\n"
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	es := d.Products[0].Entries
	if len(es) != 3 {
		t.Fatalf("%d entries, bad %+v", len(es), d.Products[0].Bad)
	}
	for i, want := range []string{"AAA", "BBBB", "CC"} {
		if es[i].Offset != so[i] {
			t.Errorf("%s: offset %d, want %d", es[i].Path, es[i].Offset, so[i])
		}
		r, err := d.Open("p", es[i])
		if err != nil {
			t.Fatalf("%s: %v", es[i].Path, err)
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s = %q, want %q", es[i].Path, got, want)
		}
	}
}

// Some images hold a few bytes more (or fewer) than their manifests say at
// one record, and every offset after it is wrong by the same amount.
func TestRecordsMovedByAnImageThatDisagreesWithItsManifest(t *testing.T) {
	files := [][2]string{{"usr/a", "AAA"}, {"usr/b", "BBBB"}, {"usr/c", "CC"}, {"usr/d", "D"}}
	_, so := insttest.Archive(files...)
	idb := ""
	for i, f := range files {
		idb += fmt.Sprintf("f 0644 root sys %s src p.sw.base off(%d) size(%d)\n", f[0], so[i], len(f[1]))
	}
	for _, c := range []struct {
		name  string
		bData string // what the image holds for usr/b; the manifest says "BBBB"
		moved int64
	}{
		{"longer", "BBBBxxxxx", 5},
		{"shorter", "BBB", -1},
		{"far", "BBBB" + strings.Repeat("x", 100000), 100000},
	} {
		sw, _ := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", c.bData}, [2]string{"usr/c", "CC"}, [2]string{"usr/d", "D"})
		d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
		es := d.Products[0].Entries
		for _, i := range []int{0, 2, 3, 1} { // out of order: the shift found at c is undone for a and b
			r, moved, err := d.OpenAt("p", es[i])
			if err != nil {
				t.Fatalf("%s: %s: %v", c.name, es[i].Path, err)
			}
			want := files[i][1]
			if got := readAll(t, r); got != want && !(c.name == "shorter" && i == 1) { // the manifest's length runs into the next header
				t.Errorf("%s: %s = %q, want %q", c.name, es[i].Path, got, want)
			}
			if wantMoved := map[int]int64{0: 0, 1: 0, 2: c.moved, 3: c.moved}[i]; moved != wantMoved {
				t.Errorf("%s: %s moved %d, want %d", c.name, es[i].Path, moved, wantMoved)
			}
		}
	}
	// A record that is nowhere near is an error, and the shift stays as it was.
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", strings.Repeat("x", 300000)}, [2]string{"usr/c", "CC"})
	idb = fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(3)\nf 0644 root sys usr/c src p.sw.base off(%d) size(2)\n", so[0], so[1]+2+5+4)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	if _, _, err := d.OpenAt("p", d.Products[0].Entries[1]); err == nil || !strings.Contains(err.Error(), "is named") {
		t.Errorf("a record out of reach: %v", err)
	}
	if _, moved, err := d.OpenAt("p", d.Products[0].Entries[0]); err != nil || moved != 0 {
		t.Errorf("after it: %v %d", err, moved)
	}
}

// A path listed twice (once per machine) must not bring back the first record
// for the second, and a short name inside another record's data is not a record.
func TestFindByNameRefusesWhatItCannotTell(t *testing.T) {
	// Two records named usr/a, both 12 bytes, the second's offset wrong.
	sw, so := insttest.Archive([2]string{"usr/a", "FIRST-RECORD"}, [2]string{"usr/a", "SECOND-RECOR"})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(12) mach(A=1)\nf 0644 root sys usr/a src p.sw.base off(%d) size(12) mach(B=1)\n", so[0], so[1]+3)
	fsys := fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}
	d := open(t, fsys)
	if r, moved, err := d.OpenAt("p", d.Products[0].Entries[1]); err == nil {
		t.Errorf("two records fit the second: got %q moved %d", readAll(t, r), moved)
	}
	d = open(t, fsys)
	if _, _, err := d.OpenAt("p", d.Products[0].Entries[0]); err != nil {
		t.Fatal(err)
	}
	r, moved, err := d.OpenAt("p", d.Products[0].Entries[1])
	if err != nil || moved != -3 || readAll(t, r) != "SECOND-RECOR" {
		t.Errorf("after the first: %v moved %d", err, moved)
	}

	// The name "a" is inside q's data, which also makes a plausible-looking
	// header; the record that is a's is told by what follows it.
	sw, so = insttest.Archive([2]string{"usr/q", "xx\x00\x01a" + "yyyyyyyy"}, [2]string{"a", "AAA"}, [2]string{"usr/z", "Z"})
	idb = fmt.Sprintf("f 0644 root sys a src p.sw.base off(%d) size(3)\n", so[1]-2)
	d = open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	r, moved, err = d.OpenAt("p", d.Products[0].Entries[0])
	if err != nil || moved != 2 || readAll(t, r) != "AAA" {
		t.Errorf("short name: %v moved %d", err, moved)
	}
	// Only the false match in the data: an error.
	sw, so = insttest.Archive([2]string{"usr/q", "xx\x00\x01a" + "yyyyyyyy"}, [2]string{"usr/z", "Z"})
	idb = fmt.Sprintf("f 0644 root sys a src p.sw.base off(%d) size(3)\n", so[0]+1)
	d = open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	if _, _, err := d.OpenAt("p", d.Products[0].Entries[0]); err == nil {
		t.Error("a name inside another record's data was taken for a record")
	}
}

// An empty path matches runs of zeros, and is never searched for.
func TestFindByNameNeverSearchesForAnEmptyPath(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"})
	sw = append(sw, make([]byte, 100)...)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte("f 0644 root sys usr/a src p.sw.base size(3)\n")}, "p.sw": {Data: sw}})
	e := Entry{Type: 'f', Path: "", Offset: so[0] + 1, Size: 0}
	if _, _, err := d.OpenAt("p", e); err == nil {
		t.Error("an empty path was found")
	}
}

// The record found by name for one entry may be another entry's own: claimed
// by its offset, by its offset plus the shift, or by an entry later records move.
func TestFindByNameRefusesARecordAnotherEntryClaims(t *testing.T) {
	line := func(path string, off int64, size int, mach string) string {
		return fmt.Sprintf("f 0644 root sys %s src p.sw.base off(%d) size(%d) mach(%s)\n", path, off, size, mach)
	}
	for _, c := range []struct {
		name  string
		files [][2]string
		idb   func(so []int64) string
		then  string // what the entry after the refused one reads, if any
	}{
		{"by its offset", [][2]string{{"usr/x", "XXXXXXXX"}, {"usr/a", "BBBBBBBB"}}, func(so []int64) string {
			return line("usr/x", so[0], 8, "X=1") + line("usr/a", so[0]+7, 8, "A=1") + line("usr/a", so[1], 8, "B=1")
		}, "BBBBBBBB"},
		// The manifest says x is 4 bytes; the image holds 8, so later records are 4 later.
		{"after the shift", [][2]string{{"usr/x", "XXXXXXXX"}, {"usr/z", "ZZ"}, {"usr/a", "BBBBBBBB"}}, func(so []int64) string {
			return line("usr/x", so[0], 4, "X=1") + line("usr/z", so[1]-4, 2, "X=1") + line("usr/a", so[2]+3, 8, "A=1") + line("usr/a", so[2]-4, 8, "B=1")
		}, ""},
		// Two earlier records move offsets by 4, then 7: B's offset shifted by 4 misses.
		{"pending", [][2]string{{"usr/x", "XXXXXXXX"}, {"usr/y", "YY"}, {"usr/w", "WWWWWWWW"}, {"usr/a", "AAAAAAAA"}}, func(so []int64) string {
			return line("usr/x", so[0], 4, "X=1") + line("usr/y", so[1]-4, 2, "X=1") + line("usr/w", so[2]-4, 5, "X=1") +
				line("usr/a", so[3]-30, 8, "A=1") + line("usr/a", so[3]-7, 8, "B=1")
		}, ""},
	} {
		sw, so := insttest.Archive(c.files...)
		d := open(t, fstest.MapFS{"p.idb": {Data: []byte(c.idb(so))}, "p.sw": {Data: sw}})
		es := d.Products[0].Entries
		a := len(c.files) - 1 // entry A, the first for the last path
		for _, e := range es[:a] {
			if _, _, err := d.OpenAt("p", e); err != nil {
				t.Fatalf("%s: %s: %v", c.name, e.Path, err)
			}
		}
		if r, moved, err := d.OpenAt("p", es[a]); err == nil {
			t.Errorf("%s: entry A took %q (moved %d), the record entry B owns", c.name, readAll(t, r), moved)
		}
		if c.then != "" {
			if r, moved, err := d.OpenAt("p", es[a+1]); err != nil || moved != 0 || readAll(t, r) != c.then {
				t.Errorf("%s: entry B: %v moved %d", c.name, err, moved)
			}
		}
	}
}

// countingFS counts the bytes read from archives by section.
type countingFS struct {
	fstest.MapFS
	n *int64
}

type countingFile struct {
	fs.File
	n *int64
}

func (c countingFS) Open(name string) (fs.File, error) {
	f, err := c.MapFS.Open(name)
	if err != nil || !strings.HasSuffix(name, ".sw") {
		return f, err
	}
	return countingFile{f, c.n}, nil
}

func (f countingFile) ReadAt(p []byte, off int64) (int, error) {
	*f.n += int64(len(p))
	return f.File.(io.ReaderAt).ReadAt(p, off)
}

// Each search for an absent record reads a window, so searches stop after a run
// of misses and a record read at its offset starts them again.
func TestNameSearchStopsAfterMisses(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/pad", strings.Repeat("\x00", 300000)}, [2]string{"usr/ok", "OK"})
	idb := ""
	for i := 0; i < 20; i++ {
		idb += fmt.Sprintf("f 0644 root sys usr/gone%d src p.sw.base off(%d) size(1)\n", i, so[0]+100)
	}
	idb += fmt.Sprintf("f 0644 root sys usr/ok src p.sw.base off(%d) size(2)\n", so[1])
	var n int64
	d := open(t, countingFS{fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, &n})
	es := d.Products[0].Entries
	for i := 0; i < 20; i++ {
		before := n
		if _, err := d.Open("p", es[i]); err == nil {
			t.Fatalf("entry %d found", i)
		}
		if i >= maxMisses && n-before > 1000 {
			t.Errorf("entry %d: search after %d misses read %d bytes", i, maxMisses, n-before)
		}
	}
	if r, err := d.Open("p", es[20]); err != nil || readAll(t, r) != "OK" {
		t.Errorf("a record at its offset after the misses: %v", err)
	}
}

// A same-path entry still unread makes a hit ambiguous, so the search that
// would find it is not made, and the record after the variants is still found.
func TestPendingSiblingRefusalReadsNothing(t *testing.T) {
	var files [][2]string
	files = append(files, [2]string{"usr/x", "\x00\x00\x00\x00\x00\x00\x00\x00"})
	for i := 0; i < 9; i++ {
		files = append(files, [2]string{"usr/v", "\x00\x00\x00\x00"})
	}
	files = append(files, [2]string{"usr/pad", strings.Repeat("\x00", 200000)}, [2]string{"usr/after", "AFTER"})
	sw, so := insttest.Archive(files...)
	idb := fmt.Sprintf("f 0644 root sys usr/x src p.sw.base off(%d) size(4)\n", so[0])
	for i := 1; i <= 9; i++ {
		idb += fmt.Sprintf("f 0644 root sys usr/v src p.sw.base off(%d) size(4) mach(M=%d)\n", so[i]-4, i)
	}
	idb += fmt.Sprintf("f 0644 root sys usr/after src p.sw.base off(%d) size(5)\n", so[len(so)-1]-4)
	var n int64
	d := open(t, countingFS{fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, &n})
	es := d.Products[0].Entries
	if _, err := d.Open("p", es[0]); err != nil {
		t.Fatal(err)
	}
	before := n
	for i := 1; i < len(es)-1; i++ {
		if r, err := d.Open("p", es[i]); err == nil {
			t.Errorf("variant %d: took %q although the records cannot be told apart", i, readAll(t, r))
		}
	}
	if n-before > 200 {
		t.Errorf("refusing the variants read %d bytes", n-before)
	}
	if r, err := d.Open("p", es[len(es)-1]); err != nil || readAll(t, r) != "AFTER" {
		t.Errorf("the record after the variants: %v", err)
	}
}

// twinFiles lists count paths usr/dupN with one record each, then mid, then a
// pad most of a search window long, then each path's second record and tail.
func twinFiles(count int, mid, tail [][2]string) [][2]string {
	var files, seconds [][2]string
	for i := 0; i < count; i++ {
		f := [2]string{fmt.Sprintf("usr/dup%d", i), "\x00\x00\x00\x00"}
		files, seconds = append(files, f), append(seconds, f)
	}
	files = append(files, mid...)
	files = append(files, [2]string{"usr/pad", strings.Repeat("\x00", 200000)})
	return append(append(files, seconds...), tail...)
}

// staleLine is a manifest line for the record at off whose offset is 4 early.
func staleLine(path string, off int64, size int) string {
	return fmt.Sprintf("f 0644 root sys %s src p.sw.base off(%d) size(%d)\n", path, off-4, size)
}

// Searches that find two records do not count toward the cap on searches that
// find none, so the record after nine of them is still found.
func TestAmbiguousSearchesDoNotUseUpTheMissCap(t *testing.T) {
	sw, so := insttest.Archive(twinFiles(9, [][2]string{{"usr/after", "AFTER"}}, nil)...)
	idb := ""
	for i := 0; i < 9; i++ {
		idb += staleLine(fmt.Sprintf("usr/dup%d", i), so[i], 4)
	}
	idb += staleLine("usr/after", so[9], 5)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	es := d.Products[0].Entries
	for i := 0; i < 9; i++ {
		if r, err := d.Open("p", es[i]); err == nil {
			t.Errorf("entry %d took %q although two records fit", i, readAll(t, r))
		}
	}
	if r, err := d.Open("p", es[9]); err != nil || readAll(t, r) != "AFTER" {
		t.Errorf("the record after the ambiguous ones: %v", err)
	}
}

// Each search that finds two records reads a window, so a run of them stops
// after maxAmbiguous, and a record read at its offset starts them again.
func TestAmbiguousSearchesAreCapped(t *testing.T) {
	const count = 200
	mid := [][2]string{{"usr/good", "\x00GOO"}, {"usr/tw", "\x00\x00\x00\x00"}}
	sw, so := insttest.Archive(twinFiles(count, mid, [][2]string{{"usr/tw", "\x00\x00\x00\x00"}})...)
	idb := ""
	for i := 0; i < count; i++ {
		idb += staleLine(fmt.Sprintf("usr/dup%d", i), so[i], 4)
	}
	idb += fmt.Sprintf("f 0644 root sys usr/good src p.sw.base off(%d) size(4)\n", so[count])
	idb += staleLine("usr/tw", so[count+1], 4)
	var n int64
	d := open(t, countingFS{fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, &n})
	es := d.Products[0].Entries
	for i := 0; i < count; i++ {
		if _, err := d.Open("p", es[i]); err == nil {
			t.Fatalf("entry %d found", i)
		}
	}
	t.Logf("%d ambiguous entries read %d bytes", count, n)
	if limit := int64(maxAmbiguous+1) * (resyncBack + resyncFwd + 4<<10); n > limit {
		t.Errorf("%d ambiguous entries read %d bytes, want at most %d", count, n, limit)
	}
	if r, err := d.Open("p", es[count]); err != nil || readAll(t, r) != "\x00GOO" {
		t.Fatalf("a record at its offset: %v", err)
	}
	before := n
	if _, err := d.Open("p", es[count+1]); err == nil || n-before < 100<<10 {
		t.Errorf("after a record was read, a search read %d bytes (err %v)", n-before, err)
	}
}

// Misses are counted in a row: a record read in between starts the count again,
// so 7 misses, a read, and 7 more still leave a search for the next record.
func TestMissCountRestartsAfterARecordIsRead(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/good", "\x00\x00\x00\x00"}, [2]string{"usr/rec", "REC!"})
	var idb string
	gone := func() {
		for i := 0; i < maxMisses-1; i++ {
			idb += fmt.Sprintf("f 0644 root sys usr/gone%d src p.sw.base off(%d) size(1)\n", i, so[0])
		}
	}
	gone()
	idb += fmt.Sprintf("f 0644 root sys usr/good src p.sw.base off(%d) size(4)\n", so[0])
	gone()
	idb += staleLine("usr/rec", so[1], 4)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	es := d.Products[0].Entries
	for i, e := range es[:len(es)-1] {
		if r, err := d.Open("p", e); (err == nil) != (e.Path == "usr/good") {
			t.Fatalf("entry %d (%s): %v", i, e.Path, err)
		} else if err == nil && readAll(t, r) != "\x00\x00\x00\x00" {
			t.Fatalf("entry %d: wrong bytes", i)
		}
	}
	if r, err := d.Open("p", es[len(es)-1]); err != nil || readAll(t, r) != "REC!" {
		t.Errorf("the record after 7 misses, a read and 7 more: %v", err)
	}
}

// A hit that fails the damaged-size check is refused whole: it neither moves
// the shift for the entries after it nor ends the run of failed searches.
func TestRefusedHitChangesNoState(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/pre", "\x00\x00\x00\x00"}, [2]string{"usr/u", "\x00\x00\x00\x00"}, [2]string{"usr/n", "\x00\x00\x00\x00"})
	idb := fmt.Sprintf("f 0644 root sys usr/gone src p.sw.base off(%d) size(1)\n", so[0]) +
		fmt.Sprintf(`f 0644 root sys usr/u src p.sw.base postop("x"  y) size(4) off(%d)`+"\n", so[1]-4) +
		fmt.Sprintf("f 0644 root sys usr/other src p.sw.base off(%d) size(4)\n", so[2])
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	es := d.Products[0].Entries
	if _, err := d.Open("p", es[0]); err == nil {
		t.Fatal("an absent record was found")
	}
	a := d.archives["p.sw"]
	if a.misses != 1 {
		t.Fatalf("misses %d after one failed search", a.misses)
	}
	if _, err := d.Open("p", es[1]); err == nil || !strings.Contains(err.Error(), "damaged manifest line") {
		t.Fatalf("the hit was not refused by the size check: %v", err)
	}
	if a.shift != 0 || a.misses != 1 || a.lastStart != 0 {
		t.Errorf("a refused hit left shift %d, misses %d, lastStart %d", a.shift, a.misses, a.lastStart)
	}
}

// An entry opened from before the move, at its own offset, leaves the learned
// shift alone, so the entries after it are still found without a search.
func TestOpeningAnEarlierRecordKeepsTheShift(t *testing.T) {
	z := "\x00\x00\x00\x00"
	sw, so := insttest.Archive([2]string{"usr/a", z}, [2]string{"usr/x", z + z}, [2]string{"usr/y", z}, [2]string{"usr/z", z})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(4)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/x src p.sw.base off(%d) size(4)\n", so[1]) +
		staleLine("usr/y", so[2], 4) + staleLine("usr/z", so[3], 4)
	var n int64
	d := open(t, countingFS{fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, &n})
	es := d.Products[0].Entries
	for _, i := range []int{1, 2, 0} { // x, then y found by name, then a from before the move
		if _, err := d.Open("p", es[i]); err != nil {
			t.Fatalf("%s: %v", es[i].Path, err)
		}
	}
	if a := d.archives["p.sw"]; a.shift != 4 {
		t.Fatalf("shift %d after an earlier record was opened, want 4", a.shift)
	}
	before := n
	if _, moved, err := d.OpenAt("p", es[3]); err != nil || moved != 4 || n-before > 100 {
		t.Errorf("usr/z: %v moved %d, read %d bytes", err, moved, n-before)
	}
}

// A damaged line's size must end at the next entry's record header, wherever
// that entry's own off() says it is: off() is advisory.
func TestUnsureSizeIgnoresTheNextEntrysOffset(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/u", "UUUU"}, [2]string{"usr/n", "NN"})
	idb := fmt.Sprintf(`f 0644 root sys usr/u src p.sw.base postop("x"  y) size(4) off(%d)`+"\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/n src p.sw.base size(2) off(%d)\n", so[1]-3)
	d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
	if r, err := d.Open("p", d.Products[0].Entries[0]); err != nil || readAll(t, r) != "UUUU" {
		t.Errorf("a size that ends at the next record, whose off() is stale: %v", err)
	}
}

// A stale line finds its record by name when nothing else can own it: a line
// for the path in another image or a delhist one, or with a non-ASCII name after it.
func TestFindByNameWhenNothingElseOwnsTheRecord(t *testing.T) {
	man, mo := insttest.Archive([2]string{"usr/a", "MMMM"})
	for _, c := range []struct {
		name, next string // next names a record after usr/a's
		extra      func(so []int64) string
	}{
		{name: "another image", extra: func([]int64) string {
			return fmt.Sprintf("f 0644 root sys usr/a src p.man.base off(%d) size(4)\n", mo[0])
		}},
		{name: "delhist", extra: func(so []int64) string {
			return fmt.Sprintf("f 0644 root sys usr/a src delhist p.sw.base off(%d) size(4)\n", so[0])
		}},
		{name: "UTF-8", next: "usr/caf\xc3\xa9"},
		{name: "Latin-1", next: "usr/caf\xe9"},
	} {
		files := [][2]string{{"usr/pre", "\x00\x00\x00\x00"}, {"usr/a", "AAAA"}}
		if c.next != "" {
			files = append(files, [2]string{c.next, "\x00\x00\x00\x00"})
		}
		sw, so := insttest.Archive(files...)
		idb := staleLine("usr/a", so[1], 4)
		if c.extra != nil {
			idb += c.extra(so)
		}
		d := open(t, fstest.MapFS{"p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}, "p.man": {Data: man}})
		r, moved, err := d.OpenAt("p", d.Products[0].Entries[0])
		if err != nil || moved != 4 || readAll(t, r) != "AAAA" {
			t.Errorf("%s: %v moved %d", c.name, err, moved)
		}
	}
}
