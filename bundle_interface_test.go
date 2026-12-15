package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocationRules(t *testing.T) {
	c := &Client{cwd: "/home/member", localDir: t.TempDir()}
	for _, line := range []string{"put obs:a obs:b", "get local:a local:b", "cp local:x y", "mv local:x local:y", "cp obs://bucket/a obs:b", "bundle create images obs:run", "bundle repack obs:a b", "rm local:name", "cat obs:a/" + datasetMarker, "bundle create local:dir local:bad"} {
		if _, _, e := c.route(strings.Fields(line), options{}); e == nil {
			t.Errorf("accepted %q", line)
		}
	}
	for _, line := range []string{"cp obs:old obs:new", "mv obs:x local:y", "mv local:y obs:x", "bundle create local:dir obs:run", "bundle repack obs:a obs:b", "bundle abort local:images obs:run", "put y x", "get x y"} {
		o := options{b: map[string]bool{}}
		a, _, e := c.route(strings.Fields(line), o)
		if e != nil {
			t.Fatal(line, e)
		}
		if strings.HasPrefix(line, "mv obs:") && (a[0] != "get" || a[2] != filepath.Join(c.localDir, "y") || !o.b["move-out"]) {
			t.Fatal(a)
		}
		if strings.HasPrefix(line, "mv local:") && (a[0] != "put" || a[2] != "/home/member/x" || !o.b["remove-source"]) {
			t.Fatal(a)
		}
	}
	if validAlias("obs") || validAlias("local") {
		t.Fatal("location shadowed by profile")
	}
	if got := completions(c, []string{"bundle", "create"}, ""); !slices.Equal(got, []string{"local:", "obs:"}) {
		t.Fatal(got)
	}
	if got := completions(c, []string{"bundle", "create", "local:d"}, ""); !slices.Equal(got, []string{"obs:"}) {
		t.Fatal(got)
	}
	if err := os.WriteFile(filepath.Join(c.localDir, "hello world"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := completions(c, []string{"put"}, "local:hel"); !slices.Equal(got, []string{"local:hello world"}) {
		t.Fatal(got)
	}
	if _, handled, e := c.files([]string{"abort-put", "file", "target"}, options{}); e != nil || handled {
		t.Fatal(handled, e)
	}
}
func TestStreamedTextRanges(t *testing.T) {
	long := strings.Repeat("x", 280000)
	for _, tc := range []struct{ op, in, want string }{
		{"head", "", ""}, {"tail", "a\nb\n", "b\n"}, {"tail", "a\nb", "b"}, {"tail", "a\n\n", "\n"}, {"tail", "a\n" + long + "\n", long + "\n"}, {"head", long + "\nz", long + "\n"}, {"tail", "一行", "一行"}, {"cat", "a\x00b", "a\x00b"}} {
		var buf bytes.Buffer
		e := streamText(tc.op, int64(len(tc.in)), strings.NewReader(tc.in).ReadAt, 1, &buf)
		if e != nil || buf.String() != tc.want {
			t.Fatal(tc.op, len(tc.in), e, buf.Len())
		}
	}
}
func TestBundleGenerations(t *testing.T) {
	root := "/home/member/test"
	m := dsManifest{Generation: strings.Repeat("f", 32)}
	n := dsManifest{Generation: strings.Repeat("e", 32)}
	if m.storage(root) == n.storage(root) || !hiddenDatasetPath(m.storage(root)) || !hiddenDatasetPath(publicationKey(root, 0)) || publicationKey(root, 1) <= publicationKey(root, 2) {
		t.Fatal("ambiguous generations")
	}
}
