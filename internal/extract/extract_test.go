package extract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/jamesbraid/instigator/inst"
	"github.com/jamesbraid/instigator/internal/config"
	"github.com/jamesbraid/instigator/internal/insttest"
	"github.com/jamesbraid/instigator/internal/logging"
)

type ent = insttest.Entry

func h8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

// run extracts dists as set "set" and returns the output directory, the
// manifest and the status counts.
func run(t *testing.T, opts Options, dists ...dist) (string, []Record, map[string]int) {
	t.Helper()
	return runLog(t, opts, nil, dists...)
}

// runLog is run with a logger.
func runLog(t *testing.T, opts Options, log *logging.Logger, dists ...dist) (string, []Record, map[string]int) {
	t.Helper()
	out := t.TempDir()
	res, err := extractSet(context.Background(), "set", dists, out, opts, log)
	if err != nil {
		t.Fatal(err)
	}
	man, err := os.ReadFile(filepath.Join(out, "set.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rs []Record
	for _, l := range strings.Split(strings.TrimSpace(string(man)), "\n") {
		var r Record
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("manifest line %q: %v", l, err)
		}
		rs = append(rs, r)
	}
	return out, rs, res
}

// openTest opens fsys as the distribution of set. layers names the source
// layer of each file.
func openTest(t *testing.T, set string, fsys fs.FS, layers map[string]string) dist {
	t.Helper()
	d, err := inst.OpenDist(fsys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return dist{Dist: d, set: set, layer: func(file string) string { return layers[file] }}
}

// configOf returns a config of one install set per distribution, named s0,
// s1 and so on, each a directory layer.
func configOf(t *testing.T, dists ...fstest.MapFS) *config.Config {
	cfg := &config.Config{}
	for i, d := range dists {
		src := insttest.WriteDir(t, t.TempDir(), d)
		cfg.InstallSets = append(cfg.InstallSets, config.InstallSet{Name: fmt.Sprint("s", i),
			Layers: []config.Layer{{Name: "l", Source: src, Dist: "."}}})
	}
	return cfg
}

// brief is a record as "installPath status [path] [-> target]".
func brief(r Record) string {
	s := strings.TrimSpace(r.InstallPath + " " + r.Status + " " + r.Path)
	if r.Target != "" {
		s += " -> " + r.Target
	}
	return s
}

func TestSet(t *testing.T) {
	cases := []struct {
		name  string
		base  []map[string][]ent // sets installed before prods, in order
		prods map[string][]ent
		opts  Options
		want  []string          // brief records in manifest order
		files map[string]string // contents under the set root, read through links; "!" for absent

		// unread: no archive of the base sets is opened, or with
		// ManifestOnly no archive at all.
		unread bool
	}{
		{
			name: "paths match whole components",
			prods: map[string][]ent{"eoe": {
				{Path: "usr/a", Sub: "eoe.sw.base", Data: "A"},
				{Path: "var/b", Sub: "eoe.sw.base", Data: "B"},
				{Path: "/usr/c", Sub: "eoe.sw.base", Data: "C"},
				{Path: "usr2/d", Sub: "eoe.sw.base", Data: "D"},
				{Type: 'd', Path: "usr", Sub: "eoe.sw.base"},
			}},
			opts:  Options{Paths: []string{"/usr", "usr/"}},
			want:  []string{"usr/a written usr/a", "/usr/c written usr/c", "usr written usr"},
			files: map[string]string{"usr/a": "A", "usr/c": "C", "var/b": "!", "usr2/d": "!"},
		},
		{
			// Both kinds of filter must match, before anything is read:
			// the sw image's record is missing.
			name: "subsystems",
			prods: map[string][]ent{"eoe": {
				{Type: 'd', Path: "/", Sub: "eoe.man.base"},
				{Path: "usr/share/man/a", Sub: "eoe.man.base", Data: "A"},
				{Path: "usr/share/man/b", Sub: "eoe.sw.base", Missing: true},
				{Path: "usr/lib/c", Sub: "eoe.man.relnotes", Data: "C"},
				{Path: "usr/share/d", Sub: "eoe.books.base", Data: "D"},
			}},
			opts: Options{Subsystems: []string{"*.man.*", "eoe.books.x*"}, Paths: []string{"usr/share"}, Unpack: true},
			want: []string{"usr/share/man/a written usr/share/man/a"},
		},
		{
			name: "entry kinds",
			prods: map[string][]ent{"eoe": {
				{Type: 'd', Path: "usr/bin", Sub: "eoe.sw.base"},
				{Path: "usr/bin/run", Sub: "eoe.sw.base", Data: "#!/bin/sh\n"},
				{Type: 'c', Path: "dev/null", Sub: "eoe.sw.base"},
				{Type: 'X', Path: "usr/gone", Sub: "eoe.sw.base"},
				{Line: "this is not a valid line"},
			}},
			want: []string{"usr/bin written usr/bin", "usr/bin/run written usr/bin/run", "dev/null skipped",
				"usr/gone skipped", "this is not a valid line unparsed"},
			files: map[string]string{"usr/bin/run": "#!/bin/sh\n", "dev/null": "!", "usr/gone": "!"},
		},
		{
			name: "links are relative and stay inside the root",
			prods: map[string][]ent{"eoe": {
				{Path: "usr/lib/real", Sub: "eoe.sw.base", Data: "x"},
				{Type: 'l', Path: "usr/lib/rel", Sub: "eoe.sw.base", Symval: "real"},
				{Type: 'l', Path: "usr/lib/abs", Sub: "eoe.sw.base", Symval: "/usr/lib/real"},
				{Type: 'l', Path: "usr/lib/up", Sub: "eoe.sw.base", Symval: "../../.."},
				// "/.." is "/", so this one stays inside.
				{Type: 'l', Path: "usr/lib/absup", Sub: "eoe.sw.base", Symval: "/../../etc"},
			}},
			want: []string{"usr/lib/real written usr/lib/real", "usr/lib/rel written usr/lib/rel -> real",
				"usr/lib/abs written usr/lib/abs -> real", "usr/lib/up skipped",
				"usr/lib/absup written usr/lib/absup -> ../../etc"},
			files: map[string]string{"usr/lib/rel": "x", "usr/lib/abs": "x", "usr/lib/up": "!"},
		},
		{
			name: "duplicates and variants",
			prods: map[string][]ent{
				"0": {{Path: "etc/lib", Sub: "0.sw.base", Data: "one"}},
				"a": {{Path: "etc/conf", Sub: "a.sw.base", Data: "same"}},
				"b": {
					{Path: "etc/conf", Sub: "b.sw.base", Data: "same"},
					{Path: "etc/lib", Sub: "b.sw.base", Data: "two", Mach: "CPUBOARD=IP27"},
				},
				"c": {{Path: "etc/lib", Sub: "c.sw.base", Data: "three"}},
			},
			want: []string{"etc/lib written etc/lib", "etc/conf written etc/conf", "etc/conf duplicate etc/conf",
				"etc/lib variant etc/lib.CPUBOARD=IP27", "etc/lib variant etc/lib." + h8("three")},
			files: map[string]string{"etc/lib": "one", "etc/lib.CPUBOARD=IP27": "two", "etc/lib." + h8("three"): "three"},
		},
		{
			// No name is staged beside a file, so any install path is
			// free to use.
			name: "a path ending like a staging name",
			prods: map[string][]ent{"eoe": {
				{Path: "etc/foo.extract-tmp", Sub: "eoe.sw.base", Data: "a"},
				{Path: "etc/foo", Sub: "eoe.sw.base", Data: "b"},
			}},
			want:  []string{"etc/foo.extract-tmp written etc/foo.extract-tmp", "etc/foo written etc/foo"},
			files: map[string]string{"etc/foo.extract-tmp": "a", "etc/foo": "b"},
		},
		{
			// A mach tag listing every graphics board makes a name longer
			// than a file system allows; the digest names it instead.
			name: "variant with a long mach tag",
			prods: map[string][]ent{"eoe": {
				{Path: "usr/gfx/init", Sub: "eoe.sw.base", Data: "one"},
				{Path: "usr/gfx/init", Sub: "eoe.sw.base", Data: "two", Mach: strings.Repeat("GFXBOARD=X_", 30)},
			}},
			want:  []string{"usr/gfx/init written usr/gfx/init", "usr/gfx/init variant usr/gfx/init." + h8("two")},
			files: map[string]string{"usr/gfx/init." + h8("two"): "two"},
		},
		{
			name: "link variants",
			prods: map[string][]ent{"eoe": {
				{Type: 'l', Path: "var/boot", Sub: "eoe.sw.base", Symval: "IP27boot", Mach: "CPUBOARD=IP27"},
				{Type: 'l', Path: "var/boot", Sub: "eoe.sw.base", Symval: "IP30boot", Mach: "CPUBOARD=IP30"},
				{Type: 'l', Path: "var/boot", Sub: "eoe.sw.base", Symval: "IP27boot", Mach: "CPUBOARD=IP27"},
				{Type: 'l', Path: "var/boot", Sub: "eoe.sw.base", Symval: "other"},
			}},
			want: []string{"var/boot written var/boot -> IP27boot", "var/boot variant var/boot.CPUBOARD=IP30 -> IP30boot",
				"var/boot duplicate var/boot -> IP27boot", "var/boot variant var/boot." + h8("other") + " -> other"},
		},
		{
			// Links are written after files, so the file takes the path
			// whichever comes first.
			name: "a file and a link at one path, either way round",
			prods: map[string][]ent{"p": {
				{Path: "usr/x", Sub: "p.sw.base", Data: "data"},
				{Type: 'l', Path: "usr/x", Sub: "p.sw.base", Symval: "x"},
				{Type: 'l', Path: "usr/y", Sub: "p.sw.base", Symval: "t"},
				{Path: "usr/y", Sub: "p.sw.base", Data: "data"},
			}},
			want: []string{"usr/x written usr/x", "usr/x variant usr/x." + h8("x") + " -> x",
				"usr/y variant usr/y." + h8("t") + " -> t", "usr/y written usr/y"},
			files: map[string]string{"usr/y": "data"},
		},
		{
			// An entry beneath the path that is never written does not
			// move the link ahead of the file.
			name: "a skipped entry does not reorder a file and a link",
			prods: map[string][]ent{"p": {
				{Path: "usr/x", Sub: "p.sw.base", Data: "data"},
				{Type: 'l', Path: "usr/x", Sub: "p.sw.base", Symval: "x"},
				{Type: 'c', Path: "usr/x/dev", Sub: "p.sw.base"},
			}},
			want:  []string{"usr/x written usr/x", "usr/x variant usr/x." + h8("x") + " -> x", "usr/x/dev skipped"},
			files: map[string]string{"usr/x": "data"},
		},
		{
			// A path through a directory link can land on a file written
			// under another name; that is a conflict like any other.
			name: "path through an installed link",
			prods: map[string][]ent{"p": {
				{Path: "inc/Mrm/a.h", Sub: "p.sw.base", Data: "header"},
				{Type: 'l', Path: "inc/X11/Mrm", Sub: "p.sw.base", Symval: "../Mrm"},
				{Type: 'l', Path: "inc/X11/Mrm/a.h", Sub: "p.sw.base", Symval: "../Mrm/a.h"},
			}},
			want: []string{"inc/Mrm/a.h written inc/Mrm/a.h", "inc/X11/Mrm written inc/X11/Mrm -> ../Mrm",
				"inc/X11/Mrm/a.h variant inc/X11/Mrm/a.h." + h8("../Mrm/a.h") + " -> ../Mrm/a.h"},
			files: map[string]string{"inc/Mrm/a.h": "header", "inc/X11/Mrm/a.h." + h8("../Mrm/a.h"): "header"},
		},
		{
			// delhist lines name paths an older release installed. They
			// carry no data and contradict the product's own entries:
			// written, they would land through the links that replaced
			// them and block the real files.
			name: "delhist entries are not installed",
			prods: map[string][]ent{"eoe": {
				{Type: 'l', Path: "usr/spool", Sub: "eoe.sw.base", Symval: "../var/spool"},
				{Line: "d 0644 root sys usr/spool/tabs/adm src delhist eoe.sw.acct"},
				{Path: "var/spool/tabs/adm", Sub: "eoe.sw.acct", Data: "tab"},
				{Type: 'd', Path: "var/tmp", Sub: "eoe.sw.base"},
				{Line: "l 0000 root sys var/tmp src eoe.sw.base symval(/XYZ) delhist"},
				{Path: "inc/a.h", Sub: "eoe.sw.base", Data: "h"},
				{Line: "l 0000 root sys inc/a.h src eoe.sw.base symval(../b.h) delhist"},
			}},
			want: []string{"usr/spool written usr/spool -> ../var/spool", "usr/spool/tabs/adm skipped",
				"var/spool/tabs/adm written var/spool/tabs/adm",
				"var/tmp written var/tmp", "var/tmp skipped",
				"inc/a.h written inc/a.h", "inc/a.h skipped"},
			files: map[string]string{"var/spool/tabs/adm": "tab",
				"inc/a.h." + h8("../b.h"): "!"},
		},
		{
			// A product sorting before eoe installs beneath a path eoe
			// installs as a link to a directory. The link is in place
			// first, as on a system the base product is already on.
			name: "entries beneath a link land through it",
			prods: map[string][]ent{
				"apple": {
					{Type: 'd', Path: "usr/adm/apple", Sub: "apple.sw.base"},
					{Path: "usr/adm/apple/vols", Sub: "apple.sw.base", Data: "v"},
				},
				"eoe": {
					{Type: 'l', Path: "usr/adm", Sub: "eoe.sw.base", Symval: "../var/adm"},
					{Type: 'd', Path: "var/adm", Sub: "eoe.sw.base"},
				},
			},
			want: []string{"usr/adm/apple written usr/adm/apple", "usr/adm/apple/vols written usr/adm/apple/vols",
				"usr/adm written usr/adm -> ../var/adm", "var/adm written var/adm"},
			files: map[string]string{"var/adm/apple/vols": "v"},
		},
		{
			name: "a decoder error leaves no partial file",
			prods: map[string][]ent{"eoe": {
				{Path: "usr/x.z", Sub: "eoe.sw.base", Data: string(insttest.Packed('A')[:6])},
				{Path: "usr/ok", Sub: "eoe.sw.base", Data: "ok"},
			}},
			opts:  Options{Unpack: true},
			want:  []string{"usr/x.z error", "usr/ok written usr/ok"},
			files: map[string]string{"usr/x": "!", "usr/x.z": "!", "usr/ok": "ok"},
		},
		{
			name: "hostile install paths",
			prods: map[string][]ent{"eoe": {
				{Path: "../escape", Sub: "eoe.sw.base", Data: "1"},
				{Path: "a/../../escape2", Sub: "eoe.sw.base", Data: "2"},
				{Path: "/../escape3", Sub: "eoe.sw.base", Data: "3"},
				{Path: "/abs/file", Sub: "eoe.sw.base", Data: "4"},
				{Path: "dbl//slash/./x", Sub: "eoe.sw.base", Data: "5"},
				{Path: "a/../fine", Sub: "eoe.sw.base", Data: "6"},
				{Type: 'd', Path: "..", Sub: "eoe.sw.base"},
				{Type: 'l', Path: "../ln", Sub: "eoe.sw.base", Symval: "x"},
			}},
			want: []string{"../escape error", "a/../../escape2 error", "/../escape3 error", "/abs/file written abs/file",
				"dbl//slash/./x written dbl/slash/x", "a/../fine written fine", ".. error", "../ln error"},
			files: map[string]string{"abs/file": "4", "dbl/slash/x": "5", "fine": "6"},
		},
		{
			name:  "unpack",
			prods: map[string][]ent{"eoe": {{Path: "usr/p.z", Sub: "eoe.sw.base", Data: string(insttest.Packed('A'))}}},
			opts:  Options{Unpack: true},
			want:  []string{"usr/p.z written usr/p"},
			files: map[string]string{"usr/p": "AAAA", "usr/p.z": "!"},
		},
		{
			// The first link comes before its target: renaming must not
			// depend on order.
			name: "unpack renames links",
			prods: map[string][]ent{"eoe": {
				{Type: 'l', Path: "man/b.z", Sub: "eoe.man.base", Symval: "a.z"},
				{Path: "man/a.z", Sub: "eoe.man.base", Data: string(insttest.Packed('A'))},
				{Type: 'l', Path: "man/abs.z", Sub: "eoe.man.base", Symval: "/man/a.z"},
				{Type: 'l', Path: "man/up.z", Sub: "eoe.man.base", Symval: "/../man/a.z"},
				{Type: 'l', Path: "man/plain", Sub: "eoe.man.base", Symval: "a.z"},
				{Type: 'l', Path: "man/chain.z", Sub: "eoe.man.base", Symval: "b.z"},
				{Path: "man/raw.z", Sub: "eoe.man.base", Data: "not packed"},
				{Type: 'l', Path: "man/r.z", Sub: "eoe.man.base", Symval: "raw.z"},
				{Type: 'l', Path: "man/out.z", Sub: "eoe.man.base", Symval: "../elsewhere/x.z"},
			}},
			opts: Options{Unpack: true},
			want: []string{"man/b.z written man/b -> a", "man/a.z written man/a", "man/abs.z written man/abs -> a",
				"man/up.z written man/up -> a",
				"man/plain written man/plain -> a", "man/chain.z written man/chain -> b", "man/raw.z written man/raw.z",
				"man/r.z written man/r.z -> raw.z", "man/out.z written man/out.z -> ../elsewhere/x.z"},
			files: map[string]string{"man/chain": "AAAA", "man/abs": "AAAA", "man/r.z": "not packed"},
		},
		{
			// A directory entry for / is the set root, which exists
			// already; a file there would replace it.
			name: "set root",
			prods: map[string][]ent{"eoe": {
				{Type: 'd', Path: "/", Sub: "eoe.sw.base"},
				{Path: "/", Sub: "eoe.sw.base", Data: "x"},
				{Type: 'd', Path: "usr", Sub: "eoe.sw.base"},
			}},
			want: []string{"/ skipped", "/ error", "usr written usr"},
		},
		{
			name: "set root outside --path",
			prods: map[string][]ent{"eoe": {
				{Type: 'd', Path: "/", Sub: "eoe.sw.base"},
				{Type: 'd', Path: "usr", Sub: "eoe.sw.base"},
			}},
			opts: Options{Paths: []string{"usr"}},
			want: []string{"usr written usr"},
		},
		{
			// A later set's product wins a path an earlier product
			// installed, and replaces every machine variant there. A
			// product the later set ships again is replaced whole.
			name: "later set wins",
			base: []map[string][]ent{{
				"dmedia_dev": {
					{Path: "man/a", Sub: "dmedia_dev.man.base", Data: "old"},
					{Path: "man/only", Sub: "dmedia_dev.man.base", Data: "only"},
					{Path: "boot", Sub: "dmedia_dev.sw.base", Data: "ip27", Mach: "CPUBOARD=IP27"},
					{Path: "boot", Sub: "dmedia_dev.sw.base", Data: "ip30", Mach: "CPUBOARD=IP30"},
				},
				"eoe": {{Path: "usr/eoe", Sub: "eoe.sw.base", Data: "old"}, {Path: "usr/retired", Sub: "eoe.sw.base", Data: "old"}},
			}},
			prods: map[string][]ent{
				"dmedia_dev_6530m": {
					{Path: "man/a", Sub: "dmedia_dev_6530m.man.base", Data: "new"},
					{Path: "boot", Sub: "dmedia_dev_6530m.sw.base", Data: "new boot"},
				},
				"eoe": {{Path: "usr/eoe", Sub: "eoe.sw.base", Data: "new"}},
			},
			want: []string{"man/a superseded", "man/only written man/only", "boot superseded", "boot superseded",
				"usr/eoe superseded", "usr/retired superseded", "man/a written man/a", "boot written boot",
				"usr/eoe written usr/eoe"},
			files: map[string]string{"man/a": "new", "boot": "new boot", "boot.CPUBOARD=IP30": "!", "usr/eoe": "new",
				"usr/retired": "!"},
		},
		{
			name:  "file meeting a directory across sets",
			base:  []map[string][]ent{{"base": {{Type: 'd', Path: "x", Sub: "base.sw.base"}, {Path: "y", Sub: "base.sw.base", Data: "y"}}}},
			prods: map[string][]ent{"over": {{Path: "x", Sub: "over.sw.base", Data: "x"}, {Type: 'd', Path: "y", Sub: "over.sw.base"}}},
			want:  []string{"x written x", "y written y", "x error", "y error"},
		},
		{
			// A later set's delhist line neither replaces nor clashes
			// with what an earlier set installs.
			name: "delhist across sets",
			base: []map[string][]ent{{"base": {{Path: "x", Sub: "base.sw.base", Data: "x"}, {Path: "y", Sub: "base.sw.base", Data: "y"}}}},
			prods: map[string][]ent{"over": {
				{Line: "d 0755 root sys x src over.sw.base delhist"},
				{Line: "l 0000 root sys y src over.sw.base symval(z) delhist"},
				{Path: "z", Sub: "over.sw.base", Data: "z"},
			}},
			want:  []string{"x written x", "y written y", "x skipped", "y skipped", "z written z"},
			files: map[string]string{"x": "x", "y": "y"},
		},
		{
			// Links are renamed against the winning pages.
			name: "unpack follows the winner",
			base: []map[string][]ent{{"base": {
				{Path: "man/a.z", Sub: "base.man.base", Data: string(insttest.Packed('A'))},
				{Type: 'l', Path: "man/b.z", Sub: "base.man.base", Symval: "a.z"},
				{Path: "man/c.z", Sub: "base.man.base", Data: "plain"},
				{Type: 'l', Path: "man/d.z", Sub: "base.man.base", Symval: "c.z"},
			}}},
			prods: map[string][]ent{"over": {
				{Path: "man/a.z", Sub: "over.man.base", Data: "plain"},
				{Path: "man/c.z", Sub: "over.man.base", Data: string(insttest.Packed('A'))},
			}},
			opts: Options{Unpack: true},
			want: []string{"man/a.z superseded", "man/b.z written man/b.z -> a.z", "man/c.z superseded",
				"man/d.z written man/d -> c", "man/a.z written man/a.z", "man/c.z written man/c"},
			files: map[string]string{"man/b.z": "plain", "man/d": "AAAA"},
		},
		{
			name: "three sets",
			base: []map[string][]ent{
				{"a": {{Path: "p", Sub: "a.sw.base", Data: "a"}, {Path: "q", Sub: "a.sw.base", Data: "a"}}},
				{"c": {{Path: "q", Sub: "c.sw.base", Data: "c"}, {Path: "p", Sub: "c.sw.base", Data: "c"}}},
			},
			prods: map[string][]ent{"b": {{Path: "p", Sub: "b.sw.base", Data: "b"}}},
			want:  []string{"p superseded", "q superseded", "q written q", "p superseded", "p written p"},
			files: map[string]string{"p": "b", "q": "c"},
		},
		{
			// Superseded entries are never read: their records are absent,
			// so any read would be an error, and their archive is never
			// opened, not even to follow an unpacked link.
			name: "superseded entries are not read",
			base: []map[string][]ent{{"base": {
				{Path: "man/a.z", Sub: "base.man.base", Missing: true},
				{Path: "man/b", Sub: "base.man.base", Missing: true},
			}}},
			prods: map[string][]ent{"over": {
				{Path: "man/a.z", Sub: "over.man.base", Data: string(insttest.Packed('A'))},
				{Path: "man/b", Sub: "over.man.base", Data: "b"},
			}},
			opts:   Options{Unpack: true},
			want:   []string{"man/a.z superseded", "man/b superseded", "man/a.z written man/a", "man/b written man/b"},
			unread: true,
		},
		{
			// A manifest-only run plans from the .idb files alone and
			// writes nothing but the manifest. It honours filters and
			// later sets.
			name: "manifest only",
			base: []map[string][]ent{{"eoe": {{Path: "usr/a", Sub: "eoe.sw.base", Data: "old"}}}},
			prods: map[string][]ent{"eoe": {
				{Type: 'd', Path: "usr", Sub: "eoe.sw.base"},
				{Path: "usr/a", Sub: "eoe.sw.base", Data: "new"},
				{Path: "usr/a", Sub: "eoe.sw.base", Data: "variant"},
				{Type: 'l', Path: "usr/b", Sub: "eoe.sw.base", Symval: "a"},
				{Type: 'X', Path: "usr/x", Sub: "eoe.sw.base"},
				{Path: "usr/missing", Sub: "eoe.sw.base", Missing: true},
				{Path: "usr/man", Sub: "eoe.man.base", Data: "page"},
			}},
			opts: Options{ManifestOnly: true, Subsystems: []string{"*.sw.*"}},
			want: []string{"usr/a superseded", "usr planned", "usr/a planned", "usr/a planned", "usr/b planned",
				"usr/x skipped", "usr/missing planned"},
			unread: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var dists []dist
			var logs []*openLog
			for i, p := range append(c.base, c.prods) {
				logs = append(logs, &openLog{FS: insttest.Dist(p), opened: map[string]bool{}})
				dists = append(dists, openTest(t, fmt.Sprint("b", i), logs[i], nil))
			}
			dists[len(dists)-1].set = "set"
			out, rs, res := run(t, c.opts, dists...)
			var got []string
			count := map[string]int{}
			for _, r := range rs {
				got = append(got, brief(r))
				count[r.Status]++
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			if !reflect.DeepEqual(res, count) {
				t.Errorf("counts %v, records count %v", res, count)
			}
			for p, want := range c.files {
				b, err := os.ReadFile(filepath.Join(out, "set", p))
				if want == "!" {
					if _, err := os.Lstat(filepath.Join(out, "set", p)); err == nil {
						t.Errorf("%s exists", p)
					}
				} else if err != nil || string(b) != want {
					t.Errorf("%s = %q, %v; want %q", p, b, err, want)
				}
			}
			if c.unread {
				if !c.opts.ManifestOnly {
					logs = logs[:len(logs)-1]
				}
				for _, log := range logs {
					for name := range log.opened {
						if !strings.HasSuffix(name, ".idb") && name != "." {
							t.Errorf("opened %s", name)
						}
					}
				}
			}
			// Nothing lands outside the set.
			want := 2
			if c.opts.ManifestOnly {
				want = 1
			}
			if ents, _ := os.ReadDir(out); len(ents) != want {
				t.Errorf("output holds %v", ents)
			}
		})
	}
}

func TestRecordFields(t *testing.T) {
	fsys := insttest.Dist(map[string][]ent{"eoe": {
		{Type: 'd', Mode: "0755", Path: "usr", Sub: "eoe.sw.base"},
		{Mode: "0755", Path: "usr/run", Sub: "eoe.sw.base", Data: "#!/bin/sh\n", Mach: "CPUBOARD=IP27"},
		{Mode: "0444", Path: "usr/page", Sub: "eoe.man.base", Data: "page"},
		{Line: "bad"},
	}})
	out, rs, _ := run(t, Options{}, openTest(t, "set", fsys,
		map[string]string{"eoe.idb": "disc1", "eoe.sw": "disc1", "eoe.man": "disc2"}))
	sum := sha256.Sum256([]byte("#!/bin/sh\n"))
	want := []Record{
		{Path: "usr", InstallPath: "usr", Type: "d", Mode: "0755", Owner: "root", Group: "sys", Product: "eoe",
			Subsystem: "eoe.sw.base", Layer: "disc1", Set: "set", Status: written},
		{Path: "usr/run", InstallPath: "usr/run", Type: "f", Mode: "0755", Owner: "root", Group: "sys", Product: "eoe",
			Subsystem: "eoe.sw.base", Layer: "disc1", Set: "set", SHA256: hex.EncodeToString(sum[:]),
			Mach: "CPUBOARD=IP27", Status: written},
		// A file's layer is that of its archive.
		{Path: "usr/page", InstallPath: "usr/page", Type: "f", Mode: "0444", Owner: "root", Group: "sys", Product: "eoe",
			Subsystem: "eoe.man.base", Layer: "disc2", Set: "set", SHA256: rs[2].SHA256, Status: written},
		{InstallPath: "bad", Product: "eoe", Layer: "disc1", Set: "set", Status: unparsed,
			Error: "line 4: want at least 6 fields, got 1"},
	}
	if !reflect.DeepEqual(rs, want) {
		t.Errorf("records:\n%+v\nwant:\n%+v", rs, want)
	}
	if fi, err := os.Stat(filepath.Join(out, "set/usr/run")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("usr/run: %v %v", fi, err)
	}
	man, _ := os.ReadFile(filepath.Join(out, "set.jsonl"))
	if !strings.HasPrefix(string(man), `{"path":"usr","installPath":"usr","type":"d","mode":"0755",`) {
		t.Errorf("field order: %s", man)
	}
}

// A file that disagrees with its sum() is written, flagged, counted and
// warned of once.
func TestChecksumMismatchFlagged(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/good", "AAA"}, [2]string{"usr/bad", "AAB"})
	idb := fmt.Sprintf("f 0644 root sys usr/good src p.sw.base size(3) sum(49265) off(%d)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/bad src p.sw.base size(3) sum(49265) off(%d)\n", so[1])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	var logs strings.Builder
	out, rs, res := runLog(t, Options{}, logging.New(&logs, logging.LevelInfo), d)
	if res[written] != 2 || res[failed] != 0 || res[mismatch] != 1 {
		t.Errorf("counts %v", res)
	}
	if rs[0].Checksum != "" || rs[0].SumWant != nil || rs[0].SumGot != nil {
		t.Errorf("good record flagged: %+v", rs[0])
	}
	if r := rs[1]; r.Status != written || r.Checksum != mismatch || r.SumWant == nil || *r.SumWant != 49265 || r.SumGot == nil || *r.SumGot != 49266 {
		t.Errorf("bad record: %+v", r)
	}
	for p, want := range map[string]string{"usr/good": "AAA", "usr/bad": "AAB"} {
		if b, err := os.ReadFile(filepath.Join(out, "set", p)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", p, b, err, want)
		}
	}
	if man, _ := os.ReadFile(filepath.Join(out, "set.jsonl")); !strings.Contains(string(man), `"status":"written","checksum":"mismatch","sumWant":49265,"sumGot":49266`) {
		t.Errorf("manifest: %s", man)
	}
	if lines := strings.Split(strings.TrimSpace(logs.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "WARN") || !strings.Contains(lines[0], "usr/bad") {
		t.Errorf("log: %q", logs.String())
	}
}

// The check also covers a file installed pack-compressed that --unpack
// decodes, where the decoder ends before the record does.
func TestChecksumMismatchFlaggedUnpacked(t *testing.T) {
	packed := string(insttest.Packed('A'))
	sw, so := insttest.Archive([2]string{"usr/good.z", packed}, [2]string{"usr/bad.z", packed})
	idb := fmt.Sprintf("f 0644 root sys usr/good.z src p.sw.base size(%d) sum(3497) off(%d)\n", len(packed), so[0]) +
		fmt.Sprintf("f 0644 root sys usr/bad.z src p.sw.base size(%d) sum(3498) off(%d)\n", len(packed), so[1])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	var logs strings.Builder
	out, rs, res := runLog(t, Options{Unpack: true}, logging.New(&logs, logging.LevelInfo), d)
	if res[written] != 2 || res[mismatch] != 1 || rs[0].Checksum != "" || rs[1].Checksum != mismatch || strings.Count(logs.String(), "WARN") != 1 {
		t.Errorf("counts %v, records %+v, log %q", res, rs, logs.String())
	}
	for _, p := range []string{"usr/good", "usr/bad"} {
		if b, err := os.ReadFile(filepath.Join(out, "set", p)); err != nil || string(b) != "AAAA" {
			t.Errorf("%s = %q, %v", p, b, err)
		}
	}
}

// failFS makes reads of archive images fail from offset at on, as a flaky
// disc would.
type failFS struct {
	fs.FS
	at int64
}

func (f failFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil || !strings.HasSuffix(name, ".sw") {
		return file, err
	}
	return failFile{file, f.at}, nil
}

type failFile struct {
	fs.File
	at int64
}

func (f failFile) ReadAt(p []byte, off int64) (int, error) {
	ra := f.File.(io.ReaderAt)
	if off >= f.at {
		return 0, errors.New("disc error")
	}
	if off+int64(len(p)) > f.at {
		n, _ := ra.ReadAt(p[:f.at-off], off)
		return n, errors.New("disc error")
	}
	return ra.ReadAt(p, off)
}

// A read error after --unpack has decoded a whole file leaves the file
// written. With a sum() it is logged and the row says unchecked; without one nothing is read.
func TestDrainErrorLeavesFileGood(t *testing.T) {
	rec := string(insttest.Packed('A')) + strings.Repeat("\x00", 100000)
	fsys := fstest.MapFS{}
	for prod, attrs := range map[string]string{"nosum": "", "sum": " sum(3497)"} {
		sw, so := insttest.Archive([2]string{"usr/" + prod + ".z", rec})
		fsys[prod] = &fstest.MapFile{Data: []byte(prod)}
		fsys[prod+".idb"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("f 0644 root sys usr/%s.z src %s.sw.base size(%d) off(%d)%s\n", prod, prod, len(rec), so[0], attrs))}
		fsys[prod+".sw"] = &fstest.MapFile{Data: sw}
	}
	var logs strings.Builder
	out, rs, res := runLog(t, Options{Unpack: true}, logging.New(&logs, logging.LevelInfo),
		openTest(t, "set", failFS{fsys, 13 + 2 + 10 + 70000}, nil))
	if res[written] != 2 || res[failed] != 0 || res[mismatch] != 0 || res[unchecked] != 1 {
		t.Errorf("counts %v, records %+v", res, rs)
	}
	for _, r := range rs {
		if want := map[string]string{"nosum": "", "sum": unchecked}[r.Product]; r.Checksum != want || r.SumWant != nil || r.SumGot != nil {
			t.Errorf("%s: %+v", r.Product, r)
		}
	}
	for _, p := range []string{"usr/nosum", "usr/sum"} {
		if b, err := os.ReadFile(filepath.Join(out, "set", p)); err != nil || string(b) != "AAAA" {
			t.Errorf("%s = %q, %v", p, b, err)
		}
	}
	if lines := strings.Split(strings.TrimSpace(logs.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usr/sum.z: checksum not checked") {
		t.Errorf("log: %q", logs.String())
	}
}

// The sums are recorded even when the write fails after the bytes were read
// in full: here the path is a directory, so the file is an error.
func TestChecksumFlaggedOnFailedWrite(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/a", "AAB"})
	idb := "d 0755 root sys usr/a src p.sw.base\n" +
		fmt.Sprintf("f 0644 root sys usr/a src p.sw.base size(3) sum(49265) off(%d)\n", so[0])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	var logs strings.Builder
	_, rs, res := runLog(t, Options{}, logging.New(&logs, logging.LevelInfo), d)
	if res[failed] != 1 || res[mismatch] != 1 || rs[1].Status != failed || rs[1].Checksum != mismatch || strings.Count(logs.String(), "WARN") != 1 {
		t.Errorf("counts %v, records %+v, log %q", res, rs, logs.String())
	}
}

func TestSummaryLineChecksumCounts(t *testing.T) {
	const base = "0 written, 0 duplicate, 0 variant, 0 planned, 0 superseded, 0 skipped, 0 errors, 0 unparsed"
	for _, c := range []struct {
		n    map[string]int
		want string
	}{
		{nil, base},
		{map[string]int{unchecked: 1}, base + ", 1 checksum unchecked"},
		{map[string]int{mismatch: 2, unchecked: 3}, base + ", 2 checksum mismatches, 3 checksum unchecked"},
	} {
		if got := summaryLine(c.n); got != c.want {
			t.Errorf("%v: %q, want %q", c.n, got, c.want)
		}
	}
}

// Run's summary line counts checksum mismatches, and leaves them out when
// there are none.
func TestSummaryCountsChecksumMismatches(t *testing.T) {
	const counts = "a: %d written, 0 duplicate, 0 variant, 0 planned, 0 superseded, 0 skipped, 0 errors, 0 unparsed%s\n"
	for _, c := range []struct {
		sums []int
		want string
	}{
		{[]int{49266}, fmt.Sprintf(counts, 1, "")},
		{[]int{49265}, fmt.Sprintf(counts, 1, ", 1 checksum mismatch")},
		{[]int{49265, 1}, fmt.Sprintf(counts, 2, ", 2 checksum mismatches")},
	} {
		sw, so := insttest.Archive([2]string{"usr/a", "AAB"}, [2]string{"usr/b", "AAB"})
		idb := ""
		for i, sum := range c.sums {
			idb += fmt.Sprintf("f 0644 root sys usr/%c src p.sw.base size(3) sum(%d) off(%d)\n", 'a'+i, sum, so[i])
		}
		cfg := configOf(t, fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}})
		cfg.InstallSets[0].Name = "a"
		var w strings.Builder
		if err := Run(context.Background(), &w, cfg, nil, t.TempDir(), Options{}); err != nil {
			t.Fatal(err)
		}
		if w.String() != c.want {
			t.Errorf("sums %v: %q, want %q", c.sums, w.String(), c.want)
		}
	}
}

// Run refuses, before writing anything, options no run can use, output
// that already exists for any selected set, and a distribution with no
// products.
func TestRunRefuses(t *testing.T) {
	good := insttest.Dist(map[string][]ent{"eoe": {{Path: "a", Sub: "eoe.sw.base", Data: "A"}}})
	cases := []struct {
		name   string
		dists  []fstest.MapFS
		opts   Options
		exists string // made in the output first
	}{
		{"subsystem pattern", []fstest.MapFS{good}, Options{Subsystems: []string{"["}}, ""},
		{"manifest only with unpack", []fstest.MapFS{good}, Options{ManifestOnly: true, Unpack: true}, ""},
		{"existing set directory", []fstest.MapFS{good, good}, Options{}, "s1"},
		{"existing manifest", []fstest.MapFS{good, good}, Options{}, "s1.jsonl"},
		{"no products", []fstest.MapFS{good, insttest.Dist(nil)}, Options{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := t.TempDir()
			want := 0
			if c.exists != "" {
				if err := os.Mkdir(filepath.Join(out, c.exists), 0o755); err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			if err := Run(context.Background(), io.Discard, configOf(t, c.dists...), nil, out, c.opts); err == nil {
				t.Error("accepted")
			}
			if ents, _ := os.ReadDir(out); len(ents) != want {
				t.Errorf("output holds %v", ents)
			}
		})
	}
}

// openLog records which files of a distribution are opened.
type openLog struct {
	fs.FS
	mu     sync.Mutex
	opened map[string]bool
}

func (o *openLog) Open(name string) (fs.File, error) {
	o.mu.Lock()
	o.opened[name] = true
	o.mu.Unlock()
	return o.FS.Open(name)
}

// A stopped extraction removes the set it began, so a rerun is not refused
// for existing output, and leaves what was already in the output directory.
func TestStoppedSetIsRemoved(t *testing.T) {
	fsys := insttest.Dist(map[string][]ent{"eoe": {
		{Mode: "0444", Path: "usr/page", Sub: "eoe.man.base", Data: "page"},
	}})
	out := t.TempDir()
	keep := filepath.Join(out, "other")
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := extractSet(ctx, "set", []dist{openTest(t, "set", fsys, nil)}, out, Options{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("extractSet = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(out, "set")); !os.IsNotExist(err) {
		t.Fatalf("set directory after the stop: %v, want it removed", err)
	}
	if _, err := os.Lstat(keep); err != nil {
		t.Fatalf("existing output: %v, want it kept", err)
	}
}

// cancelOnOpen cancels once armed and a file is opened: the stop lands while
// the last entry is being written.
type cancelOnOpen struct {
	fs.FS
	armed  bool
	cancel func()
}

func (c *cancelOnOpen) Open(name string) (fs.File, error) {
	if c.armed {
		c.cancel()
	}
	return c.FS.Open(name)
}

// A stop during the last entry still counts: the set is removed, not kept
// with a manifest.
func TestStopDuringLastEntryRemovesSet(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fsys := &cancelOnOpen{FS: insttest.Dist(map[string][]ent{"eoe": {
		{Mode: "0444", Path: "usr/page", Sub: "eoe.man.base", Data: "page"},
	}}), cancel: cancel}
	d := openTest(t, "set", fsys, nil)
	fsys.armed = true
	out := t.TempDir()
	if _, err := extractSet(ctx, "set", []dist{d}, out, Options{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("extractSet = %v, want context.Canceled", err)
	}
	for _, p := range []string{"set", "set.jsonl"} {
		if _, err := os.Lstat(filepath.Join(out, p)); !os.IsNotExist(err) {
			t.Fatalf("%s after the stop: %v, want it absent", p, err)
		}
	}
}

// An entry kept despite a garbled attribute, or split from a merged line,
// carries what was wrong in recovered, and every entry gets its own bytes.
func TestRecoveredEntryIsFlagged(t *testing.T) {
	sw, _ := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBB"}, [2]string{"usr/c", "CC"})
	for _, c := range []struct {
		idb  string
		want [3]string
	}{
		{"f 0644 root sys usr/a src p.sw.base size(3)\n" + `f 0644 root sys usr/b src p.sw.base size(4) postop("x"  y)` + "\n",
			[3]string{1: "postop( quoted value is not followed by ')'"}},
		{"f 0644 root sys usr/a src p.sw.base size(3) f 0644 root sys usr/b src p.sw.base size(4)\n",
			[3]string{0: "two entries on one line"}},
	} {
		idb := c.idb + "f 0644 root sys usr/c src p.sw.base size(2)\n"
		d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
		out, rs, res := run(t, Options{}, d)
		if res[written] != 3 || res[failed] != 0 || res[unparsed] != 0 {
			t.Fatalf("counts %v, records %+v", res, rs)
		}
		if got := [3]string{rs[0].Recovered, rs[1].Recovered, rs[2].Recovered}; got != c.want {
			t.Errorf("recovered: %q, want %q", got, c.want)
		}
		for p, want := range map[string]string{"usr/a": "AAA", "usr/b": "BBBB", "usr/c": "CC"} {
			if b, err := os.ReadFile(filepath.Join(out, "set", p)); err != nil || string(b) != want {
				t.Errorf("%s = %q, %v; want %q", p, b, err, want)
			}
		}
	}
}

// A garbled line with delhist is still removal history, not a file to write.
func TestGarbledDelhistLineIsSkipped(t *testing.T) {
	sw, _ := insttest.Archive([2]string{"usr/old", "OLD"}, [2]string{"usr/a", "AAA"})
	idb := `f 0644 root sys usr/old src delhist p.sw.base size(3) postop("x"  y)` + "\n" +
		"f 0644 root sys usr/a src p.sw.base size(3)\n"
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	out, rs, _ := run(t, Options{}, d)
	if rs[0].Status != skipped || !strings.Contains(rs[0].Recovered, "postop(") {
		t.Errorf("garbled delhist line: %+v", rs[0])
	}
	if _, err := os.Lstat(filepath.Join(out, "set", "usr/old")); err == nil {
		t.Error("a delhist path was written")
	}
	if b, err := os.ReadFile(filepath.Join(out, "set", "usr/a")); err != nil || string(b) != "AAA" {
		t.Errorf("usr/a = %q, %v", b, err)
	}
}

// A record longer than its manifest says moves every later one. Extract finds
// each by name and flags the first record found away and the file before it.
func TestRecordsFoundAwayFromTheirOffsetAreFlagged(t *testing.T) {
	files := [][2]string{{"usr/a", "AAA"}, {"usr/b", "BBBB"}, {"usr/c", "CC"}, {"usr/d", "D"}}
	_, so := insttest.Archive(files...)
	sw, _ := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBBxxxxx"}, [2]string{"usr/c", "CC"}, [2]string{"usr/d", "D"})
	idb := ""
	for i, f := range files {
		idb += fmt.Sprintf("f 0644 root sys %s src p.sw.base off(%d) size(%d)\n", f[0], so[i], len(f[1]))
	}
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	out, rs, res := run(t, Options{}, d)
	if res[written] != 4 || res[failed] != 0 {
		t.Fatalf("counts %v, records %+v", res, rs)
	}
	if rs[0].Recovered != "" || rs[3].Recovered != "" || !strings.Contains(rs[1].Recovered, "it may be cut or run on") || !strings.Contains(rs[2].Recovered, "record found 5 bytes") {
		t.Errorf("recovered: %q %q %q %q", rs[0].Recovered, rs[1].Recovered, rs[2].Recovered, rs[3].Recovered)
	}
	for _, f := range files {
		if b, err := os.ReadFile(filepath.Join(out, "set", f[0])); err != nil || string(b) != f[1] {
			t.Errorf("%s = %q, %v; want %q", f[0], b, err, f[1])
		}
	}
}

// The file whose stored length is wrong is often the one that fails to
// decode, and its row still says the next record moved.
func TestFileBeforeAShiftIsFlaggedEvenWhenItFailsToDecode(t *testing.T) {
	bad := "\x1f\x9d\x8c\xff\xff\xff" // compress(1) header, then a code beyond the table
	_, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", bad}, [2]string{"usr/c", "CC"})
	sw, _ := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", bad + "xxxxx"}, [2]string{"usr/c", "CC"})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(3)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/b src p.sw.base off(%d) size(20) cmpsize(%d)\n", so[1], len(bad)) +
		fmt.Sprintf("f 0644 root sys usr/c src p.sw.base off(%d) size(2)\n", so[2])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	_, rs, _ := run(t, Options{}, d)
	if rs[1].Status != failed || !strings.Contains(rs[1].Recovered, "it may be cut or run on") || rs[0].Recovered != "" || rs[2].Status != written {
		t.Errorf("records %+v", rs)
	}
}

// The file before a moved record is the one whose entry lies before it in the
// image, not the one opened last: with that one filtered out, nobody is blamed.
func TestShiftIsNotBlamedOnTheLastOpenedFile(t *testing.T) {
	_, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBB"}, [2]string{"usr/c", "CC"})
	sw, _ := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/b", "BBBBxxxxx"}, [2]string{"usr/c", "CC"})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(3)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/b src p.sw.skip off(%d) size(4)\n", so[1]) +
		fmt.Sprintf("f 0644 root sys usr/c src p.sw.base off(%d) size(2)\n", so[2])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	_, rs, res := run(t, Options{Subsystems: []string{"*.base"}}, d)
	if len(rs) != 2 || res[written] != 2 {
		t.Fatalf("counts %v, records %+v", res, rs)
	}
	if rs[0].Recovered != "" || !strings.Contains(rs[1].Recovered, "record found 5 bytes") {
		t.Errorf("recovered: %q %q", rs[0].Recovered, rs[1].Recovered)
	}
}

// A move is noted even when the entry's data then cannot be opened, and a
// sibling left out by a filter still keeps a stale line from taking its record.
func TestMovedEntryThatFailsToOpenIsFlagged(t *testing.T) {
	bad := "\x00\x00\x00\x00\x00\x00" // not compress(1) data
	sw, so := insttest.Archive([2]string{"usr/a", "AAA"}, [2]string{"usr/pre", "\x00\x00\x00\x00"}, [2]string{"usr/b", bad})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(3)\n", so[0]) +
		fmt.Sprintf("f 0644 root sys usr/b src p.sw.base off(%d) size(20) cmpsize(%d)\n", so[2]-4, len(bad))
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	_, rs, _ := run(t, Options{}, d)
	if rs[1].Status != failed || !strings.Contains(rs[1].Recovered, "record found 4 bytes") {
		t.Errorf("records %+v", rs)
	}
}

func TestFilteredOutSiblingStillBlocksASearch(t *testing.T) {
	sw, so := insttest.Archive([2]string{"usr/pre", "\x00\x00\x00\x00"}, [2]string{"usr/a", "AAAA"})
	idb := fmt.Sprintf("f 0644 root sys usr/a src p.sw.base off(%d) size(4)\n", so[1]-4) +
		fmt.Sprintf("f 0644 root sys usr/a src p.sw.skip off(%d) size(4)\n", so[1])
	d := openTest(t, "set", fstest.MapFS{"p": {Data: []byte("p")}, "p.idb": {Data: []byte(idb)}, "p.sw": {Data: sw}}, nil)
	out, rs, res := run(t, Options{Subsystems: []string{"*.base"}}, d)
	if len(rs) != 1 || res[failed] != 1 {
		t.Errorf("the stale line took the filtered-out sibling's record: counts %v, records %+v", res, rs)
	}
	if _, err := os.Lstat(filepath.Join(out, "set", "usr/a")); err == nil {
		t.Error("usr/a was written")
	}
}
