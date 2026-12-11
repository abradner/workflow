package kustomize_test

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/abradner/workflow/kustomize"
)

var update = flag.Bool("update", false, "rewrite the *.golden files from current output")

const newImage = "registry.example.com/demo:2.0.0-def67890"

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return data
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

// Every fixture parses and comes back byte-identical.
func TestRoundTripIsByteIdentical(t *testing.T) {
	files, err := filepath.Glob("testdata/*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			require.NoError(t, err)
			if strings.HasPrefix(filepath.Base(f), "kust_") {
				k, err := kustomize.ParseKustomization(data)
				require.NoError(t, err)
				assert.Equal(t, data, k.Bytes())
			} else {
				p, err := kustomize.ParsePatchFile(data)
				require.NoError(t, err)
				assert.Equal(t, data, p.Bytes())
			}
		})
	}
}

func TestSetContainerImageGolden(t *testing.T) {
	kinds := map[string]kustomize.PatchKind{"json6902": kustomize.JSON6902, "strategic": kustomize.StrategicMerge}
	files, err := filepath.Glob("testdata/*.yaml")
	require.NoError(t, err)
	for _, f := range files {
		base := filepath.Base(f)
		prefix, _, _ := strings.Cut(base, "_")
		kind, ok := kinds[prefix]
		if !ok {
			continue
		}
		t.Run(base, func(t *testing.T) {
			p, err := kustomize.ParsePatchFile(readFixture(t, base))
			require.NoError(t, err)
			assert.Equal(t, kind, p.Kind())
			original := p.Bytes()

			require.NoError(t, p.SetContainerImage(newImage))
			got, ok := p.ContainerImage()
			assert.True(t, ok)
			assert.Equal(t, newImage, got)
			checkGolden(t, base, p.Bytes())

			// The edit is idempotent and touches nothing else.
			again := append([]byte(nil), p.Bytes()...)
			require.NoError(t, p.SetContainerImage(newImage))
			assert.Equal(t, again, p.Bytes())
			assert.NotEqual(t, original, p.Bytes())
		})
	}
}

// Quote style survives; the image text elsewhere in the file is never touched.
func TestSetContainerImageTouchesOnlyTheTarget(t *testing.T) {
	const old = "registry.example.com/demo:1.0.0-abc12345"
	for _, f := range []string{"json6902_plain.yaml", "strategic_sidecar_first.yaml"} {
		t.Run(f, func(t *testing.T) {
			orig := readFixture(t, f)
			p, err := kustomize.ParsePatchFile(orig)
			require.NoError(t, err)
			require.NoError(t, p.SetContainerImage(newImage))
			assert.Equal(t, bytes.Count(orig, []byte(old))-1, bytes.Count(p.Bytes(), []byte(old)))
			assert.Equal(t, 1, bytes.Count(p.Bytes(), []byte(newImage)))
		})
	}

	p, err := kustomize.ParsePatchFile(readFixture(t, "json6902_double_quoted.yaml"))
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage(newImage))
	assert.Contains(t, string(p.Bytes()), `value: "`+newImage+`"`)

	p, err = kustomize.ParsePatchFile(readFixture(t, "json6902_single_quoted.yaml"))
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage(newImage))
	assert.Contains(t, string(p.Bytes()), `value: '`+newImage+`'`)
}

func TestContainerImage(t *testing.T) {
	for file, want := range map[string]string{
		"json6902_plain.yaml":          "registry.example.com/demo:1.0.0-abc12345",
		"json6902_double_quoted.yaml":  "registry.example.com/demo:1.0.0-abc12345",
		"json6902_single_quoted.yaml":  "registry.example.com/demo:1.0.0-abc12345",
		"strategic_sidecar_first.yaml": "registry.example.com/demo:1.0.0-abc12345",
		"strategic_single.yaml":        "registry.example.com/demo:1.0.0-abc12345",
	} {
		p, err := kustomize.ParsePatchFile(readFixture(t, file))
		require.NoError(t, err, file)
		got, ok := p.ContainerImage()
		assert.True(t, ok, file)
		assert.Equal(t, want, got, file)
	}
	p, err := kustomize.ParsePatchFile(readFixture(t, "json6902_no_image.yaml"))
	require.NoError(t, err)
	_, ok := p.ContainerImage()
	assert.False(t, ok)
}

func TestContainerImageAtIndex(t *testing.T) {
	p, err := kustomize.ParsePatchFile([]byte("- op: replace\n  path: /spec/template/spec/containers/1/image\n  value: acme/app:1\n"))
	require.NoError(t, err)
	_, ok := p.ContainerImage()
	assert.False(t, ok)
	got, ok := p.ContainerImageAt(1)
	assert.True(t, ok)
	assert.Equal(t, "acme/app:1", got)
}

func TestUnsupportedInputs(t *testing.T) {
	t.Run("multi-document patch", func(t *testing.T) {
		_, err := kustomize.ParsePatchFile([]byte("- op: add\n  path: /a\n  value: 1\n---\n- op: add\n  path: /b\n  value: 2\n"))
		assert.ErrorIs(t, err, kustomize.ErrUnsupported)
	})
	t.Run("multi-document kustomization", func(t *testing.T) {
		_, err := kustomize.ParseKustomization([]byte("a: 1\n---\nb: 2\n"))
		assert.ErrorIs(t, err, kustomize.ErrUnsupported)
	})
	t.Run("strategic merge without an image", func(t *testing.T) {
		p, err := kustomize.ParsePatchFile([]byte("metadata:\n  name: demo-app\nspec:\n  replicas: 2\n"))
		require.NoError(t, err)
		assert.ErrorIs(t, p.SetContainerImage("acme/app:1"), kustomize.ErrUnsupported)
	})
	t.Run("strategic merge with ambiguous containers", func(t *testing.T) {
		src := "metadata:\n  name: demo-app\nspec:\n  template:\n    spec:\n      containers:\n        - name: a\n          image: acme/a:1\n        - name: b\n          image: acme/b:1\n"
		p, err := kustomize.ParsePatchFile([]byte(src))
		require.NoError(t, err)
		_, ok := p.ContainerImage()
		assert.False(t, ok)
		assert.ErrorIs(t, p.SetContainerImage("acme/app:1"), kustomize.ErrUnsupported)
	})
	t.Run("block scalar image", func(t *testing.T) {
		p, err := kustomize.ParsePatchFile([]byte("- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: >-\n    acme/app:1\n"))
		require.NoError(t, err)
		assert.ErrorIs(t, p.SetContainerImage("acme/app:2"), kustomize.ErrUnsupported)
	})
	t.Run("flow-style op", func(t *testing.T) {
		p, err := kustomize.ParsePatchFile([]byte("- {op: replace, path: /spec/template/spec/containers/0/image, value: acme/app:1}\n"))
		require.NoError(t, err)
		assert.ErrorIs(t, p.SetContainerImage("acme/app:2"), kustomize.ErrUnsupported)
	})
	t.Run("failed edit leaves the file unchanged", func(t *testing.T) {
		src := []byte("- {op: replace, path: /spec/template/spec/containers/0/image, value: acme/app:1}\n")
		p, err := kustomize.ParsePatchFile(src)
		require.NoError(t, err)
		_ = p.SetContainerImage("acme/app:2")
		assert.Equal(t, src, p.Bytes())
	})
	t.Run("scalar root", func(t *testing.T) {
		_, err := kustomize.ParsePatchFile([]byte("just text\n"))
		assert.ErrorIs(t, err, kustomize.ErrUnsupported)
	})
	t.Run("commonAnnotations in flow style", func(t *testing.T) {
		_, err := kustomize.ParseKustomization([]byte("commonAnnotations: {a: b}\n"))
		assert.ErrorIs(t, err, kustomize.ErrUnsupported)
	})
}

func TestSetAnnotationGolden(t *testing.T) {
	cases := []struct {
		fixture, key, value string
	}{
		{"kust_existing.yaml", "deploy/revision", "def67890"},
		{"kust_existing.yaml", "deploy/at", "2026-01-01 10:00"},
		{"kust_insert.yaml", "deploy/revision", "def67890"},
		{"kust_insert.yaml", "tier", "api"},
		{"kust_none.yaml", "deploy/revision", "def67890"},
		{"kust_none_no_newline.yaml", "deploy/revision", "1.0"},
		{"kust_crlf.yaml", "deploy/revision", "def67890"},
		{"kust_insert_no_newline.yaml", "deploy/revision", "def67890"},
		// Quote style survives a value plain YAML could not carry.
		{"kust_styles.yaml", "deploy/at", "2026-12-08T01:44:03Z"},
		{"kust_styles.yaml", "deploy/note", "2026-12-08T01:44:03Z"},
		{"kust_styles.yaml", "deploy/plain", "2026-12-08T01:44:03Z"},
		{"kust_styles.yaml", "deploy/tier", "it's"},
	}
	for _, c := range cases {
		name := strings.TrimSuffix(c.fixture, ".yaml") + "__" + strings.NewReplacer("/", "_").Replace(c.key) + ".yaml"
		t.Run(name, func(t *testing.T) {
			k, err := kustomize.ParseKustomization(readFixture(t, c.fixture))
			require.NoError(t, err)
			require.NoError(t, k.SetAnnotation(c.key, c.value))
			got, ok := k.Annotation(c.key)
			assert.True(t, ok)
			assert.Equal(t, c.value, got)
			checkGolden(t, name, k.Bytes())
		})
	}
}

// A non-ASCII key earlier on the line must not shift the splice: yaml.v3
// columns count runes, the splice needs bytes.
func TestNonASCIIOffsets(t *testing.T) {
	src := "commonAnnotations:\n  ключ: значение\n  über: wert\n"
	k, err := kustomize.ParseKustomization([]byte(src))
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("ключ", "новое"))
	require.NoError(t, k.SetAnnotation("über", "neu"))
	assert.Equal(t, "commonAnnotations:\n  ключ: новое\n  über: neu\n", string(k.Bytes()))
}

func TestAnnotationLookup(t *testing.T) {
	k, err := kustomize.ParseKustomization(readFixture(t, "kust_existing.yaml"))
	require.NoError(t, err)
	v, ok := k.Annotation("deploy/by")
	assert.True(t, ok)
	assert.Equal(t, "tool", v)
	_, ok = k.Annotation("missing")
	assert.False(t, ok)
}

func TestWriteScalarRoundTrips(t *testing.T) {
	awkward := []string{
		"1.0", "true", "yes", "on", "~", "null", "0x1F", "010", "2026-01-01",
		"a: b", "#x", "-x", "*a", "&a", "!x", "%x", "@x", "`x", "{a", "[a",
		"'q'", `"q"`, " lead", "trail ", "é", "", "a b", "yes", "0b101", "017", "1:30", "n",
		"a #b", "a\nb", "a\tb", "\u0085", "x\u2028y", "back\\slash", "- a", "? a", "|", ">", "=", "<<", "plain",
		"registry.example.com/demo:1.0.0-abc12345", "it's",
	}
	styles := map[string]yaml.Style{"plain": 0, "single": kustomize.SingleQuoted, "double": kustomize.DoubleQuoted}
	for _, s := range awkward {
		for name, style := range styles {
			out := kustomize.WriteScalar(s, style)
			var m map[string]any
			require.NoError(t, yaml.Unmarshal([]byte("v: "+out), &m), "%q as %s -> %s", s, name, out)
			assert.Equal(t, s, m["v"], "%q as %s -> %s", s, name, out)
		}
	}
}

func TestWriteScalarChoosesPlainOrQuoted(t *testing.T) {
	for in, want := range map[string]string{
		"registry.example.com/demo:1.0.0-abc12345": "registry.example.com/demo:1.0.0-abc12345",
		"é":        "é",
		"a b":      "a b",
		"1.0":      `"1.0"`,
		"true":     `"true"`,
		"":         `""`,
		" x":       `" x"`,
		"a\nb":     `"a\nb"`,
		"x\u0085y": `"x\u0085y"`,
	} {
		assert.Equal(t, want, kustomize.WriteScalar(in, 0), in)
	}
	// Quote style is kept only while the value stays plain-valid.
	assert.Equal(t, `'acme/app:1'`, kustomize.WriteScalar("acme/app:1", kustomize.SingleQuoted))
	assert.Equal(t, `'it''s'`, kustomize.WriteScalar("it's", kustomize.SingleQuoted))
	assert.Equal(t, `"acme/app:1"`, kustomize.WriteScalar("acme/app:1", kustomize.DoubleQuoted))
	assert.Equal(t, `'1.0'`, kustomize.WriteScalar("1.0", kustomize.SingleQuoted))
}

// A single-quoted original stays single-quoted whenever single quotes can
// carry the value, including values that could not be written plain; only a
// line break or control character forces double quotes. A double-quoted
// original stays double-quoted; a plain one is quoted (double) only if needed.
func TestWriteScalarKeepsQuoteStyle(t *testing.T) {
	cases := []struct{ in, plain, single, double string }{
		{"acme/app:1", "acme/app:1", `'acme/app:1'`, `"acme/app:1"`},
		{"2026-12-08T01:44:03Z", `"2026-12-08T01:44:03Z"`, `'2026-12-08T01:44:03Z'`, `"2026-12-08T01:44:03Z"`},
		{"2026-01-01", `"2026-01-01"`, `'2026-01-01'`, `"2026-01-01"`},
		{"yes", `"yes"`, `'yes'`, `"yes"`},
		{"Off", `"Off"`, `'Off'`, `"Off"`},
		{"true", `"true"`, `'true'`, `"true"`},
		{"~", `"~"`, `'~'`, `"~"`},
		{"1.0", `"1.0"`, `'1.0'`, `"1.0"`},
		{"017", `"017"`, `'017'`, `"017"`},
		{"1:30", `"1:30"`, `'1:30'`, `"1:30"`},
		{"#x", `"#x"`, `'#x'`, `"#x"`},
		{"*a", `"*a"`, `'*a'`, `"*a"`},
		{"- a", `"- a"`, `'- a'`, `"- a"`},
		{"a: b", `"a: b"`, `'a: b'`, `"a: b"`},
		{"'q'", `"'q'"`, `'''q'''`, `"'q'"`},
		{`"q"`, `"\"q\""`, `'"q"'`, `"\"q\""`},
		{" lead", `" lead"`, `' lead'`, `" lead"`},
		{"", `""`, `''`, `""`},
		{`back\slash`, `back\slash`, `'back\slash'`, `"back\\slash"`},
		{"é", "é", `'é'`, `"é"`},
		// Single quotes cannot carry these: fall back to double quotes.
		{"a\nb", `"a\nb"`, `"a\nb"`, `"a\nb"`},
		{"a\rb", `"a\rb"`, `"a\rb"`, `"a\rb"`},
		{"a\x01b", `"a\u0001b"`, `"a\u0001b"`, `"a\u0001b"`},
		{"x\u0085y", `"x\u0085y"`, `"x\u0085y"`, `"x\u0085y"`},
		{"x\u2028y", `"x\u2028y"`, `"x\u2028y"`, `"x\u2028y"`},
	}
	for _, c := range cases {
		assert.Equal(t, c.plain, kustomize.WriteScalar(c.in, 0), "plain %q", c.in)
		assert.Equal(t, c.single, kustomize.WriteScalar(c.in, kustomize.SingleQuoted), "single %q", c.in)
		assert.Equal(t, c.double, kustomize.WriteScalar(c.in, kustomize.DoubleQuoted), "double %q", c.in)
	}
}

// Both splice paths keep a single-quoted original's style, and nothing but
// the edited value changes.
func TestSingleQuotedStyleSurvivesBothSetters(t *testing.T) {
	src := readFixture(t, "kust_styles.yaml")
	k, err := kustomize.ParseKustomization(src)
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("deploy/at", "2026-12-08T01:44:03Z"))
	assert.Equal(t,
		strings.Replace(string(src), "'2026-01-01T00:00:00Z'", "'2026-12-08T01:44:03Z'", 1),
		string(k.Bytes()))

	src = readFixture(t, "json6902_single_quoted.yaml")
	p, err := kustomize.ParsePatchFile(src)
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage("1.0"))
	assert.Equal(t,
		strings.Replace(string(src), "'registry.example.com/demo:1.0.0-abc12345'", "'1.0'", 1),
		string(p.Bytes()))
}

func TestDuplicateKeysRefused(t *testing.T) {
	_, err := kustomize.ParseKustomization([]byte("commonAnnotations:\n  k: old\n  k: new\n"))
	assert.ErrorIs(t, err, kustomize.ErrUnsupported)
	_, err = kustomize.ParsePatchFile([]byte("- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n  value: acme/a:2\n"))
	assert.ErrorIs(t, err, kustomize.ErrUnsupported)
}

func TestYAML11ScalarsAreQuoted(t *testing.T) {
	for _, s := range []string{
		"yes", "Yes", "NO", "no", "on", "Off", "y", "N", "Y", "n", "~", "Null", "TRUE",
		"1:30", "190:20:30", "0b101", "017", "0x1F", "1_000", ".5", "1e3", ".inf", "-.Inf", ".NaN", "+12",
	} {
		assert.Equal(t, `"`+s+`"`, kustomize.WriteScalar(s, 0), s)
	}
	for _, s := range []string{"1.0.0", "yes-we-can", "v1", "10:30pm", "acme/app:1", "0.1.2-rc1"} {
		assert.Equal(t, s, kustomize.WriteScalar(s, 0), s)
	}
}

func TestStrategicNameMismatchRefusedEvenWithOneContainer(t *testing.T) {
	src := "metadata:\n  name: demo-app\nspec:\n  template:\n    spec:\n      containers:\n        - name: istio-proxy\n          image: acme/proxy:1\n"
	p, err := kustomize.ParsePatchFile([]byte(src))
	require.NoError(t, err)
	_, ok := p.ContainerImage()
	assert.False(t, ok)
	assert.ErrorIs(t, p.SetContainerImage("acme/app:1"), kustomize.ErrUnsupported)
}

func TestAnchorsRefused(t *testing.T) {
	k, err := kustomize.ParseKustomization([]byte("commonAnnotations: &a\n  k: v\nother: *a\n"))
	require.NoError(t, err)
	assert.ErrorIs(t, k.SetAnnotation("k", "w"), kustomize.ErrUnsupported)
	assert.ErrorIs(t, k.SetAnnotation("new", "w"), kustomize.ErrUnsupported)

	p, err := kustomize.ParsePatchFile([]byte("- &op\n  op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n"))
	require.NoError(t, err)
	assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)

	src := "metadata:\n  name: demo-app\nspec:\n  template:\n    spec:\n      containers:\n        - &c\n          name: demo-app\n          image: acme/a:1\n"
	p, err = kustomize.ParsePatchFile([]byte(src))
	require.NoError(t, err)
	assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)
}

func TestJSON6902ContainerShapingOpsRefused(t *testing.T) {
	img := "- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n"
	for _, extra := range []string{
		"- op: add\n  path: /spec/template/spec/containers/0\n  value: {name: x, image: y}\n",
		"- op: remove\n  path: /spec/template/spec/containers/0\n",
		"- op: add\n  path: /spec/template/spec/containers\n  value: []\n",
		"- op: replace\n  path: /spec/template/spec\n  value: {}\n",
		"- op: remove\n  path: /spec/template/spec/containers/0/image\n",
		"- op: remove\n  path: /spec/template/spec/containers/1\n",
	} {
		p, err := kustomize.ParsePatchFile([]byte(img + extra))
		require.NoError(t, err)
		_, ok := p.ContainerImage()
		assert.False(t, ok, extra)
		assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported, extra)
	}
	// Ordinary child ops are fine.
	p, err := kustomize.ParsePatchFile([]byte(img + "- op: add\n  path: /spec/template/spec/containers/0/args\n  value: [x]\n- op: add\n  path: /spec/template/spec/containers/-\n  value: {name: x}\n"))
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage("acme/a:2"))
}

func TestBytesAreCopied(t *testing.T) {
	in := []byte("commonAnnotations:\n  k: v\n")
	k, err := kustomize.ParseKustomization(in)
	require.NoError(t, err)
	in[len(in)-2] = 'X'
	assert.Equal(t, "commonAnnotations:\n  k: v\n", string(k.Bytes()))
	k.Bytes()[len(in)-2] = 'Y'
	assert.Equal(t, "commonAnnotations:\n  k: v\n", string(k.Bytes()))

	pin := []byte("- op: add\n  path: /a\n  value: 1\n")
	p, err := kustomize.ParsePatchFile(pin)
	require.NoError(t, err)
	pin[0] = 'X'
	p.Bytes()[0] = 'Y'
	assert.Equal(t, "- op: add\n  path: /a\n  value: 1\n", string(p.Bytes()))
}

func TestMixedLineEndingsUseAdjacentOne(t *testing.T) {
	k, err := kustomize.ParseKustomization([]byte("kind: K\ncommonAnnotations:\r\n  team: demo\r\nnamespace: x\n"))
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("a", "b"))
	assert.Equal(t, "kind: K\ncommonAnnotations:\r\n  team: demo\r\n  a: b\r\nnamespace: x\n", string(k.Bytes()))

	k, err = kustomize.ParseKustomization([]byte("kind: K\nx: 1\ny: 2\r\n"))
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("a", "b"))
	assert.Equal(t, "kind: K\nx: 1\ny: 2\r\ncommonAnnotations:\r\n  a: b\r\n", string(k.Bytes()))

	k, err = kustomize.ParseKustomization([]byte("kind: K\r\nx: 1\ny: 2\n"))
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("a", "b"))
	assert.Equal(t, "kind: K\r\nx: 1\ny: 2\ncommonAnnotations:\n  a: b\n", string(k.Bytes()))
}

// A root merge key means commonAnnotations (or a patch field) may be
// inherited, so an appended or spliced block would replace it wholesale.
func TestRootMergeKeyRefused(t *testing.T) {
	k, err := kustomize.ParseKustomization([]byte("base: &b\n  commonAnnotations:\n    a: b\n"))
	require.NoError(t, err)
	require.NoError(t, k.SetAnnotation("x", "y"), "ordinary file with an anchor-free root still works")

	src := "<<: {commonAnnotations: {inherited: v}}\nresources: []\n"
	k, err = kustomize.ParseKustomization([]byte(src))
	require.NoError(t, err)
	_, ok := k.Annotation("inherited")
	assert.False(t, ok)
	assert.ErrorIs(t, k.SetAnnotation("k", "v"), kustomize.ErrUnsupported)
	assert.Equal(t, src, string(k.Bytes()))

	p, err := kustomize.ParsePatchFile([]byte("<<: {spec: {}}\nmetadata:\n  name: demo-app\nspec:\n  template:\n    spec:\n      containers:\n        - name: demo-app\n          image: acme/a:1\n"))
	require.NoError(t, err)
	_, ok = p.ContainerImage()
	assert.False(t, ok)
	assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)

	p, err = kustomize.ParsePatchFile([]byte("- <<: {path: /spec/template/spec/containers/0/image}\n  op: replace\n  value: acme/a:1\n"))
	require.NoError(t, err)
	assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)
}

// An alias where a selector should be must be refused, not read as absent: it
// would bypass the name-mismatch rule and could edit a sidecar.
func TestAliasSelectorsRefused(t *testing.T) {
	tail := "spec:\n  template:\n    spec:\n      containers:\n"
	for name, src := range map[string]string{
		"metadata alias":   "x: &m\n  name: demo-app\nmetadata: *m\n" + tail + "        - name: istio-proxy\n          image: acme/p:1\n",
		"name alias":       "x: &n demo-app\nmetadata:\n  name: *n\n" + tail + "        - name: istio-proxy\n          image: acme/p:1\n",
		"containers alias": "x: &c\n  - name: istio-proxy\n    image: acme/p:1\nmetadata:\n  name: demo-app\nspec:\n  template:\n    spec:\n      containers: *c\n",
		"container name":   "x: &n demo-app\nmetadata:\n  name: demo-app\n" + tail + "        - name: *n\n          image: acme/p:1\n",
		"container elem":   "x: &e\n  name: istio-proxy\n  image: acme/p:1\nmetadata:\n  name: demo-app\n" + tail + "        - *e\n",
	} {
		t.Run(name, func(t *testing.T) {
			p, err := kustomize.ParsePatchFile([]byte(src))
			require.NoError(t, err)
			_, ok := p.ContainerImage()
			assert.False(t, ok)
			assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)
		})
	}
}

// move and copy name a second location in `from`; either end can reshape the
// containers, and a remove of the sequence or an element is the same hazard.
func TestJSON6902FromAndRemoveRefused(t *testing.T) {
	img := "- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n"
	for _, extra := range []string{
		"- op: move\n  from: /spec/template/spec/containers\n  path: /spec/template/spec/other\n",
		"- op: move\n  from: /spec/template/spec/containers/0\n  path: /spec/template/spec/other\n",
		"- op: copy\n  from: /spec/template/spec/containers/0\n  path: /spec/template/spec/containers/1\n",
		"- op: move\n  from: /spec/template/spec\n  path: /spec/other\n",
		"- op: move\n  from: /spec/template/spec/containers/0/image\n  path: /spec/template/spec/containers/0/foo\n",
		"- op: copy\n  from: /spec/template/spec/containers/0/image\n  path: /metadata/annotations/img\n",
		"- op: remove\n  path: /spec/template/spec/containers\n",
		"- op: remove\n  path: /spec/template/spec/containers/0\n",
		"- op: remove\n  path: /spec\n",
	} {
		p, err := kustomize.ParsePatchFile([]byte(img + extra))
		require.NoError(t, err)
		_, ok := p.ContainerImage()
		assert.False(t, ok, extra)
		assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported, extra)
	}
	// Unrelated moves and copies stay supported.
	p, err := kustomize.ParsePatchFile([]byte(img + "- op: move\n  from: /metadata/labels/a\n  path: /metadata/labels/b\n- op: copy\n  from: /spec/template/spec/containers/0/args\n  path: /spec/template/spec/containers/0/command\n"))
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage("acme/a:2"))
}

// The appended op is `add`: valid whether or not the base container already
// has an image member (JSON6902 replace fails on a missing member).
func TestAppendedImageOpIsAdd(t *testing.T) {
	p, err := kustomize.ParsePatchFile(readFixture(t, "json6902_no_image.yaml"))
	require.NoError(t, err)
	before := string(p.Bytes())
	require.NoError(t, p.SetContainerImage(newImage))
	added := strings.TrimPrefix(string(p.Bytes()), before)
	assert.Contains(t, added, "- op: add\n")
	assert.NotContains(t, added, "replace")
}

// Pins the documented behaviour: duplicate detection compares the resolved
// scalar text, so a plain 1 and a quoted "1" count as the same key and are
// refused (conservatively: YAML would call them different keys).
func TestDuplicateKeysCompareResolvedText(t *testing.T) {
	for _, src := range []string{
		"commonAnnotations:\n  1: a\n  \"1\": b\n",
		"commonAnnotations:\n  k: a\n  'k': b\n",
	} {
		_, err := kustomize.ParseKustomization([]byte(src))
		assert.ErrorIs(t, err, kustomize.ErrUnsupported, src)
	}
}

// An alias where op, path, from or a key should be is read by its anchor name,
// not the pointer it resolves to, so ordering checks would be wrong.
func TestJSON6902AliasSelectorsRefused(t *testing.T) {
	for name, src := range map[string]string{
		"path alias": "- op: replace\n  path: &p /spec/template/spec/containers/0/image\n  value: acme/a:1\n- op: replace\n  path: *p\n  value: acme/a:2\n",
		"op alias":   "- op: &o replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n- op: *o\n  path: /metadata/x\n  value: 1\n",
		"from alias": "- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n- op: move\n  from: *f\n  path: /metadata/y\nx: &f /spec/template/spec/containers\n",
		"key alias":  "- op: replace\n  path: /spec/template/spec/containers/0/image\n  value: acme/a:1\n- *k : add\n  path: /metadata/x\n",
	} {
		t.Run(name, func(t *testing.T) {
			p, err := kustomize.ParsePatchFile([]byte(src))
			if err != nil {
				return // refused at parse is also fine
			}
			_, ok := p.ContainerImage()
			assert.False(t, ok)
			assert.ErrorIs(t, p.SetContainerImage("acme/a:9"), kustomize.ErrUnsupported)
		})
	}
}

// Kustomize reads YAML 1.1: a plain `no:` key is the boolean false, so the
// annotation it names is "false", not "no".
func TestYAML11PlainExistingKeyRefused(t *testing.T) {
	src := "commonAnnotations:\n  no: old\n  ok: fine\n"
	k, err := kustomize.ParseKustomization([]byte(src))
	require.NoError(t, err)
	_, found := k.Annotation("no")
	assert.False(t, found)
	assert.ErrorIs(t, k.SetAnnotation("no", "new"), kustomize.ErrUnsupported)
	assert.Equal(t, src, string(k.Bytes()))
	// Other keys, and a quoted key of the same text, are unaffected.
	require.NoError(t, k.SetAnnotation("ok", "better"))
	q, err := kustomize.ParseKustomization([]byte("commonAnnotations:\n  \"no\": old\n"))
	require.NoError(t, err)
	require.NoError(t, q.SetAnnotation("no", "new"))
	v, found := q.Annotation("no")
	assert.True(t, found)
	assert.Equal(t, "new", v)
}

// A strategic-merge directive on the path to the container may make Kustomize
// discard or reorder the edited image, so those patches are refused.
func TestStrategicMergeDirectivesRefused(t *testing.T) {
	mk := func(rootX, specX, tmplX, tspecX, contX string) string {
		return "metadata:\n  name: demo-app\n" + rootX +
			"spec:\n" + specX + "  template:\n" + tmplX + "    spec:\n" + tspecX +
			"      containers:\n        - name: demo-app\n" + contX + "          image: acme/a:1\n"
	}
	for name, src := range map[string]string{
		"container $patch":    mk("", "", "", "", "          $patch: delete\n"),
		"container retain":    mk("", "", "", "", "          $retainKeys:\n            - image\n"),
		"root $patch":         mk("$patch: replace\n", "", "", "", ""),
		"spec $patch":         mk("", "  $patch: replace\n", "", "", ""),
		"template directive":  mk("", "", "    $patch: replace\n", "", ""),
		"podspec elem order":  mk("", "", "", "      $setElementOrder/containers:\n        - name: demo-app\n", ""),
		"podspec delete list": mk("", "", "", "      $deleteFromPrimitiveList/finalizers:\n        - x\n", ""),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := kustomize.ParsePatchFile([]byte(src))
			require.NoError(t, err)
			_, ok := p.ContainerImage()
			assert.False(t, ok)
			assert.ErrorIs(t, p.SetContainerImage("acme/a:2"), kustomize.ErrUnsupported)
		})
	}
	// An unrelated ordinary patch still edits.
	p, err := kustomize.ParsePatchFile([]byte(mk("", "", "", "", "          args: [x]\n")))
	require.NoError(t, err)
	require.NoError(t, p.SetContainerImage("acme/a:2"))
}

// YAML 1.1 resolution is case-sensitive: `nO` is a string, `No` is false.
func TestYAML11ExistingKeyResolutionIsCaseSensitive(t *testing.T) {
	k, err := kustomize.ParseKustomization([]byte("commonAnnotations:\n  nO: old\n"))
	require.NoError(t, err)
	v, found := k.Annotation("nO")
	assert.True(t, found)
	assert.Equal(t, "old", v)
	require.NoError(t, k.SetAnnotation("nO", "new"))
	assert.Equal(t, "commonAnnotations:\n  nO: new\n", string(k.Bytes()))

	for _, key := range []string{"NO", "No", "no", "Yes", "ON", "oFF"[:0] + "Off", "Null", "~", "1:30", "Y"} {
		k, err := kustomize.ParseKustomization([]byte("commonAnnotations:\n  " + key + ": old\n"))
		require.NoError(t, err, key)
		_, found := k.Annotation(key)
		assert.False(t, found, key)
		assert.ErrorIs(t, k.SetAnnotation(key, "new"), kustomize.ErrUnsupported, key)
	}
}
