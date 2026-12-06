package servers

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// write writes content as the file name in dir, and returns its path.
func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRead guards the servers of a well-formed file: in name order, each with its name, its address
// as written and its bundle directory, whatever the spelling of the file (table headers, an inline
// table, a quoted name, CRLF line ends, a byte order mark), a relative bundle joined to the
// directory of the file as given (a relative path, a symbolic link not resolved), an absolute one
// kept.
func TestRead(t *testing.T) {
	dir := t.TempDir()
	expected := func(base string) []Server {
		return []Server{
			{"a-1", "[::1]:7281", "/etc/rat/a"},
			{"b", "host:1", filepath.Join(base, "bundles/b")},
			{"c_2", "10.0.0.1:7281", filepath.Join(base, "c")},
		}
	}
	for _, tc := range []struct {
		name, content string
	}{
		{"table headers", "# the servers\n[servers.c_2]\naddress = \"10.0.0.1:7281\"\nbundle = \"c\"\n\n" +
			"[servers.b]\naddress = 'host:1'\nbundle = \"bundles/b\"\n[servers.a-1]\nbundle = \"/etc/rat/a\"\naddress = \"[::1]:7281\"\n"},
		{"inline tables", "servers = { b = { address = \"host:1\", bundle = \"bundles/b\" }, " +
			"c_2 = { address = \"10.0.0.1:7281\", bundle = \"c\" }, a-1 = { address = \"[::1]:7281\", bundle = \"/etc/rat/a\" } }\n"},
		{"quoted names, dotted keys", "[servers]\n\"b\".address = \"host:1\"\n\"b\".bundle = \"bundles/b\"\n" +
			"'c_2' = { address = \"10.0.0.1:7281\", bundle = \"c\" }\n[servers.\"a-1\"]\naddress = \"[::1]:7281\"\nbundle = \"/etc/rat/a\"\n"},
		{"CRLF and a byte order mark", "\xef\xbb\xbf[servers.b]\r\naddress = \"host:1\"\r\nbundle = \"bundles/b\"\r\n" +
			"[servers.c_2]\r\naddress = \"10.0.0.1:7281\"\r\nbundle = \"c\"\r\n[servers.a-1]\r\naddress = \"[::1]:7281\"\r\nbundle = \"/etc/rat/a\"\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := write(t, dir, "servers.toml", tc.content)
			if list, err := Read(path); err != nil || !slices.Equal(list, expected(dir)) {
				t.Errorf("expected %+v, got %+v, %v", expected(dir), list, err)
			}
		})
	}
	content := "[servers.c_2]\naddress = \"10.0.0.1:7281\"\nbundle = \"c\"\n[servers.b]\naddress = \"host:1\"\nbundle = \"bundles/b\"\n" +
		"[servers.a-1]\naddress = \"[::1]:7281\"\nbundle = \"/etc/rat/a\"\n"
	t.Run("relative path", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(dir, "conf"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "conf"), "servers.toml", content)
		t.Chdir(dir)
		if list, err := Read("conf/servers.toml"); err != nil || !slices.Equal(list, expected("conf")) {
			t.Errorf("expected %+v, got %+v, %v", expected("conf"), list, err)
		}
	})
	t.Run("symbolic link", func(t *testing.T) {
		target := write(t, t.TempDir(), "servers.toml", content)
		link := filepath.Join(dir, "link.toml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if list, err := Read(link); err != nil || !slices.Equal(list, expected(dir)) {
			t.Errorf("expected %+v, got %+v, %v", expected(dir), list, err)
		}
	})
}

// wrongFiles are files that are not well-formed, by the name of their case: the content of the
// file, or a function making it in dir and returning its path.
var wrongFiles = []struct {
	name    string
	content string
	make    func(t *testing.T, dir string) string
}{
	{name: "missing file", make: func(_ *testing.T, dir string) string { return filepath.Join(dir, "missing.toml") }},
	{name: "unreadable file", make: func(t *testing.T, dir string) string {
		path := write(t, dir, "unreadable.toml", "[servers.a]\naddress = \"a:1\"\nbundle = \"b\"\n")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("the file is readable whatever its permissions (root)")
		}
		return path
	}},
	{name: "directory", make: func(t *testing.T, dir string) string {
		path := filepath.Join(dir, "directory.toml")
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}},
	{name: "not UTF-8", content: "[servers.a]\naddress = \"a:1\"\nbundle = \"b\xff\"\n"},
	{name: "syntax error", content: "[servers.a]\naddress = a:1\nbundle = \"b\"\n"},
	{name: "empty file", content: ""},
	{name: "comments only", content: "# no server\n"},
	{name: "no server", content: "[servers]\n"},
	{name: "servers a number", content: "servers = 1\n"},
	{name: "servers an array of tables", content: "[[servers]]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "another top-level key", content: "timeout = 3\n[servers.a]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "server not a table", content: "[servers]\na = \"a:1\"\n"},
	{name: "key adress", content: "[servers.a]\nadress = \"a:1\"\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "key Address", content: "[servers.a]\nAddress = \"a:1\"\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "a sub-table", content: "[servers.a]\naddress = \"a:1\"\nbundle = \"b\"\n[servers.a.more]\nx = 1\n"},
	{name: "address missing", content: "[servers.a]\nbundle = \"b\"\n"},
	{name: "bundle missing", content: "[servers.a]\naddress = \"a:1\"\n"},
	{name: "address not a string", content: "[servers.a]\naddress = 7281\nbundle = \"b\"\n"},
	{name: "bundle not a string", content: "[servers.a]\naddress = \"a:1\"\nbundle = [\"b\"]\n"},
	{name: "bundle empty", content: "[servers.a]\naddress = \"a:1\"\nbundle = \"\"\n"},
	{name: "address refused", content: "[servers.a]\naddress = \"a\"\nbundle = \"b\"\n"},
	{name: "name with a space", content: "[servers.\"a b\"]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "name with a dot", content: "[servers.\"a.b\"]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "empty name", content: "[servers.\"\"]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "name of 33 characters", content: "[servers." + strings.Repeat("a", 33) + "]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "server defined twice", content: "[servers.a]\naddress = \"a:1\"\nbundle = \"b\"\n[servers.a]\naddress = \"a:1\"\nbundle = \"b\"\n"},
	{name: "key defined twice", content: "[servers.a]\naddress = \"a:1\"\naddress = \"a:1\"\nbundle = \"b\"\n"},
}

// readWrong reads the file of each case of wrongFiles, in a directory of the test, and hands its
// path, the servers and the error to check.
func readWrong(t *testing.T, check func(t *testing.T, path string, list []Server, err error)) {
	dir := t.TempDir()
	for _, tc := range wrongFiles {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			if tc.make != nil {
				path = tc.make(t, dir)
			} else {
				path = write(t, dir, strings.ReplaceAll(tc.name, " ", "-")+".toml", tc.content)
			}
			list, err := Read(path)
			check(t, path, list, err)
		})
	}
}

// TestReadWrong guards that a file that is not well-formed is refused whole: no server, and an
// error wrapping a sentinel of the package, whatever is wrong (reading it, its syntax, its
// content): a typo must not silently drop a machine.
func TestReadWrong(t *testing.T) {
	readWrong(t, func(t *testing.T, _ string, list []Server, err error) {
		if list != nil || !(errors.Is(err, ErrRead) || errors.Is(err, ErrSyntax) || errors.Is(err, ErrContent)) {
			t.Errorf("expected no server and an error of the package, got %+v, %v", list, err)
		}
	})
}

// TestReadWrongPath guards that the error of a file refused holds its path as given: the admin
// knows which file to fix.
func TestReadWrongPath(t *testing.T) {
	readWrong(t, func(t *testing.T, path string, _ []Server, err error) {
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("expected an error holding %s, got %v", path, err)
		}
	})
}

// TestReadSyntaxLine guards that a file the TOML library refuses is told with the line of the
// fault, as the library reports it.
func TestReadSyntaxLine(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		content string
		line    string
	}{
		{"[servers.a]\naddress = \"a:1\"\nbundle = b\n", "line 3"},
		{"# a\n# b\n# c\n# d\n[servers.a]\naddress = \"a:1\"\naddress = \"a:1\"\n", "line 7"},
		{"[servers.a]\nbundle = \"\xff\"\n", "line 2"},
	} {
		_, err := Read(write(t, dir, "servers.toml", tc.content))
		if !errors.Is(err, ErrSyntax) || !strings.Contains(err.Error(), tc.line+" ") && !strings.Contains(err.Error(), tc.line+":") {
			t.Errorf("%q: expected a syntax error at %s, got %v", tc.content, tc.line, err)
		}
	}
}

// TestReadFirstFault guards that a file decoded but whose servers are at fault is told with the
// name of the server and the key of the first fault, servers looked at in name order and, in a
// server, its value, its other keys in byte order, then address and bundle: the same file tells
// the same fault on every run.
func TestReadFirstFault(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		content string
		parts   []string
	}{
		{"[servers.b]\naddress = 1\n[servers.a]\naddress = \"a:1\"\nbundle = \"\"\n", []string{`server "a"`, `"bundle"`}},
		{"[servers]\nb = 1\na = 2\n", []string{`server "a"`, "not a table"}},
		{"[servers.a]\nzz = 1\nAddress = 2\nbundle = 3\n", []string{`server "a"`, `"Address"`}},
		{"[servers.a]\nbundle = 3\n", []string{`server "a"`, `"address"`, "missing"}},
		{"[servers.a]\naddress = 1\nbundle = 3\n", []string{`server "a"`, `"address"`, "not a string"}},
		{"[servers.a]\naddress = \"a\"\nbundle = 3\n", []string{`server "a"`, `"address"`, "expected HOST:PORT"}},
		{"[servers.a]\naddress = \"a:1\"\n", []string{`server "a"`, `"bundle"`, "missing"}},
		{"[servers.a]\naddress = \"a:1\"\nbundle = 3\n", []string{`server "a"`, `"bundle"`, "not a string"}},
		{"[servers.\"a b\"]\naddress = 1\n", []string{`server "a b"`}},
	} {
		_, err := Read(write(t, dir, "servers.toml", tc.content))
		for _, part := range tc.parts {
			if !errors.Is(err, ErrContent) || !strings.Contains(err.Error(), part) {
				t.Errorf("%q: expected an error holding %s, got %v", tc.content, part, err)
			}
		}
	}
}

// TestReadMissingBundles guards that the bundles are not looked at: a well-formed file naming
// directories that do not exist is read, one bad bundle not stopping the others.
func TestReadMissingBundles(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "servers.toml", "[servers.a]\naddress = \"a:1\"\nbundle = \"/does/not/exist\"\n"+
		"[servers.b]\naddress = \"b:1\"\nbundle = \"missing\"\n")
	list, err := Read(path)
	expected := []Server{{"a", "a:1", "/does/not/exist"}, {"b", "b:1", filepath.Join(dir, "missing")}}
	if err != nil || !slices.Equal(list, expected) {
		t.Errorf("expected %+v, got %+v, %v", expected, list, err)
	}
}
