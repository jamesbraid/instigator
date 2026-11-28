package inst

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Entry is one .idb manifest line:
//
//	type mode owner group dest source [tail...]
//
// The tail mixes key(value) attributes (off, size, cmpsize, symval, mach,
// config, ...), bare flag words such as needrqs or delhist, and the
// subsystem name (product.image.name). A value in double quotes, such as a
// shell command in exitop("..."), runs to the closing quote and may contain
// ')'.
type Entry struct {
	Type      byte   // f d l b c p s, or X (no data; meaning unconfirmed)
	Mode      uint32 // parsed from octal
	Owner     string
	Group     string
	Path      string // install path, without the quotes a path with spaces is written in
	Source    string // build-tree source path, likewise
	Subsystem string // product.image.subsystem

	// Offset is where the entry's archive record starts: off(), or for a
	// file without one the offset OpenDist finds by walking the image.
	// It is -1 when there is no record.
	Offset  int64
	Size    int64  // size(), the installed length
	CmpSize int64  // cmpsize(): non-zero when the archive compress(1)ed the record, its stored length
	Symlink string // symval(), a link's target
	Mach    string // mach(), the machines the entry is for

	Attrs map[string]string // every key(value) attribute, the above included
	Flags []string          // bare words other than the subsystem

	// Recovered says what was wrong with a line that was read anyway.
	Recovered string
	// SizeUnsure marks a line kept despite garbled attributes: its size() may
	// not be its own, so Open checks where the bytes end.
	SizeUnsure bool
}

// BadLine is a non-blank, non-comment line that could not be parsed.
type BadLine struct {
	Line   int    // 1-based line number
	Text   string // the line, without its line terminator
	Reason string
}

// Image returns the image holding the entry's record, the middle word of
// its subsystem ("eoe.man.base" is stored in eoe.man), or "sw" for a
// subsystem naming none.
func (e Entry) Image() string {
	if parts := strings.Split(e.Subsystem, "."); len(parts) > 2 {
		return parts[1]
	}
	return "sw"
}

// Stored returns the length of the entry's record data: cmpsize() when
// non-zero, else size().
func (e Entry) Stored() int64 {
	if e.CmpSize != 0 {
		return e.CmpSize
	}
	return e.Size
}

// ParseIDB reads a manifest whose lines end in LF or CRLF. A single-line file
// (no LF, or only a final one) ends its lines at bare CRs when each looks like
// an entry or comment. Blank and '#' lines are ignored; any other line that
// does not parse, including a non-decimal off(), size() or cmpsize(), is a
// BadLine. The error is non-nil only for a read failure. A damaged file line
// that can still be read is kept, with Recovered set.
func ParseIDB(r io.Reader) ([]Entry, []BadLine, error) {
	var entries []Entry
	var bad []BadLine
	br := bufio.NewReader(r)
	for n, first := 1, true; ; first = false {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return entries, bad, err
		}
		lines := []string{strings.TrimRight(line, "\r\n")}
		if _, perr := br.Peek(1); first && errors.Is(perr, io.EOF) {
			lines = crLines(lines[0])
		}
		for _, text := range lines {
			// A line that lost its terminator holds the next line's entry,
			// but not an unbounded number of them.
			for kept := 0; text != ""; kept++ {
				e, reason, rest := parseLine(text)
				own := text // a bad line holds its own entry's text, not the later ones'
				if rest != "" {
					trim := strings.TrimSpace(text)
					own = trim[:len(trim)-len(rest)]
				}
				if kept == maxLineEntries {
					bad = append(bad, BadLine{Line: n, Text: own, Reason: fmt.Sprintf("more than %d entries on one line", maxLineEntries)})
					break
				}
				if reason != "" {
					bad = append(bad, BadLine{Line: n, Text: own, Reason: reason})
				} else if e != nil {
					if rest != "" {
						e.Recovered = strings.TrimPrefix(e.Recovered+"; two entries on one line", "; ")
					}
					entries = append(entries, *e)
				}
				text = rest
			}
			n++
		}
		if err != nil {
			return entries, bad, nil
		}
	}
}

// crLines splits text at bare CRs, but only if every line looks like an entry or
// comment; a stray CR inside one line leaves it whole.
func crLines(text string) []string {
	lines := strings.Split(text, "\r")
	for _, l := range lines {
		l = strings.TrimLeft(l, " \t")
		if l != "" && l[0] != '#' && (len(l) < 2 || !strings.Contains("fdlbcpsX", l[:1]) || l[1] != ' ' && l[1] != '\t') {
			return []string{text}
		}
	}
	return lines
}

// maxLineEntries is how many entries ParseIDB takes from one line; more is damage.
const maxLineEntries = 64

// parseLine returns (nil, "", "") for lines to skip. rest is the text from the
// start of a further entry on the line, if any.
func parseLine(text string) (*Entry, string, string) {
	trim := strings.TrimSpace(text)
	if trim == "" || trim[0] == '#' {
		return nil, "", ""
	}
	f, tail := splitHead(trim)
	if len(f) < 6 {
		return nil, fmt.Sprintf("want at least 6 fields, got %d", len(f)), ""
	}
	if len(f[0]) != 1 || !strings.Contains("fdlbcpsX", f[0]) {
		return nil, fmt.Sprintf("unknown entry type %q", f[0]), tail[findEntryStart(tail, 0):]
	}
	mode, err := strconv.ParseUint(f[1], 8, 32)
	if err != nil {
		return nil, fmt.Sprintf("bad octal mode %q", f[1]), tail[findEntryStart(tail, 0):]
	}
	e := &Entry{
		Type: f[0][0], Mode: uint32(mode),
		Owner: f[2], Group: f[3], Path: f[4], Source: f[5],
		Offset: -1, Attrs: map[string]string{},
	}
	var words []string
	// Later entries on the line are read even if this one is lost.
	garbled, next, ok := scanTail(tail, e.Attrs, &words)
	rest := tail[next:]
	if garbled != "" && (e.Type != 'f' || !ok) {
		return nil, garbled, rest
	}
	for _, n := range []struct {
		key string
		dst *int64
	}{{"off", &e.Offset}, {"size", &e.Size}, {"cmpsize", &e.CmpSize}} {
		v, ok := e.Attrs[n.key]
		if !ok {
			continue
		}
		var err error
		if *n.dst, err = strconv.ParseInt(v, 10, 64); err != nil || strings.Trim(v, "0123456789") != "" {
			return nil, fmt.Sprintf("%s(%s) is not a decimal number", n.key, v), rest
		}
	}
	e.Symlink, e.Mach = e.Attrs["symval"], e.Attrs["mach"]
	if garbled != "" {
		// No size, no record length to walk past.
		if _, ok := e.Attrs["size"]; !ok {
			return nil, garbled, rest
		}
		if e.Subsystem, e.Flags = salvageSubsystem(words); e.Subsystem == "" {
			return nil, garbled, rest
		}
		e.Recovered, e.SizeUnsure = garbled, true
		return e, "", rest
	}
	e.Subsystem, e.Flags = splitSubsystem(words)
	return e, "", rest
}

// entryStart reports whether s starts a manifest entry: type letter, octal mode,
// plain owner and group, two paths, then a subsystem or attribute in headLook words.
func entryStart(s string) bool {
	var w [6]string
	for n := range w {
		var ok bool
		if w[n], s, ok = nextField(s); !ok {
			return false
		}
		if n == 0 && (len(w[0]) != 1 || !strings.Contains("fdlbcpsX", w[0])) {
			return false
		}
	}
	if len(w[1]) < 3 || len(w[1]) > 4 || strings.Trim(w[1], "01234567") != "" ||
		strings.ContainsAny(w[2]+w[3], "()\"'/") {
		return false
	}
	for look := 0; look < headLook; look++ {
		var x string
		var ok bool
		if x, s, ok = nextField(s); !ok {
			return false
		}
		if isSubsystemName(x) || startsAttr(x) {
			return true
		}
	}
	return false
}

// nextField returns the first whitespace-separated word of s and what
// follows it.
func nextField(s string) (word, rest string, ok bool) {
	s = strings.TrimLeft(s, space)
	if s == "" {
		return "", "", false
	}
	j := strings.IndexAny(s, space)
	if j < 0 {
		j = len(s)
	}
	return s[:j], s[j:], true
}

// startsAttr reports whether w begins a key(value) attribute.
func startsAttr(w string) bool {
	i := 0
	for i < len(w) && isWord(w[i]) {
		i++
	}
	return i > 0 && i < len(w) && w[i] == '('
}

// salvageSubsystem returns the last of the words outside the damage shaped like
// product.image.name, as splitSubsystem does, and the flag-shaped ones left.
func salvageSubsystem(words []string) (string, []string) {
	for i := len(words) - 1; i >= 0; i-- {
		if !isSubsystemName(words[i]) {
			continue
		}
		var flags []string
		for j, w := range words {
			if j != i && isFlag(w) {
				flags = append(flags, w)
			}
		}
		return words[i], flags
	}
	return "", nil
}

// isFlag reports whether w reads as a bare flag word such as delhist.
func isFlag(w string) bool {
	for i := 0; i < len(w); i++ {
		if !isWord(w[i]) || i == 0 && w[0] >= '0' && w[0] <= '9' {
			return false
		}
	}
	return w != ""
}

// isSubsystemName reports whether w is shaped like product.image.name.
func isSubsystemName(w string) bool {
	parts := strings.Split(w, ".")
	ok := len(parts) >= 3
	for _, p := range parts {
		ok = ok && p != "" && strings.Trim(p, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_+-") == ""
	}
	return ok
}

// maxLenientWork bounds the bytes a lenient scan may spend on unreadable values.
const maxLenientWork = 1 << 20

// headLook is how many words past the source field entryStart reads.
const headLook = 64

// splitHead returns the first six fields of a line and the text after them.
// A double-quoted field loses its quotes; an unclosed quote or "" does not.
func splitHead(line string) ([]string, string) {
	var f []string
	for len(f) < 6 {
		line = strings.TrimLeft(line, space)
		if line == "" {
			break
		}
		n := strings.IndexAny(line, space)
		if n < 0 {
			n = len(line)
		}
		if line[0] == '"' {
			if q := strings.IndexByte(line[1:], '"'); q > 0 {
				if e := q + 2; e == len(line) || strings.IndexByte(space, line[e]) >= 0 {
					f, line = append(f, line[1:e-1]), line[e:]
					continue
				}
			}
		}
		f, line = append(f, line[:n]), line[n:]
	}
	return f, line
}

// closingParen returns the index of the ')' ending an attribute value, or -1.
// A ')' in single quotes, as in nekoware's exitop('( ... )'), does not end it.
func closingParen(s string) int {
	dq := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && s[i+1] == '\'':
			i++
		case c == '"':
			dq = !dq
		case c == '\'' && !dq && (i == 0 || !isWord(s[i-1])):
			if k := quoteEnd(s[i+1:]); k >= 0 {
				i += k + 1
			}
		case c == ')':
			return i
		}
	}
	return -1
}

// quoteEnd returns the index of the quote closing s, or -1 unless the text
// before it has balanced parentheses.
func quoteEnd(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if depth == 0 {
				return i
			}
			return -1
		case '(':
			depth++
		case ')':
			if depth--; depth < 0 {
				return -1
			}
		}
	}
	return -1
}

// scanTail splits the tail into key(value) attributes and bare words. A
// value runs to the first ')' outside single quotes and may contain spaces.
// A value that starts with '"' runs to the next '"', which must be followed
// by ')'; the quotes are kept. A repeated key keeps its last value. It
// returns the first reason the tail cannot be split, if any. A bad value is
// skipped (ok false past maxLenientWork); next is where a further entry starts.
func scanTail(tail string, attrs map[string]string, words *[]string) (first string, next int, ok bool) {
	work := 0
	set := func(k, v string) {
		if _, have := attrs[k]; have && first != "" && (k == "size" || k == "cmpsize" || k == "off") {
			return // past the damage, the first size stands
		}
		attrs[k] = v
	}
	for i := 0; i < len(tail); {
		if isSpace(tail[i]) {
			i++
			continue
		}
		j := i
		for j < len(tail) && isWord(tail[j]) {
			j++
		}
		if j > i && j+1 < len(tail) && tail[j] == '(' && tail[j+1] == '"' {
			q := strings.IndexByte(tail[j+2:], '"')
			end := j + 2 + q + 1 // just past the closing quote
			reason := ""
			switch {
			case q < 0:
				reason = fmt.Sprintf("%s( has an unterminated quoted value", tail[i:j])
				work += len(tail) - j
			case end >= len(tail) || tail[end] != ')':
				reason = fmt.Sprintf("%s( quoted value is not followed by ')'", tail[i:j])
				work += q
			}
			if reason == "" {
				set(tail[i:j], tail[j+1:end])
				i = end + 1
				continue
			}
			if first == "" {
				first = reason
			}
			// The damaged value, and whatever touches it, is not read.
			if q < 0 {
				return first, findEntryStart(tail, j), work <= maxLenientWork
			}
			for i = end; i < len(tail) && !isSpace(tail[i]); i++ {
			}
			if work > maxLenientWork {
				return first, findEntryStart(tail, i), false
			}
			continue
		}
		if j > i && j < len(tail) && tail[j] == '(' {
			if end := closingParen(tail[j+1:]); end >= 0 {
				set(tail[i:j], tail[j+1:j+1+end])
				i = j + end + 2
				continue
			}
			if work += len(tail) - j; first != "" && work > maxLenientWork {
				return first, findEntryStart(tail, i), false
			}
		}
		if entryStart(tail[i:]) {
			return first, i, true
		}
		k := i
		for k < len(tail) && !isSpace(tail[k]) {
			k++
		}
		*words = append(*words, tail[i:k])
		i = k
	}
	return first, len(tail), true
}

// findEntryStart returns where the first entry starting at or after from begins in
// tail, or len(tail).
func findEntryStart(tail string, from int) int {
	for i := from; i < len(tail); {
		if isSpace(tail[i]) {
			i++
		} else if entryStart(tail[i:]) {
			return i
		} else {
			for i < len(tail) && !isSpace(tail[i]) {
				i++
			}
		}
	}
	return len(tail)
}

// space is what separates the words of a manifest line.
const space = " \t\v\f\r"

func isSpace(c byte) bool { return strings.IndexByte(space, c) >= 0 }

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// splitSubsystem picks the subsystem out of the non-attribute tail words and
// returns the rest as flags.
//
// Vendor build tooling disagrees on where the subsystem goes: some products
// put it right after the source path, before the attributes; others put the
// attributes first and the subsystem last, sometimes after a bare flag word
// like needrqs. A fixed position, or the first non-attribute word, misreads
// one of those orderings. A subsystem name is always dotted
// (product.image.name) and no flag or attribute is, so the last dotted word
// is the subsystem. A plain product name with no dot falls back to the first
// word, which is then not reported as a flag.
func splitSubsystem(words []string) (string, []string) {
	idx := -1
	for i := len(words) - 1; i >= 0; i-- {
		if strings.Contains(words[i], ".") {
			idx = i
			break
		}
	}
	if idx < 0 {
		if len(words) == 0 {
			return "", nil
		}
		idx = 0
	}
	var flags []string
	for i, w := range words {
		if i != idx {
			flags = append(flags, w)
		}
	}
	return words[idx], flags
}
