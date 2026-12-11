# `kustomize` (top-level, exported)

Edits Kustomize overlay files - the image in a patch, an entry in
`commonAnnotations` - without reformatting them. Pure: no I/O, no Temporal
import, so workflow code may call it inline.

## Why it never re-encodes

Overlays live in Git and are reviewed as diffs. Decoding a file into Go values
and encoding it back re-indents it, reorders keys, drops comments and blank
lines and re-quotes scalars, so a one-line image bump becomes a whole-file diff
that hides the real change and conflicts with every concurrent edit.

The package instead parses with `gopkg.in/yaml.v3` into a `yaml.Node` tree
**only to locate** things, then splices replacement text into the original
bytes. A file that is parsed and not edited is byte-identical by construction;
an edited file differs only in the edited value or in the lines inserted.

## API

| Type | Operations |
|---|---|
| `PatchFile` (`ParsePatchFile`) | `Kind` (`JSON6902` or `StrategicMerge`), `Bytes`, `ContainerImage`, `ContainerImageAt(i)`, `SetContainerImage` |
| `Kustomization` (`ParseKustomization`) | `Bytes`, `Annotation`, `SetAnnotation` |

Where the image lives: a JSON6902 file holds it in the (last) `add`/`replace` op
at `/spec/template/spec/containers/<N>/image`; a strategic-merge file holds it
in the container named after `metadata.name`; the only-container fallback applies only when `metadata.name` is absent. A
JSON6902 file with no image op gets a `- op: add` block appended after one
blank line, indented like the existing ops. `SetAnnotation` splices an existing
value, inserts after the last entry of an existing `commonAnnotations`, or
appends a `commonAnnotations:` block (two-space indent) at the end.

## What will bite you

- **Scalar rule.** A value is written plain only if YAML reads that text back
  as exactly the same string (`1.0`, `true`, `null`, `a: b`, and anything non-string under YAML 1.1, which Kustomize follows: `yes`/`no`/`on`/`off`/`y`/`n`, `1:30`, `017`, `0b101`, `#x`, leading or
  trailing space, and the empty string all fail that test); otherwise it is
  double-quoted. Replacing an already-quoted scalar keeps its quote style: a
  double-quoted original stays double-quoted, and a single-quoted one stays
  single-quoted whenever single quotes can carry the value (no line break, no
  C0/C1 control character or DEL, no U+2028/U+2029 and no byte-order mark
  U+FEFF; `'` is doubled; anything else falls back to double quotes), so `'2026-12-08T01:44:03Z'`
  or `'1.0'` is rewritten in kind. **Since v0.7.2:** a single-quoted original
  used to keep its quotes only while the new value was also plain-valid, so a
  quoted timestamp, number or YAML 1.1 boolean came back double-quoted.
- **Positions are runes, edits are bytes.** yaml.v3 columns count characters;
  the splice converts them to byte offsets, so non-ASCII text earlier on the
  line is safe.
- **Line endings and final newline are preserved**; inserted lines use the terminator adjacent to the insertion point (the last line's for an append). `Bytes()` returns a copy.
- **`ErrUnsupported`** (test with `errors.Is`) is returned rather than risking a
  re-encode: several YAML documents in one file, block or multi-line scalars,
  flow-style ops or `commonAnnotations`, anchors or tags on the replaced value,
  a strategic-merge patch with no image or with an ambiguous container, a BOM,
  or line breaks other than LF/CRLF.
- **Duplicate keys are refused by resolved text.** A mapping with a repeated key
  is `ErrUnsupported` (Kustomize keeps the last, so editing the first would
  change nothing). Keys are compared by their scalar text, not their tag or
  quoting, so a plain `1` and a quoted `"1"` count as duplicates. YAML would
  call them different keys; refusing both is the conservative choice.
- **Merge keys and aliases.** A `<<` merge key on the root mapping (or on a
  JSON6902 operation) makes edits fail with `ErrUnsupported`, as inherited
  values would be replaced wholesale; `Annotation`/`ContainerImage` report not
  found. An alias in place of `metadata`, `metadata.name`, the pod-spec path,
  the containers sequence, a container or its name is refused rather than read
  as absent. JSON6902 `move`/`copy` ops are checked on `from` as well as `path`.
- **More refusals.** Alias-valued JSON6902 `op`/`path`/`from` (or keys); a
  `$`-prefixed strategic-merge directive (`$patch`, `$retainKeys`,
  `$setElementOrder/...`) on the container or any ancestor on its path; and an
  existing plain `commonAnnotations` key that YAML 1.1 reads as a non-string
  (`no:` is `false`), for which `Annotation` reports not found and
  `SetAnnotation` fails. A quoted key is fine.
- Every edit is re-parsed and checked to read back with the new value; if not,
  the receiver is left unchanged and an error returned.
- Tests are golden files under `kustomize/testdata/`; refresh with
  `go test ./kustomize -update` and review the diff.
