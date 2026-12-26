package tmux

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The names the sweep below looks for in the source, each beside a reference to the declaration it
// names. Renamed, the sweep would look for a name nobody calls and find a tree where no test starts
// a server, the one answer nothing questions: a rename that leaves these references behind is a
// compile error, and one that carries them along leaves the sweep reading nothing, which the counts
// it ends on refuse.
const (
	startCall    = "StartServer"
	setenvCall   = "Setenv"
	tempDirCall  = "TempDir"
	mkdirTmpCall = "MkdirTemp"
	homeVariable = "HOME"
)

var (
	_ = (*Controller).StartServer
	_ = (*testing.T).Setenv
	_ = (*testing.T).TempDir
	_ = os.MkdirTemp
)

// testFunction is what the sweep keeps of a function declared in a test file: the names it calls,
// and which of the three things it does itself.
type testFunction struct {
	calls []string
	// starts calls StartServer, home sets HOME to a value the source does not spell out, and
	// temporary makes a directory of the test's own.
	starts, home, temporary bool
}

// TestEveryTestStartingAServerSetsAHomeOfItsOwn guards the test files of this module against a
// test that starts a tmux server and sets no home of its own. The server reads HOME once, when it
// starts, and carries it into every terminal it opens: at the home of whoever runs the suite, a
// terminal's bash is a login shell reading that user's startup files, so the test is not the same
// test on two machines, and it writes the command lines it ran into that user's own history file,
// which bash rewrites rather than appends to.
//
// What it counts. A test is taken to start a server when it, or the functions it calls closed over
// the test files of its own directory, calls StartServer; and to have a home of its own when that
// same closure sets HOME to a value the source does not spell out and makes a temporary directory.
// Both are names in the source and not what a run does, so a test it counts may never reach a
// running server at all — StartServer refuses a bash that is missing or too old before it runs
// tmux — and is asked for a home all the same: one rule for a package is worth more than the
// exceptions a reader would have to keep right. The two halves of a home are not tied to each
// other either: a test making a temporary directory for something else and taking its HOME from
// elsewhere passes. Tying them means following values, where this follows names.
//
// What it does not see. Where in a test the home is set: HOME set anywhere in that closure
// answers this sweep, after the start as well as before, and a server started before it reads
// whatever HOME held then, which is the runner's home where no earlier call set one.
// TestCheckTerminals is such a test, and passes here: it sets a home per profile after its start,
// the check running bash itself with the environment of the moment, so its own server starts at
// the home of whoever runs the suite. Nothing is written there, that server opening no terminal.
// Neither does the sweep see a server started inside the code a test drives, rather than by the
// test itself: whether such a call reaches a start is decided by what that code does with its
// arguments — ratd's run is called in ratd's tests with a client directory where it wants a
// server's, and refuses before starting anything — and the source does not say which. Those tests
// set HOME before the call all the same, and nothing here holds them to it. Nor a server started
// by a process a test runs, which takes the home its environment is given.
func TestEveryTestStartingAServerSetsAHomeOfItsOwn(t *testing.T) {
	entryPoints, starting := 0, 0
	for _, directory := range moduleTestDirectories(t) {
		functions, entries := testFunctions(t, directory)
		for _, entry := range entries {
			entryPoints++
			if !reaches(functions, entry, func(f testFunction) bool { return f.starts }) {
				continue
			}
			starting++
			if !reaches(functions, entry, func(f testFunction) bool { return f.home }) {
				t.Errorf("%s: %s starts a tmux server and sets no %s of its own: its terminals run "+
					"at the home of whoever runs the suite, where their bash reads that user's "+
					"startup files and writes into that user's history", directory, entry, homeVariable)
				continue
			}
			if !reaches(functions, entry, func(f testFunction) bool { return f.temporary }) {
				t.Errorf("%s: %s starts a tmux server and sets %s to a directory it does not make: "+
					"a home shared with anything else is written by its terminals", directory, entry,
					homeVariable)
			}
		}
	}
	// A sweep reading the wrong files, or following a call expression it no longer recognises,
	// finds no test to judge and passes. These two counts are what it read, not what it found: a
	// move or a rename that empties it fails here instead.
	if entryPoints < 400 || starting < 40 {
		t.Fatalf("%d test entry points read, %d of them starting a tmux server: the sweep read "+
			"neither the test files it must nor the calls in them", entryPoints, starting)
	}
	t.Logf("%d test entry points, %d of them starting a tmux server", entryPoints, starting)
}

// moduleTestDirectories returns every directory of the module holding a test file, by its path from
// this package. The module root is this package's parent, and its directories are walked rather
// than listed by name, so that the test files of a package added later are swept as well. Dot
// directories hold no Go file of the module — the repository itself, the workflows, the scratch of
// whoever works here — and are not entered.
func moduleTestDirectories(t *testing.T) []string {
	t.Helper()
	const root = ".."
	var directories []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), "_test.go") {
			if directory := filepath.Dir(path); !slices.Contains(directories, directory) {
				directories = append(directories, directory)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the test files of the module could not be walked: %v", err)
	}
	return directories
}

// testFunctions returns the functions declared in the test files of directory, by name, and the
// names of the entry points a test run calls (a test, a benchmark or a fuzz target). Two
// declarations sharing a name, a method and a function of the same name, are read as one function
// calling what both call: the sweep follows names, and reading them apart would take the types.
func testFunctions(t *testing.T, directory string) (map[string]testFunction, []string) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(directory, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatalf("no test file read in %s: the sweep would pass on nothing", directory)
	}
	functions := map[string]testFunction{}
	var entries []string
	fset := token.NewFileSet()
	for _, name := range names {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			if isEntryPoint(function) {
				entries = append(entries, function.Name.Name)
			}
			read := functions[function.Name.Name]
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				called := calledName(call)
				if called == "" {
					return true
				}
				read.calls = append(read.calls, called)
				switch called {
				case startCall:
					read.starts = true
				case tempDirCall, mkdirTmpCall:
					read.temporary = true
				case setenvCall:
					read.home = read.home || setsHome(call)
				}
				return true
			})
			functions[function.Name.Name] = read
		}
	}
	return functions, entries
}

// isEntryPoint reports whether function is one a test run calls by itself: a name the testing
// package reads as a test, a benchmark or a fuzz target — the prefix followed by the start of
// another word, TestingSomething being an ordinary helper — and its only parameter the testing
// value of that kind.
func isEntryPoint(function *ast.FuncDecl) bool {
	if function.Recv != nil || function.Type.Params == nil || len(function.Type.Params.List) != 1 {
		return false
	}
	for prefix, kind := range map[string]string{"Test": "T", "Benchmark": "B", "Fuzz": "F"} {
		rest, found := strings.CutPrefix(function.Name.Name, prefix)
		if !found || (rest != "" && rest[0] >= 'a' && rest[0] <= 'z') {
			continue
		}
		pointer, ok := function.Type.Params.List[0].Type.(*ast.StarExpr)
		if !ok {
			return false
		}
		selector, ok := pointer.X.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		qualifier, ok := selector.X.(*ast.Ident)
		return ok && qualifier.Name == "testing" && selector.Sel.Name == kind
	}
	return false
}

// calledName returns the name a call expression names: the function, or the field or method of a
// selector. A call of anything else (a value returned by a call, a function literal invoked where
// it is written) names nothing, and its body is walked where it is written anyway.
func calledName(call *ast.CallExpr) string {
	switch function := call.Fun.(type) {
	case *ast.Ident:
		return function.Name
	case *ast.SelectorExpr:
		return function.Sel.Name
	}
	return ""
}

// setsHome reports whether a Setenv call sets HOME to a value the source does not spell out: a path
// written there is a directory of the machine rather than one the test makes, and the empty string
// is no directory at all.
func setsHome(call *ast.CallExpr) bool {
	if len(call.Args) != 2 {
		return false
	}
	name, ok := stringLiteral(call.Args[0])
	if !ok || name != homeVariable {
		return false
	}
	_, literal := stringLiteral(call.Args[1])
	return !literal
}

// stringLiteral returns the value of an unquoted string literal, and whether the expression is one.
func stringLiteral(expression ast.Expr) (string, bool) {
	literal, ok := expression.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(literal.Value)
	if err != nil {
		return "", false
	}
	return value, true
}

// reaches reports whether name, or anything its functions call, does what does asks, following the
// names declared in the test files it was read from and stopping at every other call.
func reaches(functions map[string]testFunction, name string, does func(testFunction) bool) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(name string) bool {
		if seen[name] {
			return false
		}
		seen[name] = true
		function, ok := functions[name]
		if !ok {
			return false
		}
		if does(function) {
			return true
		}
		for _, call := range function.calls {
			if walk(call) {
				return true
			}
		}
		return false
	}
	return walk(name)
}
