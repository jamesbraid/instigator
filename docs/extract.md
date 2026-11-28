# Extracting installed files

`instigator extract` reads IRIX software distributions and writes the files
they would install to a host directory. It also writes a JSON Lines manifest
with the source, status, and metadata of each entry. Use it to inspect files
or extract manual pages without running an IRIX installation.

For example:

```sh
./instigator extract --path usr/share/catman disc.image out/
```

This writes `out/disc/` and `out/disc.jsonl`. The source image stays
read-only. When the files span several discs, use a configured install set
(see [Sets and layers](configuration.md#sets-and-layers)).

## Sources and install order

The command accepts images or directories directly, or a YAML configuration:

```sh
./instigator extract [--path PATH]... [--subsystem GLOB]... [--unpack | --manifest-only] [--dist DIR] [--name NAME] <image|dir>... <outdir>
./instigator extract [--set NAME]... [--path PATH]... [--subsystem GLOB]... [--unpack | --manifest-only] <config.yaml> <outdir>
```

When you pass images or directories directly, they form the layers of one
install set in the order given. Files at the same path must agree. Use a
configuration file to resolve collisions between layers.

`--dist` names the distribution directory in every source: `dist` by default,
or `.` for the source root, as in an unpacked tardist. `--name` sets the
output name, which defaults to the first source's name without its extension.

A single `.yaml` or `.yml` source is treated as a configuration file. It can
be a full server config or contain only `install_sets:`. `--set` picks sets by
name. By default, all sets are extracted. Sets use the same merge rules as the
server. The extraction-only `after` field names sets to extract first. `serve`
ignores it:

```yaml
install_sets:
  - name: base
    layers: [...]            # the base release's discs
  - name: overlay
    after: [base]            # transitive. Unknown names and cycles are refused
    layers: [...]            # the overlay release's discs
```

Extracting `overlay` writes the base sets in order, then the overlay. If a
later set ships the same product, it replaces the whole earlier product. For
other shared install paths, the later set wins. Replaced entries are marked
`superseded` and their data is never read.

If one set installs a directory and a later set installs a file or link at
that path, the later entry is an `error`. Extraction approximates the
installed files. It does not run `inst`. Files that an overlay retires without
reinstalling remain in the output.

## Filters and compression

- `--path PATH` keeps only entries at or under the install path `PATH`,
  matched by whole components: `usr/include` keeps `usr/include/stdio.h` but
  not `usr/include2`. Repeat it for several.
- `--subsystem GLOB` keeps only entries whose subsystem matches the shell
  pattern `GLOB` (Go's `path.Match`), such as `*.man.*` for every manual
  page subsystem. Repeat it for several. With `--path` too, an entry must
  pass both. Entries left out are neither listed nor read.
- `--unpack` also removes compression on the installed file itself: a `.z`
  name holding pack data or a `.Z` name holding compress data loses its
  suffix, and links to it follow (`man/b.z -> a.z` becomes `man/b -> a`). The
  archive's own compression is always removed.
- `--manifest-only` writes only `<outdir>/<set>.jsonl`, planned from the
  `.idb` files without opening any archive. Entries that would be extracted
  have status `planned` and no `path`, `sha256` or `target`. Whether one
  would be written, a duplicate, a variant or an error needs its data.
  Filters and `after` sets apply as usual. It cannot be combined with
  `--unpack`.

## Output and manifest

Files keep their `.idb` permission bits plus owner access. Nothing is chowned.
Device, socket and type `X` entries, and `delhist` entries (paths an older
release installed), are recorded but not created. The manifest has one JSON
object per entry, in product then `.idb` order, with empty fields omitted:

| Field | Meaning |
| --- | --- |
| `path` | where the entry was written, relative to `<set>/` |
| `installPath` | the path as written in the `.idb`, without the quotes around a path with spaces |
| `type`, `mode`, `owner`, `group` | from the `.idb` |
| `product`, `subsystem` | owning product and subsystem |
| `layer` | source layer holding a file's archive, or else the product's `.idb` |
| `set` | the install set that supplied the entry |
| `sha256` | digest of the bytes written |
| `symlink`, `target` | link target as in the `.idb`, and as created |
| `mach` | the `mach()` attribute |
| `status` | `written`, `duplicate`, `variant`, `planned`, `superseded`, `skipped`, `error` or `unparsed` |
| `checksum` | `mismatch` when the bytes read disagree with the `.idb`'s `sum()`, `unchecked` when the rest of the record could not be read to check it |
| `sumWant`, `sumGot` | with `checksum`, the `.idb`'s `sum()` and the sum of the bytes read, before `--unpack` |
| `recovered` | what was wrong with the `.idb` or archive at this entry that extract worked around; texts are joined with `; ` |
| `error` | the reason, with the line number for `unparsed` |

A path installed again with the same content is a `duplicate`. Anything else,
such as a per-machine copy, is a `variant` written beside it as
`<path>.<mach>`, or `<path>.<first 8 hex digits of its sha256>` when it has no
`mach` or that name would exceed 255 bytes. An entry that cannot be extracted,
for example because its archive's disc is not in the set, is an `error`. The
run carries on and exits non-zero. Existing output is never overwritten.

Extract compares each file's `sum()` with the BSD 16-bit checksum (what
`sum -r` prints) of its installed bytes, taken after the archive's own
compression is removed and before `--unpack`. A file that disagrees is still
written, because shipped manifests are sometimes wrong. Its record carries
`checksum`, `sumWant` and `sumGot` beside its normal status, the run logs one
warning for it, and the set's summary line ends with `N checksum mismatches`
(`1 checksum mismatch` for one). A file whose sum could not be checked, because
reading the rest of its record failed after `--unpack` had decoded it, is still
written, marked `unchecked`, and counted as `N checksum unchecked`. Neither
changes the exit status.
Only files whose bytes the run reads are checked, not `planned`,
`superseded` or `skipped` entries. A `sum()` that is not a number below 65536
is ignored.

A shipped `.idb` can be damaged in ways that still leave an entry's record
findable. Extract reads such an entry and says so in `recovered`. A file line
whose quoted attribute is garbled, such as a `postop()` whose value was
duplicated and cut, is kept when its `size()` and its subsystem can be read
around the damage; the text names the attribute. The damaged value is skipped
to its closing quote, or to the end of the line when it has none, and the
subsystem and flag words, such as `delhist`, are read from what lies outside
it. Without a size and a subsystem, the line is
`unparsed`, and with no `off()` fields every later record is then read one
place early. Such a line's `size()` may not be its own, so its bytes are
returned only if they end at the next entry's record, or, when no entry
follows, at the end of the image or at a record header.

A line that lost its terminator and holds two entries is read as both; the
first entry's `recovered` says `two entries on one line`, after any damage it
names. Of more than 64 entries on one line the first 64 are read, and one
`unparsed` row holding the 65th entry's text stands for the rest. A line whose
own damage cannot be read, or whose type or mode is bad, still lets the entries
after it on the line be read.

An entry's `off()` is advisory. When the record at it (or where walking the
image puts it) is not the entry's own, extract looks for the record's header,
its name length and install path, from 4 KiB before to 256 KiB after, and
carries the distance found over to the entries it reads next. Some images hold
a few bytes more than their manifests say for one file, which moves every later
record. A hit counts only when it lies after the latest record read, its stored
bytes end at the end of the image or at a plausible record header, no other
place fits, and no other entry of the image for the same path is still unread.
A path listed once per machine therefore gets no search while a sibling line is
unread, and a sibling whose record is missing leaves the others as errors, not
as another entry's bytes. A `delhist` sibling owns no record and does not count;
one left out by `--subsystem`, `--path` or an overlay does, since its record is real. After 8 searches in a row find nothing, or 64 find
more than one place, extract stops searching that image until a record is read
at its offset. `recovered` says `record found N bytes from where the manifest
places it` on the first record found away from its offset, and, if it was read,
on the entry before it in the image that the record after it is that far away,
so it may be cut or run on. An entry whose record is not found is an `error`, as before.
