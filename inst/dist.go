// Package inst reads IRIX inst distributions: the products a distribution
// directory holds, each product's .idb manifest, and the installed bytes of
// every manifest entry.
//
// A product P is a manifest P.idb with at least one sibling archive image
// P.<image> (eoe.sw, eoe.man and so on). Everything is read through an
// fs.FS rooted at the distribution directory, so a directory on disk, a test
// fixture and a remote file tree all work the same way.
//
// An archive image is a 13-byte signature, the text "im001", a 7-byte
// version tag and a NUL, then records back to back. A record is a
// big-endian 16-bit name length, the install path, then the stored bytes:
// cmpsize() bytes of compress(1) output when cmpsize() is non-zero, else
// size() bytes verbatim. An entry's off() points at its record header and is
// advisory: when the record there is not the entry's, Open looks for it by name.
//
// Two compression layers can sit on an entry's bytes. Dist.Open removes the
// archive's, because the manifest says it is there. A file may also be
// installed compressed, as name.z (pack) or name.Z (compress); that layer
// belongs to the installed file, so Unwrap removes it only on request.
package inst

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/jamesbraid/instigator/unixcompress"
)

const (
	sigLen    = 13 // also the offset of the first record
	sigPrefix = "im001"
)

// Product is one product of a distribution directory.
type Product struct {
	Name    string    // the manifest's base name, such as "eoe"
	Entries []Entry   // manifest entries in file order
	Bad     []BadLine // manifest lines that did not parse
}

// Dist is an open distribution directory.
type Dist struct {
	Products []Product // sorted by name

	fsys     fs.FS
	archives map[string]*archive // by file name; failures are cached too
}

type archive struct {
	f    fs.File
	r    io.ReaderAt
	size int64
	err  error

	// shift is how far the records found so far lie from their offsets;
	// lastStart is the latest record opened, which a hit by name must follow.
	shift, lastStart  int64
	misses, ambiguous int             // searches since a record was last read: finding nothing, finding two
	read              map[recKey]bool // entries read so far
	buf               []byte          // the search window's read buffer, kept between searches
}

// recKey names an entry by its path and offset.
type recKey struct {
	path string
	off  int64
}

// A record off its offset is searched for from resyncBack before it to resyncFwd
// after; maxMisses empty or maxAmbiguous ambiguous searches in a row end the search.
const (
	resyncBack   = 4 << 10
	resyncFwd    = 256 << 10
	maxMisses    = 8
	maxAmbiguous = 64
)

// OpenDist finds the products in the root of fsys and reads their
// manifests. A .idb with no sibling archive is not a product and is
// skipped. Archives are opened later, by Open, and their files must
// implement io.ReaderAt so records are read by section, never whole.
//
// Some products list no off() at all. Their records still lie back to back
// in .idb order, so walking each image from its first record and adding
// 2+len(path)+Stored() for every file entry of that image finds them; an
// explicit off() restarts the walk. Open checks the record name, so a wrong
// walk is an error or a search by name, never the bytes of another record.
func OpenDist(fsys fs.FS) (*Dist, error) {
	names, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("inst: reading distribution directory: %w", err)
	}
	// A product P has an archive P.<image> beside P.idb. Image names have
	// no dot, which keeps product "eoe" apart from product "eoe.x".
	hasImage := map[string]bool{}
	for _, de := range names {
		i := strings.LastIndexByte(de.Name(), '.')
		if de.IsDir() || i <= 0 {
			continue
		}
		if img := de.Name()[i+1:]; img != "" && img != "idb" {
			hasImage[de.Name()[:i]] = true
		}
	}
	d := &Dist{fsys: fsys, archives: map[string]*archive{}}
	for _, de := range names {
		name := de.Name()
		prod, ok := strings.CutSuffix(name, ".idb")
		if de.IsDir() || !ok || !hasImage[prod] {
			continue
		}
		f, err := fsys.Open(name)
		if err != nil {
			return nil, fmt.Errorf("inst: %w", err)
		}
		entries, bad, err := ParseIDB(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("inst: %s: %w", name, err)
		}
		walkOffsets(entries)
		d.Products = append(d.Products, Product{Name: prod, Entries: entries, Bad: bad})
	}
	sort.Slice(d.Products, func(i, j int) bool { return d.Products[i].Name < d.Products[j].Name })
	return d, nil
}

// walkOffsets fills in the Offset of file entries listed without off().
func walkOffsets(entries []Entry) {
	next := map[string]int64{} // per image: where the next record starts
	for i := range entries {
		e := &entries[i]
		if e.Type != 'f' {
			continue
		}
		at, ok := next[e.Image()]
		if !ok {
			at = sigLen
		}
		if e.Offset < 0 {
			e.Offset = at
		}
		next[e.Image()] = -1
		if n := int64(2 + len(e.Path)); e.Offset >= 0 && e.Stored() <= math.MaxInt64-e.Offset-n {
			next[e.Image()] = e.Offset + n + e.Stored()
		}
	}
}

// Open returns the installed bytes of e, an entry of the named product,
// with the archive's own compress(1) layer removed. A missing or unreadable
// archive is an error for this entry only. Installed .z/.Z compression is
// left in place; see Unwrap.
//
// With a sum() for e, a mismatch ends the reader with a *ChecksumError, not io.EOF.
// Open and OpenAt are order-dependent (see OpenAt) and not safe for concurrent use.
func (d *Dist) Open(product string, e Entry) (io.ReadCloser, error) {
	rc, _, err := d.OpenAt(product, e)
	return rc, err
}

// OpenAt is Open that also returns how far the record lay from the manifest's
// offset; a record found elsewhere shifts the entries opened after it.
func (d *Dist) OpenAt(product string, e Entry) (io.ReadCloser, int64, error) {
	a := d.archive(product + "." + e.Image())
	if a.err != nil {
		return nil, 0, a.err
	}
	rec, moved, err := a.record(e, d.entries(product))
	if err != nil {
		return nil, 0, fmt.Errorf("inst: %s: %w", e.Path, err)
	}
	var rc io.ReadCloser = io.NopCloser(rec)
	if e.CmpSize != 0 {
		z, err := unixcompress.NewReader(rec)
		if err != nil {
			return nil, moved, fmt.Errorf("inst: %s: %w", e.Path, err)
		}
		rc = z
	}
	if want, ok := e.Sum(); ok {
		rc = &sumReader{ReadCloser: rc, path: e.Path, want: want}
	}
	return rc, moved, nil
}

// Close closes the archive files Open has used.
func (d *Dist) Close() error {
	var errs []error
	for _, a := range d.archives {
		if a.f != nil {
			errs = append(errs, a.f.Close())
		}
	}
	d.archives = map[string]*archive{}
	return errors.Join(errs...)
}

func (d *Dist) archive(name string) *archive {
	if a, ok := d.archives[name]; ok {
		return a
	}
	a := &archive{read: map[recKey]bool{}}
	d.archives[name] = a
	f, err := d.fsys.Open(name)
	if err != nil {
		a.err = fmt.Errorf("inst: archive %s: %w", name, err)
		return a
	}
	a.f = f
	st, err := f.Stat()
	ra, ok := f.(io.ReaderAt)
	var sig [sigLen]byte
	switch {
	case err != nil:
	case !ok:
		err = errors.New("the file system's files do not implement io.ReaderAt")
	case st.Size() < sigLen:
		err = fmt.Errorf("image is %d bytes, shorter than the %d-byte signature", st.Size(), sigLen)
	default:
		if _, err = ra.ReadAt(sig[:], 0); err == nil && (string(sig[:len(sigPrefix)]) != sigPrefix || sig[sigLen-1] != 0) {
			err = fmt.Errorf("bad signature % x", sig[:])
		}
	}
	if err != nil {
		a.err = fmt.Errorf("inst: archive %s: %w", name, err)
		return a
	}
	a.r, a.size = ra, st.Size()
	return a
}

// maxName bounds the name length of a record header taken as plausible.
const maxName = 1 << 10

// endsAt reports whether stored bytes from start end at next's record header, or
// with no next entry at the end of the archive or at any plausible header.
func (a *archive) endsAt(start, stored int64, next *Entry) bool {
	if stored < 0 || stored > a.size-start {
		return false
	}
	end := start + stored
	if end == a.size {
		return next == nil
	}
	name, err := a.name(end)
	if err != nil || len(name) == 0 || len(name) > maxName {
		return false
	}
	if next != nil {
		return string(name) == next.Path
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// entries returns the manifest entries of the named product, once asked for.
func (d *Dist) entries(product string) func() []Entry {
	return func() []Entry {
		for _, p := range d.Products {
			if p.Name == product {
				return p.Entries
			}
		}
		return nil
	}
}

// nextEntry returns the file entry of e's image with the smallest offset after
// e's own, or nil.
func nextEntry(entries []Entry, e Entry) *Entry {
	var next *Entry
	for i, o := range entries {
		if o.Type == 'f' && o.Image() == e.Image() && o.Offset > e.Offset && (next == nil || o.Offset < next.Offset) {
			next = &entries[i]
		}
	}
	return next
}

// pending reports whether another entry for e's path in e's image that can own a
// record has not been read yet: a hit by name might be its record, not e's.
func (a *archive) pending(entries []Entry, e Entry) bool {
	for _, o := range entries {
		if o.Type == 'f' && o.Image() == e.Image() && o.Path == e.Path && o.Offset != e.Offset && o.Offset >= 0 &&
			!slices.Contains(o.Flags, "delhist") && !a.read[recKey{o.Path, o.Offset}] {
			return true
		}
	}
	return false
}

// nameAt reads the record header at off and returns the name length it
// gives, or an error unless the name is path.
func (a *archive) nameAt(off int64, path string) (int64, error) {
	if off < sigLen {
		return 0, fmt.Errorf("no usable record offset (%d)", off)
	}
	name, err := a.name(off)
	if err == nil && string(name) != path {
		err = fmt.Errorf("record at %d is named %q, not %q", off, name, path)
	}
	return int64(len(name)), err
}

// name returns the name in the record header at off.
func (a *archive) name(off int64) ([]byte, error) {
	if off > a.size-2 {
		return nil, fmt.Errorf("record offset %d is past the end of the %d-byte archive", off, a.size)
	}
	var hdr [2]byte
	if _, err := a.r.ReadAt(hdr[:], off); err != nil {
		return nil, fmt.Errorf("reading record header at %d: %w", off, err)
	}
	nlen := int64(hdr[0])<<8 | int64(hdr[1])
	if nlen > a.size-off-2 {
		return nil, fmt.Errorf("record name at %d runs past the end of the archive", off)
	}
	name := make([]byte, nlen)
	if _, err := a.r.ReadAt(name, off+2); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading record name at %d: %w", off, err)
	}
	return name, nil
}

// find returns where e's record header starts between lo and hi, or -1; hits
// must follow the latest record opened and end at a header, and two are ambiguous.
func (a *archive) find(e Entry, lo, hi int64) (pos int64, ambiguous bool) {
	path := e.Path
	if path == "" || len(path) > 0xffff {
		return -1, false
	}
	pat := append([]byte{byte(len(path) >> 8), byte(len(path))}, path...)
	lo = max(lo, sigLen, a.lastStart+1)
	hi = min(hi, a.size)
	if want := 64<<10 + len(pat); cap(a.buf) < want {
		a.buf = make([]byte, want)
	}
	buf := a.buf[:cap(a.buf)]
	found := int64(-1)
	for pos := lo; pos+int64(len(pat)) <= hi; {
		n, err := a.r.ReadAt(buf[:min(int64(len(buf)), hi-pos)], pos)
		for from := 0; from < n; {
			i := bytes.Index(buf[from:n], pat)
			if i < 0 {
				break
			}
			at := pos + int64(from+i)
			if a.endsAt(at+2+int64(len(path)), e.Stored(), nil) {
				if found >= 0 {
					return -1, true
				}
				found = at
			}
			from += i + 1
		}
		if err != nil || n < len(pat) {
			break
		}
		pos += int64(n - len(pat) + 1)
	}
	return found, false
}

// record returns a reader over e's stored bytes once the record is named e.Path,
// and its distance from e's offset. Bounds use subtraction so huge values cannot wrap.
func (a *archive) record(e Entry, entries func() []Entry) (io.Reader, int64, error) {
	at, shift := e.Offset, a.shift
	if shift != 0 && e.Offset >= sigLen && e.Offset <= a.size {
		at += shift
	}
	nlen, err := a.nameAt(at, e.Path)
	earlier := false // an entry opened out of order, from before the move
	if err != nil && shift != 0 {
		if n, err2 := a.nameAt(e.Offset, e.Path); err2 == nil {
			nlen, err, at, earlier = n, nil, e.Offset, true
		}
	}
	// A same-path entry still unread makes any hit ambiguous: do not search.
	if err != nil && a.misses < maxMisses && a.ambiguous < maxAmbiguous && e.Offset >= sigLen && e.Offset <= a.size-2 &&
		!a.pending(entries(), e) {
		f, two := a.find(e, at-resyncBack, at+resyncFwd)
		switch {
		case two:
			a.ambiguous++
		case f < 0:
			a.misses++
		default:
			if nlen, err = a.nameAt(f, e.Path); err == nil {
				shift += f - at
				at = f
			}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	start := at + 2 + nlen
	if n := e.Stored(); n < 0 || n > a.size-start {
		return nil, 0, fmt.Errorf("%d stored bytes at %d run past the end of the %d-byte archive", n, start, a.size)
	}
	if e.SizeUnsure {
		// The length may be another attribute's: it must end at the next record.
		if !a.endsAt(start, e.Stored(), nextEntry(entries(), e)) {
			return nil, 0, fmt.Errorf("size from a damaged manifest line does not end at a record (%d stored bytes at %d)", e.Stored(), start)
		}
	}
	// Only a record that is taken ends a run of failed searches, and moves the
	// shift, unless it lies before the move.
	a.misses, a.ambiguous = 0, 0
	if !earlier {
		a.shift, a.lastStart = shift, max(a.lastStart, at)
	}
	a.read[recKey{e.Path, e.Offset}] = true
	return io.NewSectionReader(a.r, start, e.Stored()), at - e.Offset, nil
}
