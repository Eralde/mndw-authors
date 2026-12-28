package snapshot

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type entry struct {
	name   string
	typ    byte
	body   string
	target string
	mode   int64
}

func makeTar(t *testing.T, entries ...entry) []byte {
	t.Helper()

	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	for _, e := range entries {
		typ := e.typ

		if typ == 0 {
			typ = tar.TypeReg
		}

		mode := e.mode

		if mode == 0 {
			mode = 0o644
		}

		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: mode, Size: int64(len(e.body)), Linkname: e.target, Uid: 1000, Gid: 1000, Uname: "someone", ModTime: time.Now()}

		if typ != tar.TypeReg {
			h.Size = 0
		}

		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}

		if typ == tar.TypeReg {
			if _, err := io.WriteString(w, e.body); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

var testLimits = Limits{MaxEntries: 20, MaxBytes: 1024}

func rewrite(t *testing.T, data []byte) ([]byte, Summary, error) {
	t.Helper()

	var out bytes.Buffer

	sum, err := Rewrite(&out, bytes.NewReader(data), testLimits)

	return out.Bytes(), sum, err
}

func TestRewriteWritesTheCanonicalForm(t *testing.T) {
	in := makeTar(t,
		entry{name: "pkg/", typ: tar.TypeDir},
		entry{name: "pkg/index.js", body: "console.log(1)\n"},
		entry{name: "pkg/run.sh", body: "#!/bin/sh\n", mode: 0o751},
		entry{name: "pkg/link", typ: tar.TypeSymlink, target: "index.js"},
		entry{name: "README.md", body: "hi"},
	)

	out, sum, err := rewrite(t, in)
	if err != nil {
		t.Fatal(err)
	}

	if sum.Files != 3 || sum.Dirs != 1 || sum.Symlinks != 1 || sum.Bytes != 15+10+2 {
		t.Fatalf("summary: %+v", sum)
	}

	if !sum.HasDir("pkg") || !sum.HasDir("") || sum.HasDir("pkg/index.js") || sum.HasDir("nope") {
		t.Fatalf("lookups: %+v", sum)
	}

	r := tar.NewReader(bytes.NewReader(out))
	modes := map[string]int64{}

	for {
		h, nextErr := r.Next()

		if errors.Is(nextErr, io.EOF) {
			break
		}

		if nextErr != nil {
			t.Fatal(nextErr)
		}

		if h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" || h.ModTime.Unix() != 0 {
			t.Errorf("%s: an owner or a time survived: %+v", h.Name, h)
		}

		modes[h.Name] = h.Mode
	}

	want := map[string]int64{"pkg/": 0o755, "pkg/index.js": 0o644, "pkg/run.sh": 0o755, "pkg/link": 0o777, "README.md": 0o644}

	for name, mode := range want {
		if modes[name] != mode {
			t.Errorf("%s: want mode %o, got %o", name, mode, modes[name])
		}
	}

	again, _, err := rewrite(t, out)
	if err != nil || !bytes.Equal(again, out) {
		t.Fatalf("rewriting the canonical form must change nothing: %v", err)
	}
}

func TestRewriteIgnoresTheGlobalHeaderOfGitArchive(t *testing.T) {
	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "0123"}}); err != nil {
		t.Fatal(err)
	}

	if err := w.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}

	_, _ = w.Write([]byte("x"))
	_ = w.Close()

	if _, sum, err := rewrite(t, buf.Bytes()); err != nil || sum.Files != 1 {
		t.Fatalf("the commit comment of git archive is dropped: %+v %v", sum, err)
	}
}

func TestRewriteRefusesEveryRuleBrokenOnce(t *testing.T) {
	for _, tc := range []struct {
		why     string
		entries []entry
		want    error
	}{
		{"a hard link", []entry{{name: "a", body: "x"}, {name: "b", typ: tar.TypeLink, target: "a"}}, ErrInvalid},
		{"a character device", []entry{{name: "dev", typ: tar.TypeChar}}, ErrInvalid},
		{"a block device", []entry{{name: "dev", typ: tar.TypeBlock}}, ErrInvalid},
		{"a pipe", []entry{{name: "pipe", typ: tar.TypeFifo}}, ErrInvalid},
		{"an absolute name", []entry{{name: "/etc/passwd", body: "x"}}, ErrInvalid},
		{"a name with a dot dot part", []entry{{name: "a/../../b", body: "x"}}, ErrInvalid},
		{"a name with a dot part", []entry{{name: "a/./b", body: "x"}}, ErrInvalid},
		{"a name with an empty part", []entry{{name: "a//b", body: "x"}}, ErrInvalid},
		{"a name that is dot dot", []entry{{name: "..", typ: tar.TypeDir}}, ErrInvalid},
		{"a git folder", []entry{{name: ".git/config", body: "x"}}, ErrInvalid},
		{"a git folder in capitals", []entry{{name: "a/.GIT/hooks/post-checkout", body: "x"}}, ErrInvalid},
		{"a git folder with trailing dots", []entry{{name: ".git.../x", body: "x"}}, ErrInvalid},
		{"a node_modules folder", []entry{{name: "p/node_modules/a/index.js", body: "x"}}, ErrInvalid},
		{"a node_modules folder in capitals", []entry{{name: "p/Node_Modules/a", body: "x"}}, ErrInvalid},
		{"a node_modules folder at any depth", []entry{{name: "a/b/c/d/NODE_MODULES/x", body: "x"}}, ErrInvalid},
		{"a node_modules folder entry on its own", []entry{{name: "node_modules/", typ: tar.TypeDir}}, ErrInvalid},
		{"a node_modules file", []entry{{name: "p/node_modules", body: "x"}}, ErrInvalid},
		{"a node_modules link", []entry{{name: "p/Node_modules", typ: tar.TypeSymlink, target: "../other"}}, ErrInvalid},
		{"a line break in a name", []entry{{name: "a\nb", body: "x"}}, ErrInvalid},
		{"a terminal code in a name", []entry{{name: "a\x1b[31mb", body: "x"}}, ErrInvalid},
		{"a direction mark in a name", []entry{{name: "a\u202eb", body: "x"}}, ErrInvalid},
		{"a zero width space in a name", []entry{{name: "a\u200bb", body: "x"}}, ErrInvalid},
		{"a no-break space in a name", []entry{{name: "a\u00a0b", body: "x"}}, ErrInvalid},
		{"a backslash in a name", []entry{{name: "a\\b", body: "x"}}, ErrInvalid},
		{"bytes that are not UTF-8 in a name", []entry{{name: "a\xffb", body: "x"}}, ErrInvalid},
		{"a name used twice", []entry{{name: "a", body: "x"}, {name: "a", body: "y"}}, ErrInvalid},
		{"a file and a folder of one name", []entry{{name: "a", body: "x"}, {name: "a/", typ: tar.TypeDir}}, ErrInvalid},
		{"names that differ only in case", []entry{{name: "README", body: "x"}, {name: "readme", body: "y"}}, ErrInvalid},
		{"folders that differ only in case", []entry{{name: "Src/a", body: "x"}, {name: "src/b", body: "y"}}, ErrInvalid},
		{"names that differ only in Unicode form", []entry{{name: "caf\u00e9", body: "x"}, {name: "cafe\u0301", body: "y"}}, ErrInvalid},
		{"a file used as a folder", []entry{{name: "a", body: "x"}, {name: "a/b", body: "y"}}, ErrInvalid},
		{"a link used as a folder", []entry{{name: "a", typ: tar.TypeSymlink, target: "b"}, {name: "a/c", body: "y"}}, ErrInvalid},
		{"a link to an absolute path", []entry{{name: "l", typ: tar.TypeSymlink, target: "/etc/passwd"}}, ErrInvalid},
		{"a link out of the tree", []entry{{name: "l", typ: tar.TypeSymlink, target: "../x"}}, ErrInvalid},
		{"a link out of the tree from a folder", []entry{{name: "a/b/l", typ: tar.TypeSymlink, target: "../../../x"}}, ErrInvalid},
		{"a link with a dot dot after a name", []entry{{name: "l", typ: tar.TypeSymlink, target: "a/../../x"}}, ErrInvalid},
		{"a link to a folder that is a link up", []entry{{name: "x/d", typ: tar.TypeSymlink, target: ".."}, {name: "x/l", typ: tar.TypeSymlink, target: "d/.."}}, ErrInvalid},
		{"a link that goes up after a name", []entry{{name: "x/l", typ: tar.TypeSymlink, target: "d/.."}}, ErrInvalid},
		{"a link with an empty target", []entry{{name: "l", typ: tar.TypeSymlink}}, ErrInvalid},
		{"a link to a git folder", []entry{{name: "l", typ: tar.TypeSymlink, target: ".git/config"}}, ErrInvalid},
		{"a link target with a line break", []entry{{name: "l", typ: tar.TypeSymlink, target: "a\nb"}}, ErrInvalid},
		{"a link target with a trailing slash", []entry{{name: "l", typ: tar.TypeSymlink, target: "a/"}}, ErrInvalid},
		{"a depth over the cap", []entry{{name: strings.Repeat("d/", 70) + "f", body: "x"}}, ErrInvalid},
		{"a part over 255 bytes", []entry{{name: strings.Repeat("n", 256), body: "x"}}, ErrInvalid},
		{"too many entries", manyEntries(21), ErrTooLarge},
		{"too many bytes in one file", []entry{{name: "a", body: strings.Repeat("x", 1025)}}, ErrTooLarge},
		{"too many bytes in all", []entry{{name: "a", body: strings.Repeat("x", 600)}, {name: "b", body: strings.Repeat("x", 600)}}, ErrTooLarge},
	} {
		_, _, err := rewrite(t, makeTar(t, tc.entries...))

		if !errors.Is(err, tc.want) {
			t.Errorf("%s: want %v, got %v", tc.why, tc.want, err)
		}

		if err != nil && strings.ContainsAny(err.Error(), "\n\x1b") {
			t.Errorf("%s: an error must not echo a name: %q", tc.why, err)
		}
	}
}

func manyEntries(n int) []entry {
	list := make([]entry, 0, n)

	for i := range n {
		list = append(list, entry{name: "f" + strings.Repeat("a", i), body: "x"})
	}

	return list
}

func TestRewriteAcceptsWhatARealPluginHas(t *testing.T) {
	_, _, err := rewrite(t, makeTar(t,
		entry{name: "a/b/link", typ: tar.TypeSymlink, target: "../../README.md"},
		entry{name: "a/b/dangling", typ: tar.TypeSymlink, target: "missing"},
		entry{name: "README.md", body: "x"},
		entry{name: "docs/Файл.md", body: "x"},
		entry{name: "a b/c d.txt", body: "x"},
		entry{name: ".github/workflows/ci.yml", body: "x"},
		entry{name: ".gitignore", body: "x"},
		entry{name: "node_modules.txt", body: "x"},
	))
	if err != nil {
		t.Fatalf("ordinary sources must pass: %v", err)
	}
}

func TestRewriteSeparatesABrokenTarFromARuleBroken(t *testing.T) {
	good := makeTar(t, entry{name: "a", body: strings.Repeat("x", 600)})

	for _, tc := range []struct {
		why  string
		data []byte
	}{
		{"a tar cut in a file", good[:700]},
		{"a tar cut in a header", good[:300]},
		{"bytes that are not a tar", bytes.Repeat([]byte("not a tar "), 100)},
	} {
		if _, _, err := rewrite(t, tc.data); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: want a malformed tar, got %v", tc.why, err)
		}
	}
}

func TestRewriteStopsReadingAfterItsAllowance(t *testing.T) {
	// Entries that carry huge extended headers cost no entry count and no file bytes, only input.
	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	for i := range 4 {
		h := &tar.Header{
			Name:       "f" + strings.Repeat("a", i),
			Typeflag:   tar.TypeReg,
			Mode:       0o644,
			PAXRecords: map[string]string{"comment": strings.Repeat("x", 600_000)},
		}

		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}

	_ = w.Close()

	if _, _, err := rewrite(t, buf.Bytes()); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a stream over its allowance must be cut: %v", err)
	}
}

func TestRewriteRefusesBadLimits(t *testing.T) {
	if _, err := Rewrite(nil, bytes.NewReader(nil), Limits{}); err == nil {
		t.Fatal("limits are required")
	}
}
