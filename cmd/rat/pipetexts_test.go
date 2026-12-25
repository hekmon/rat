package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The texts a model reads of this package say what a removal of a pipe did, never that a pipe is
// gone: a portal removes the pipe it made as it ends, and the system may refuse that unlink (a
// parent directory that kept its search bit and lost its write bit), the pipe then staying at its
// name. A sentence telling an agent the pipe is deleted, with no word of that refusal, is false as
// written, and the agent acts on it — it opens a portal again at a path a pipe still holds, or
// reports a machine clean that is not.
//
// Reading these texts by hand, or matching them against a list of phrases, is what let the claim
// through again and again: a tense, a voice, a possessive object ("deletes its pipe") or a file
// nobody thought to open defeats such a list one at a time, and each repair of the list left the
// next one standing. The test below is the sweep itself, over the texts as the package builds
// them, judging the nouns rather than the phrases.

// pipeNoun and removalStem are the two halves of a claim about a pipe going away: the noun the
// class is always written with (no synonym of it appears in these texts) and the stems of the verbs
// that take it, so that no tense, voice or aspect escapes.
var (
	pipeNoun    = regexp.MustCompile(`(?i)\bpipes?\b|\bfifos?\b`)
	removalStem = regexp.MustCompile(`(?i)delet|remov|unlink`)
)

// removalAdmitted are the words these texts admit a refused removal in, each one already in the
// tree: the clause an answer takes from the outcome of the removal ("could not be deleted", "not
// deleted"), the sentence that names what was left (pipe.LeftText: "failed", "removed by hand",
// "whatever is at"), and the refusal itself. "by something else" is of another kind: the removal it
// tells is not the portal's own, so the sentence claims nothing of the unlink rat or ratd made.
var removalAdmitted = []string{
	"could not be deleted",
	"could not delete",
	"not deleted",
	"refuse",
	"failed",
	"removed by hand",
	"whatever is at",
	"by something else",
}

// refusalSaidInstead is how a text saying a pipe deleted is told from one of a pair: the answers of
// the endings say "is deleted" where the removal cleared the path and "could not be deleted" where
// it did not, the code picking between them from what the removal returned. Such a claim is
// admitted when the package also holds the sentence with the refusal said instead — the sibling
// branch — and not otherwise: a claim with no sibling is one no outcome guards.
var refusalSaidInstead = strings.NewReplacer("is deleted", "could not be deleted", "are deleted",
	"could not be deleted")

// TestPipeTextsAdmitARefusedRemoval guards every text of this package a model reads against the
// claim that a pipe is gone: the descriptions of the tools rat serves and the sentences its jobs
// answer with. It reads them from the source of the package rather than from a list of call sites,
// flattening each concatenation chain, package constants included, into the one text a model sees,
// so that a sentence added in a new file or a new tool is swept with the rest. A text pairing a
// pipe noun with a removal stem must admit, in the same sentence, that the removal may have been
// refused; where it cannot (ratd's own pipe, whose removal rat never sees), it says what ratd's log
// tells and no more.
//
// It does not reach a sentence a model reads from another package, nor one assembled from a value
// this package computes: the clause an answer takes from the outcome of a removal is such a value,
// and the tests of each ending assert it against both outcomes.
func TestPipeTextsAdmitARefusedRemoval(t *testing.T) {
	texts := packageTexts(t)
	claims := 0
	for _, text := range texts {
		for _, sentence := range splitSentences(text.value) {
			if !pipeNoun.MatchString(sentence) || !removalStem.MatchString(sentence) {
				continue
			}
			claims++
			admitted := false
			for _, word := range removalAdmitted {
				if strings.Contains(strings.ToLower(sentence), word) {
					admitted = true
					break
				}
			}
			if !admitted {
				admitted = hasSibling(texts, sentence)
			}
			if !admitted {
				t.Errorf("%s: a pipe told removed with no word of a removal the system may refuse: %q",
					text.where, sentence)
			}
		}
	}
	// A green run that swept nothing is the false signal this test exists against: around two dozen
	// sentences of the package tell of a pipe going away, and a sweep reading the wrong files finds
	// none of them and passes. The floor sits well under that count, so that a sentence added,
	// merged or reworded does not break it.
	if claims < 15 {
		t.Errorf("the sweep judged %d sentences telling of a pipe removed: it read the wrong texts", claims)
	}
}

// hasSibling reports whether texts hold sentence with the refusal said instead of the deletion
// (see refusalSaidInstead): the branch the code takes where the removal did not clear the path.
func hasSibling(texts []packageText, sentence string) bool {
	sibling := refusalSaidInstead.Replace(sentence)
	if sibling == sentence {
		return false
	}
	for _, text := range texts {
		for _, other := range splitSentences(text.value) {
			if other == sibling {
				return true
			}
		}
	}
	return false
}

// packageText is one text of the package a model may read, with the position of the literal it
// begins at, for a failure to name where it is written.
type packageText struct {
	where string
	value string
}

// packageTexts returns the texts of the package: every string literal of its files that no test
// file is, each concatenation chain flattened into one value, an identifier naming a string
// constant of the package replaced by what it holds. Files of every system are read, whatever this
// one builds: a text refused on Windows is read by a model on Unix, and the other way round.
func packageTexts(t *testing.T) []packageText {
	t.Helper()
	fset, files := packageSources(t, false)
	constants := packageConstants(files)
	var texts []packageText
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			expr, ok := node.(ast.Expr)
			if !ok {
				return true
			}
			switch expr.(type) {
			case *ast.BasicLit, *ast.BinaryExpr:
			default:
				return true
			}
			value, ok := flatten(expr, constants)
			if !ok {
				return true
			}
			texts = append(texts, packageText{where: fset.Position(expr.Pos()).String(), value: value})
			// the chain was taken whole: its halves are not texts of their own
			return false
		})
	}
	return texts
}

// flatten returns the text of expr, a string literal or a chain of them joined by +, with an
// identifier naming one of constants replaced by its text, and false where expr is anything else.
// constants may be nil, which is how the constants themselves are read.
func flatten(expr ast.Expr, constants map[string]string) (string, bool) {
	switch node := expr.(type) {
	case *ast.BasicLit:
		if node.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(node.Value)
		return value, err == nil
	case *ast.Ident:
		value, ok := constants[node.Name]
		return value, ok
	case *ast.BinaryExpr:
		if node.Op != token.ADD {
			return "", false
		}
		left, ok := flatten(node.X, constants)
		if !ok {
			return "", false
		}
		right, ok := flatten(node.Y, constants)
		if !ok {
			return "", false
		}
		return left + right, true
	}
	return "", false
}

// splitSentences cuts text where a sentence of it ends, the admission of a refused removal
// belonging to the sentence making the claim: a full stop followed by a space or ending the text,
// a format verb before it included (%s. ), and nothing else — a colon and a semicolon join clauses
// of one sentence here, and the admission often sits after one.
func splitSentences(text string) []string {
	var sentences []string
	for _, part := range strings.Split(text, ". ") {
		sentences = append(sentences, strings.TrimSuffix(part, "."))
	}
	return sentences
}

// packageSources parses the Go files of the package, its test files when tests is set and the rest
// otherwise, and returns them with their file set. Files of every system are read, whatever this
// one builds: what a model reads on Unix is written in a file Windows does not build.
func packageSources(t *testing.T, tests bool) (*token.FileSet, []*ast.File) {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") != tests {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, source, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		t.Fatal("no source file of the package was read: the sweep would pass on nothing")
	}
	return fset, files
}

// packageConstants returns the string constants of files by name: a concatenation chain may end in
// one (the sentence two texts of a cut share), and flattening it without them would read the half
// before it as a text of its own.
func packageConstants(files []*ast.File) map[string]string {
	constants := map[string]string{}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			spec, ok := node.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range spec.Names {
				if i < len(spec.Values) {
					if value, ok := flatten(spec.Values[i], nil); ok {
						constants[name.Name] = value
					}
				}
			}
			return true
		})
	}
	return constants
}

// literalRuns returns the texts written inside node: every string literal and every chain of them
// joined by +, each chain taken whole, with the constants of the package replaced by what they
// hold. A chain holding a value (a path, a size, a sentence of ratd) breaks in two runs there,
// which is what a reader of the source sees as well. Reading one line at a time would find neither:
// these chains are wrapped across lines.
func literalRuns(node ast.Node, constants map[string]string) []string {
	var runs []string
	ast.Inspect(node, func(n ast.Node) bool {
		expr, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		switch expr.(type) {
		case *ast.BasicLit, *ast.BinaryExpr:
		default:
			return true
		}
		value, ok := flatten(expr, constants)
		if !ok {
			return true
		}
		runs = append(runs, value)
		// the chain was taken whole: its halves are not runs of their own
		return false
	})
	return runs
}

// cutBuilders are the two builders whose sentence this file holds, by the name their calls are
// written with: portalCutText, whose upload branch tells what rat knows of a command reading a pipe
// ratd made once a portal was cut, and notToldText, which tells what rat was not told of a remote
// path a close could not clear.
var cutBuilders = []string{"portalCutText", "notToldText"}

// cutTextFormats returns the format string of the sentence each builder of cutBuilders answers
// with, read from the source rather than copied here: a program comparing with it compares with
// what the package really says, including the %s a value fills. portalCutText has one per direction
// and the one taken here is its first, the upload branch, which it is as long as its branch reads
// "if j.request.upload()" — what TestCutTextBuildersBranchOnDirectionOnly holds; notToldText has
// one. The download branch is another sentence, about a pipe whose command writes, and a comparison
// with it is no comparison with these.
func cutTextFormats(t *testing.T) map[string]string {
	t.Helper()
	_, files := packageSources(t, false)
	constants := packageConstants(files)
	formats := map[string]string{}
	for _, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || !slices.Contains(cutBuilders, function.Name.Name) {
				continue
			}
			runs := literalRuns(function.Body, constants)
			if len(runs) == 0 {
				t.Fatalf("%s: no sentence found in its body", function.Name.Name)
			}
			formats[function.Name.Name] = runs[0]
		}
	}
	for _, name := range cutBuilders {
		if formats[name] == "" {
			t.Fatalf("%s: no declaration of it in the package", name)
		}
	}
	return formats
}

// callSite is one call of a builder in the package: the builder called, where it is written (the
// file, the function and the case of a switch or the condition of an if that reaches it, as the
// source writes them) and the texts the statement around it writes.
type callSite struct {
	builder string
	where   string
	runs    []string
}

// builderCallSites returns every call of cutBuilders in the files of the package that no test file
// is, keyed by where it is written, a second call under one case keyed by its rank there. Found by
// parsing rather than by searching for a name: a call wrapped onto the next line, or written in a
// file this system does not build, is a site all the same, and what each site writes around the
// sentence is a chain of literals a line-by-line search reads in halves.
func builderCallSites(t *testing.T) map[string]callSite {
	t.Helper()
	fset, files := packageSources(t, false)
	constants := packageConstants(files)
	sites := map[string]callSite{}
	for _, file := range files {
		var stack []ast.Node
		ast.Inspect(file, func(node ast.Node) bool {
			if node == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, node)
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, ok := call.Fun.(*ast.Ident)
			if !ok || !slices.Contains(cutBuilders, name.Name) {
				return true
			}
			function, reached, statement := enclosing(fset, stack)
			base := fmt.Sprintf("%s %s: %s", filepath.Base(fset.Position(call.Pos()).Filename), function, reached)
			// a case calling one builder twice: the second call is a site of its own, and asks for a
			// row of its own rather than passing for the first
			where := base
			for rank := 2; ; rank++ {
				if _, taken := sites[where]; !taken {
					break
				}
				where = fmt.Sprintf("%s [%d]", base, rank)
			}
			sites[where] = callSite{builder: name.Name, where: where, runs: literalRuns(statement, constants)}
			return true
		})
	}
	return sites
}

// enclosing reads the path from a file down to a call (stack, the call last): the function it is
// written in, the case of a switch or the condition of an if that reaches it ("default" for a
// default case, "its body" where nothing branches), and the statement around it, whose texts are
// what the site writes. The case is printed from the source, so that a table naming it is read
// against the case as it is written.
func enclosing(fset *token.FileSet, stack []ast.Node) (function, reached string, statement ast.Node) {
	function, reached = "an initialiser", "its body"
	for i := len(stack) - 2; i >= 0; i-- {
		if declaration, ok := stack[i].(*ast.FuncDecl); ok {
			function = declaration.Name.Name
			break
		}
		if clause, ok := stack[i].(*ast.CaseClause); ok && reached == "its body" {
			reached = printedCase(fset, clause)
		}
		if branch, ok := stack[i].(*ast.IfStmt); ok && reached == "its body" {
			reached = "if " + printed(fset, branch.Cond)
		}
		if _, ok := stack[i].(ast.Stmt); ok && statement == nil {
			statement = stack[i]
		}
	}
	return function, reached, statement
}

// printedCase is the case of clause as the source writes it, its conditions joined as a switch
// joins them.
func printedCase(fset *token.FileSet, clause *ast.CaseClause) string {
	if len(clause.List) == 0 {
		return "default"
	}
	conditions := make([]string, 0, len(clause.List))
	for _, condition := range clause.List {
		conditions = append(conditions, printed(fset, condition))
	}
	return strings.Join(conditions, ", ")
}

// printed is node as the source writes it.
func printed(fset *token.FileSet, node ast.Node) string {
	var text strings.Builder
	if err := printer.Fprint(&text, fset, node); err != nil {
		return "unprintable"
	}
	return text.String()
}

// answerRow is one row of the table below: the site it stands for, as builderCallSites names it;
// the run that site writes around the sentence, "%s" where a value fills it and " " where the site
// only joins two texts; the lead it writes before the sentence, its values filled in; the request
// and the bytes the sentence is built from there; and the worlds that site is reached in.
type answerRow struct {
	where, format, lead string
	request             transferRequest
	moved, size         int64
	worlds              string
}

// sentence is the sentence of the row, built by running the real builder with the request of the
// row: what the table holds is the answer the package makes, not a copy of it.
func (r answerRow) sentence(builder string) string {
	if builder == "notToldText" {
		return notToldText(r.request)
	}
	j := &job{request: r.request}
	j.moved.Store(r.moved)
	j.size.Store(r.size)
	return portalCutText(j)
}

// formatVerb matches the verbs of a format string of this package, every one of which a value
// fills.
var formatVerb = regexp.MustCompile(`%[sqvd]`)

// verbsAsWildcards is format as a pattern, each verb matching the value that fills it.
func verbsAsWildcards(format string) string {
	pieces := formatVerb.Split(format, -1)
	for i, piece := range pieces {
		pieces[i] = regexp.QuoteMeta(piece)
	}
	return strings.Join(pieces, "(?s).*?")
}

// TestCutTextsHaveASiteTable guards that every call of either builder has a row below holding the
// whole answer it builds — the sentence of the builder with the lead its own site writes — and the
// worlds that site is reached in. Neither sentence can be judged true by a program: both say what
// rat does not observe, and whether what they say is honest is a question about English and about
// a far side no test reaches. What this test does is bound the reading that answers it: a reader
// judges the answers of the table, and no site answers something the table does not show. A call
// added anywhere, in a file this system does not build included, fails here until its answer is
// written down with it.
//
// Run with -v it prints the table, which is how a reader meets the answers rather than the
// fragments the tests of each ending assert.
func TestCutTextsHaveASiteTable(t *testing.T) {
	sites := builderCallSites(t)
	// a site reached by both directions of a transfer answers two sentences, and has a row for each
	rows := map[string][]answerRow{}
	for _, row := range answerSites {
		rows[row.where] = append(rows[row.where], row)
	}
	for _, where := range slices.Sorted(maps.Keys(sites)) {
		site := sites[where]
		if len(rows[where]) == 0 {
			t.Errorf("%s: a call of %s with no row: write the whole answer it builds there, around %q, and the "+
				"worlds it is reached in", where, site.builder, site.runs)
			continue
		}
		for _, row := range rows[where] {
			if !slices.Contains(site.runs, row.format) {
				t.Errorf("%s: the row has the site writing %q around the sentence, the site writes %q", where,
					row.format, site.runs)
				continue
			}
			answer := row.lead + row.sentence(site.builder)
			if matched, err := regexp.MatchString(verbsAsWildcards(row.format), answer); err != nil || !matched {
				t.Errorf("%s: the answer %q is not what %q writes", where, answer, row.format)
			}
			if row.worlds == "" {
				t.Errorf("%s: the row names no world the site is reached in", where)
			}
			t.Logf("%s\n  worlds: %s\n  answer: %s", where, row.worlds, answer)
		}
	}
	for _, where := range slices.Sorted(maps.Keys(rows)) {
		if _, ok := sites[where]; !ok {
			t.Errorf("%s: a row of the table for no call of the package: the site moved, or went", where)
		}
	}
}

// TestCutTextBuildersBranchOnDirectionOnly guards that neither builder tells the worlds of a cut
// apart. rat cannot: a cut is a link gone, and a ratd stopped and a ratd alive behind a dropped
// link return the same error, so a sentence true of one and false of the other would be told in
// both. Each builder therefore takes the one argument it took, branches on the direction of the
// transfer alone — the one thing a request does say — and answers one sentence per direction. A
// parameter, a branch or a second sentence added here is the mechanism this refuses: it would be
// read as rat knowing something about the far side that it does not.
func TestCutTextBuildersBranchOnDirectionOnly(t *testing.T) {
	fset, files := packageSources(t, false)
	constants := packageConstants(files)
	seen := map[string]bool{}
	for _, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || !slices.Contains(cutBuilders, function.Name.Name) {
				continue
			}
			name := function.Name.Name
			seen[name] = true
			if parameters := function.Type.Params.NumFields(); parameters != 1 {
				t.Errorf("%s takes %d arguments: the one it takes says the direction of the transfer and the paths, "+
					"and a second would be a world told apart", name, parameters)
			}
			var branches []string
			returns, sentences := 0, len(literalRuns(function.Body, constants))
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.IfStmt:
					branches = append(branches, "if "+printed(fset, node.Cond))
				case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.ForStmt, *ast.RangeStmt:
					branches = append(branches, printed(fset, node))
				case *ast.ReturnStmt:
					returns++
				}
				return true
			})
			wanted, directions := []string{"if j.request.upload()"}, 2
			if name == "notToldText" {
				wanted, directions = nil, 1
			}
			if !slices.Equal(branches, wanted) {
				t.Errorf("%s branches on %q, where it may branch on %q and nothing else", name, branches, wanted)
			}
			if returns != directions || sentences != directions {
				t.Errorf("%s answers %d sentences from %d returns, where it answers one per direction of the "+
					"transfer (%d)", name, sentences, returns, directions)
			}
		}
	}
	for _, name := range cutBuilders {
		if !seen[name] {
			t.Errorf("%s: no declaration of it in the package", name)
		}
	}
}

// answerSites is the table TestCutTextsHaveASiteTable reads: one row per call of either builder,
// with the whole answer that call builds and the worlds it is reached in. A world is the state of
// the far side when the sentence is built — ratd alive and reachable, ratd alive with the link
// gone, ratd stopped — and rat observes none of the three, which is why the column names them: a
// reader judging a sentence judges it against every world its site is reached in, not against the
// one a test happened to drive.
var answerSites = []answerRow{{
	where:   "transfers.go failureText: errors.As(err, &refused) && j.request.remotePipe && refused.Status == http.StatusOK",
	format:  "The portal from %s to %s was cut after %s: %s %s",
	lead:    "The portal from /remote/out.pipe to out.tar was cut after 1 MiB: Closed the portal at /remote/out.pipe: the pipe is deleted. No command had opened it. ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	moved:   1 << 20,
	worlds:  "ratd alive and reachable: its trailer came, telling the portal closed or its pipe failed",
}, {
	where:   "transfers.go failureText: errors.Is(err, connect.ErrChanged) && j.request.remotePipe",
	format:  "%s changed while it was read: it may still be written. The portal from %s to %s is cut after %s sent. %s",
	lead:    "in.bin changed while it was read: it may still be written. The portal from in.bin to /remote/in.pipe is cut after 1 MiB of 2 MiB sent. ",
	request: transferRequest{tool: uploadTool, local: "in.bin", remote: "/remote/in.pipe", remotePipe: true},
	moved:   1 << 20,
	size:    2 << 20,
	worlds:  "ratd alive and reachable at the cut, which rat made itself; and whatever became of it after, which rat does not look at again",
}, {
	where:   "transfers.go failureText: errors.Is(err, connect.ErrRead) && errors.As(err, &failed) && j.request.remotePipe",
	format:  "%s The portal from %s to %s is cut after %s sent. %s",
	lead:    "Reading in.bin failed: input/output error. The portal from in.bin to /remote/in.pipe is cut after 1 MiB of 2 MiB sent. ",
	request: transferRequest{tool: uploadTool, local: "in.bin", remote: "/remote/in.pipe", remotePipe: true},
	moved:   1 << 20,
	size:    2 << 20,
	worlds:  "ratd alive and reachable at the cut, which rat made itself, the read of the local file having failed; and whatever became of it after",
}, {
	where:   "transfers.go failureText: errors.Is(err, connect.ErrCut) && errors.As(err, &failed) && j.request.remotePipe && j.request.upload()",
	format:  "The portal from %s to %s was cut after %s sent: %s. %s",
	lead:    "The portal from in.bin to /remote/in.pipe was cut after 1 MiB of 2 MiB sent: connection reset by peer. ",
	request: transferRequest{tool: uploadTool, local: "in.bin", remote: "/remote/in.pipe", remotePipe: true},
	moved:   1 << 20,
	size:    2 << 20,
	worlds:  "the link gone, ratd alive or stopped: the same error comes from both, which is why no clause rests on which",
}, {
	where:   "transfers.go failureText: errors.Is(err, connect.ErrCut) && errors.As(err, &failed) && j.request.remotePipe",
	format:  "The portal from %s to %s was cut after %s: %s. %s",
	lead:    "The portal from /remote/out.pipe to out.tar was cut after 1 MiB: connection reset by peer. ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	moved:   1 << 20,
	worlds:  "the link gone, ratd alive or stopped",
}, {
	where:   "transfers.go failureText: j.request.remotePipe && isReady(j)",
	format:  " ",
	lead:    "ratd unreachable at 127.0.0.1:7281: connection refused ",
	request: transferRequest{tool: uploadTool, local: "in.bin", remote: "/remote/in.pipe", remotePipe: true},
	moved:   1 << 20,
	size:    2 << 20,
	worlds:  "the link gone, ratd alive or stopped, the portal having been ready: the reach of the request is the lead, and it names neither",
}, {
	where:   "transfers.go failureText: j.request.remotePipe && isReady(j)",
	format:  " ",
	lead:    "ratd unreachable at 127.0.0.1:7281: connection refused ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	moved:   1 << 20,
	worlds:  "the same, a download: this site is the one reached by both directions, and answers the sentence of each",
}, {
	where:   "transfers.go runDownload: errors.As(err, &pathErr) && download.Pipe",
	format:  " ",
	lead:    "Writing out.tar failed: no space left on device. ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	moved:   1 << 20,
	worlds:  "ratd alive and reachable at the cut, which rat made itself, the write of the local file having failed; and whatever became of it after",
}, {
	where:   "transfers.go failureText: j.gaveUp.Load() && !isReady(j)",
	format:  "The opening of the portal from %s to %s was not answered by ratd, and is cut on this side, as asked. %s",
	lead:    "The opening of the portal from /remote/out.pipe to out.pipe was not answered by ratd, and is cut on this side, as asked. ",
	request: transferRequest{tool: downloadTool, local: "out.pipe", remote: "/remote/out.pipe", remotePipe: true, localPipe: true},
	worlds:  "all three: the opening went unanswered, so whether ratd read it, and whether it made anything at that path, are unknown",
}, {
	where:   "transfers.go closeUnknown: errors.As(err, &refused)",
	format:  "No transfer to %s is under way on this side. %s %s",
	lead:    "No transfer to out.tar is under way on this side. Bad Gateway ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe"},
	worlds:  "ratd, or something between it and rat, refused the close: it was reached, and nothing was closed",
}, {
	where:   "transfers.go closeUnknown: default",
	format:  "No transfer to %s is under way on this side. %s %s",
	lead:    "No transfer to out.tar is under way on this side. ratd unreachable at 127.0.0.1:7281: connection refused ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe"},
	worlds:  "every error that is not a refusal: ratd not reached, or reached with its answer lost, the close possibly done",
}, {
	where:   "transfers.go closeRemote: errors.As(err, &refused)",
	format:  " ",
	lead:    "A client certificate naming the session is required. ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	worlds:  "ratd reached and refusing the close",
}, {
	where:   "transfers.go closeRemote: default",
	format:  " ",
	lead:    "ratd unreachable at 127.0.0.1:7281: connection refused ",
	request: transferRequest{tool: downloadTool, local: "out.tar", remote: "/remote/out.pipe", remotePipe: true},
	worlds:  "every error that is not a refusal: ratd not reached, or reached and failing to answer, the close possibly done",
}, {
	where:   "localpipe_unix.go pipeToPipeText: end.NotMade",
	format:  "%s is no longer the pipe of the portal: something took its place before a command opened it, left as it is. Nothing was sent. %s",
	lead:    "in.pipe is no longer the pipe of the portal: something took its place before a command opened it, left as it is. Nothing was sent. ",
	request: transferRequest{tool: uploadTool, local: "in.pipe", remote: "/remote/out.pipe", remotePipe: true, localPipe: true},
	worlds:  "ratd alive and reachable, the local pipe having been replaced before a command opened it; and whatever became of it after",
}, {
	where:   "localpipe_unix.go pipeToPipeText: end.PipeErr != nil",
	format:  "%s The portal from %s to %s is cut after %s sent. %s",
	lead:    "Reading the pipe in.pipe failed: input/output error. The portal from in.pipe to /remote/out.pipe is cut after 64 KiB sent. ",
	request: transferRequest{tool: uploadTool, local: "in.pipe", remote: "/remote/out.pipe", remotePipe: true, localPipe: true},
	moved:   64 << 10,
	worlds:  "ratd alive and reachable, the read of the local pipe having failed; and whatever became of it after",
}, {
	where:   "localpipe_unix.go pipeToPipeText: t.ctx.Err() != nil",
	format:  "Cut the portal from %s to %s on this side as rat stopped, after %s sent. %s",
	lead:    "Cut the portal from in.pipe to /remote/out.pipe on this side as rat stopped, after 64 KiB sent. ",
	request: transferRequest{tool: uploadTool, local: "in.pipe", remote: "/remote/out.pipe", remotePipe: true, localPipe: true},
	moved:   64 << 10,
	worlds:  "all three: rat is stopping, and nothing of that machine is looked at on the way out",
}}

// splicedValue stands, in a text read from the source, for a value spliced into it: a path or a
// size a test joins between two literals, and the verb a format string fills. Both sides of a
// comparison are read with it, so that a test splicing a path where the sentence has a verb is
// read as the same text, and a test writing a path out is read as that text too.
const splicedValue = "\x00"

// splicedValues matches a run of them, two values joined leaving two.
var splicedValues = regexp.MustCompile(splicedValue + "+")

// asPattern is text as a regular expression, every spliced value matching whatever fills it.
func asPattern(text string) string {
	pieces := splicedValues.Split(text, -1)
	for i, piece := range pieces {
		pieces[i] = regexp.QuoteMeta(piece)
	}
	return strings.Join(pieces, "(?s).*?")
}

// holds reports whether the text of outer holds the whole of inner, each read with its spliced
// values (see splicedValue): the direction a comparison pinning a whole sentence is found in, and,
// the arguments swapped, the direction a comparison pinning a run of one is found in. One direction
// alone misses one of the two: a literal shorter than the sentence is a run of it, and a literal
// longer than it holds it with the lead of its own site.
func holds(t *testing.T, outer, inner string) bool {
	t.Helper()
	matched, err := regexp.MatchString(asPattern(inner), outer)
	if err != nil {
		t.Fatalf("%q: not a pattern: %v", inner, err)
	}
	return matched
}

// pinnedRun is the length of a run of a sentence that makes a text a comparison with it: shorter
// runs are phrases the texts of this package share ("the machine of the terminals", "the end of
// its input"), and a test holding one of those is not pinning either sentence. A comparison
// pinning a run shorter than this is invisible to the sweep below, as any check of an absence is
// (see TestRealRatdCancelPathRefused, which no longer makes one).
const pinnedRun = 48

// sharesARun reports whether one of the texts holds a run of pinnedRun characters of the other,
// looked for in both directions and in the literal pieces alone: what a value fills is no run of
// anything.
func sharesARun(one, other string) bool {
	for _, pair := range [2][2]string{{one, other}, {other, one}} {
		for _, piece := range splicedValues.Split(pair[0], -1) {
			for at := 0; at+pinnedRun <= len(piece); at++ {
				if strings.Contains(pair[1], piece[at:at+pinnedRun]) {
					return true
				}
			}
		}
	}
	return false
}

// comparedTexts returns the texts the test files of the package compare an answer with: every
// string literal and every chain of them joined by +, each chain taken whole with a value it
// splices in standing as a spliced value, and the constants of the package replaced by what they
// hold. Read from the source, chains and all: an expectation of one of these sentences is written
// across four or five lines, and a search reading one line at a time finds a fragment of it
// wherever the wrap falls.
func comparedTexts(t *testing.T) []packageText {
	t.Helper()
	fset, files := packageSources(t, true)
	_, sources := packageSources(t, false)
	constants := packageConstants(sources)
	var texts []packageText
	for _, file := range files {
		var stack []ast.Node
		ast.Inspect(file, func(node ast.Node) bool {
			if node == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, node)
			expr, ok := node.(ast.Expr)
			if !ok {
				return true
			}
			switch expr.(type) {
			case *ast.BasicLit, *ast.BinaryExpr:
			default:
				return true
			}
			if len(stack) > 1 {
				// a part of a chain: the chain itself was taken, and its parts are not texts of
				// their own
				if parent, ok := stack[len(stack)-2].(*ast.BinaryExpr); ok && parent.Op == token.ADD {
					return true
				}
			}
			pattern, literal := chainPattern(expr, constants)
			if !literal {
				return true
			}
			texts = append(texts, packageText{where: fset.Position(expr.Pos()).String(), value: pattern})
			return true
		})
	}
	return texts
}

// chainPattern returns the text of expr, a string literal or a chain of values joined by +, with
// every value that is not a literal of the source, nor a string constant of the package, standing
// as a spliced value. literal tells whether the chain holds a literal at all: a chain of two
// variables is no text.
func chainPattern(expr ast.Expr, constants map[string]string) (pattern string, literal bool) {
	switch node := expr.(type) {
	case *ast.BasicLit:
		if node.Kind != token.STRING {
			return splicedValue, false
		}
		value, err := strconv.Unquote(node.Value)
		if err != nil {
			return splicedValue, false
		}
		return value, true
	case *ast.Ident:
		if value, ok := constants[node.Name]; ok {
			return value, true
		}
		return splicedValue, false
	case *ast.BinaryExpr:
		if node.Op != token.ADD {
			return splicedValue, false
		}
		left, leftLiteral := chainPattern(node.X, constants)
		right, rightLiteral := chainPattern(node.Y, constants)
		return left + right, leftLiteral || rightLiteral
	}
	return splicedValue, false
}

// TestCutTextExpectationsPinTheWholeSentence guards that every expectation of a test comparing an
// answer with one of the two sentences compares with the sentence as it stands: with the whole of
// it, a spliced value matching the verb it fills, or with a run wholly inside it. A comparison that
// is neither holds words the sentence does not have, in an order it does not have them — the shape
// an expectation takes when a sentence is reworded and its expectation is patched clause by clause
// until it passes, which leaves a test green against a sentence nobody reads any more.
//
// It judges the texts of the test files as the source writes them, chains folded, and only those
// sharing a run of pinnedRun characters with a sentence: a shorter phrase is one these texts share
// anyway. Which clause a comparison with a run pins, and whether that is the clause its test is
// about, is for its doc comment to say and for a reader to check; no program reads that. So what
// it catches is an expectation holding words the sentence does not have: a whole expectation cut
// down into a run of the sentence is a run like any other here, and passes, which leaves keeping a
// comparison whole to a reader.
func TestCutTextExpectationsPinTheWholeSentence(t *testing.T) {
	formats := cutTextFormats(t)
	for name, format := range formats {
		formats[name] = formatVerb.ReplaceAllString(format, splicedValue)
	}
	judged := 0
	for _, text := range comparedTexts(t) {
		for _, name := range slices.Sorted(maps.Keys(formats)) {
			sentence := formats[name]
			if !sharesARun(text.value, sentence) {
				continue
			}
			judged++
			if holds(t, text.value, sentence) || holds(t, sentence, text.value) {
				continue
			}
			t.Errorf("%s: compares with %q, which is neither the whole of the sentence of %s nor a run of it: %q",
				text.where, text.value, name, sentence)
		}
	}
	t.Logf("%d expectations of the two sentences judged", judged)
	// A sweep that read the wrong files, or read them one line at a time, judges nothing and
	// passes: the two sentences are compared with by a dozen expectations across six files, and the
	// floor sits under that so that one dropped or merged does not break this test.
	if judged < 8 {
		t.Errorf("the sweep judged %d expectations of the two sentences: it read the wrong texts", judged)
	}
}

// droppedClaims are the claims the texts of a cut no longer make, each in the words that said it,
// and one in words no text of this tree carried. Three kinds, all measured false:
//
//   - What rat told a model of a command reading the pipe of an upload portal ratd made. It said
//     the portal was not closed there and that such a command was waiting, having seen no end, and
//     told the agent to stop it and cancel. True of a link dropped with ratd alive, where 25 of 25
//     waited; false of a ratd stopped, where none of 25 did — 6 were handed the end of their input
//     and 19 were killed with their terminal — and where no cancel can reach ratd. rat cannot tell
//     the two apart, and served the same string in both.
//   - What rat told of the remote path of a close it could not get an answer to: that the side of
//     a portal there may still be open. It named a side ratd never had for an upload from a local
//     pipe into a plain file, and said "may still be open" where ratd had answered a refusal.
//   - What ratd itself said a stop hands a command reading the pipe of a portal it held: that it
//     is never handed the end of its input, its side having no such case. Measured false on both
//     systems, at rates that differ: 41 of 100 idle stops on macOS, 4 of 60 loaded stops on Linux.
//     With it, in words no text carried, the death the order of the stop suggests: that the end
//     reaches such a command before it dies. It reached it 0.2 to 7.0 ms after the terminals stopped,
//     median 0.9 ms over the runs where that was measured, and the command handed it exited 0 on
//     its own in every run that saw it: no death of that command was measured at all, so no text
//     may put the end of its input before one.
//
// A text of the tree repeating one of them would send a reader, or a model, back to the sentence
// this tree no longer has.
var droppedClaims = []string{
	"The portal is not closed on the machine of the terminals",
	"which sees the cut only as a command reads its pipe",
	"it still waits, it has seen no end",
	"stop it in its terminal, then call",
	"Its side of the portal at",
	"could not be told to close",
	"may still be open",
	"the portal is not closed on ratd's side",
	"never handed the end of its input",
	"its side has no such case",
	"its input is not ended",
	"before it dies",
}

// cutTextControls are runs of the texts as they stand, with the number of tracked files that must
// hold each and the suffix one of those files must have. They are the floor of the sweep below: a
// sweep reading the wrong files, or reading them one line at a time, finds none of these, and
// would otherwise report that no dropped claim is left anywhere.
var cutTextControls = []struct {
	run    string
	least  int
	suffix string
}{
	{"From here rat sees nothing of the machine of the terminals", 3, ".go"},
	{"Nothing told rat what is left at", 4, ".go"},
	{"killed with its terminal, or handed the end of its input", 1, ".md"},
}

// claimsFile is the file droppedClaims is written in, by its path from the root of the repository.
const claimsFile = "cmd/rat/pipetexts_test.go"

// goConcatenation matches the join of a Go string literal with the next, which is how a sentence
// longer than a line is written in this tree.
var goConcatenation = regexp.MustCompile(`"\s*\+\s*"`)

// commentMarker matches the marker a comment line begins with, so that a sentence written across
// several comment lines reads as one sentence.
var commentMarker = regexp.MustCompile(`(?m)^[ \t]*//+[ \t]?`)

// TestNoTextRepeatsADroppedClaim sweeps every tracked file of the repository, Go and not, for the
// claims of droppedClaims. Every file: these sentences are said in answers, in the comments that
// explain them, in the expectations of tests, in the design documents of rat and of ratd, and one
// of them sat in a file nobody would have thought to open for it. Joined before it matches:
// a comment wrapped across two lines, a string built by concatenation and a sentence a document
// wraps where its line ends are all text a search reading one line at a time reports as absent.
// It needs git and a checkout, which no other test here does, and fails without them (see
// trackedFiles): a sweep that listed no file would pass on nothing.
//
// What it does not find is a paraphrase: a claim said in other words passes it, and only a reader
// closes that. It reads the tracked files alone — the tree holds built binaries and scratch of
// whoever works here, which hold old strings and are nobody's text.
func TestNoTextRepeatsADroppedClaim(t *testing.T) {
	holding := map[string][]string{}
	for _, file := range trackedFiles(t) {
		if strings.HasSuffix(file, claimsFile) {
			// the file this sweep is written in: it holds the claims themselves, and a sweep
			// reading its own list finds every one of them
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		text := goConcatenation.ReplaceAllString(string(data), "")
		text = commentMarker.ReplaceAllString(text, "")
		// the backquotes a document writes a name of the code in, which its sentences read without
		text = wrapped.ReplaceAllString(strings.ReplaceAll(text, "`", ""), " ")
		for _, claim := range droppedClaims {
			if strings.Contains(text, claim) {
				t.Errorf("%s: still carries a claim the texts of a cut dropped: %q", file, claim)
			}
		}
		for _, control := range cutTextControls {
			if strings.Contains(text, control.run) {
				holding[control.run] = append(holding[control.run], file)
			}
		}
	}
	for _, control := range cutTextControls {
		files := holding[control.run]
		if len(files) < control.least {
			t.Errorf("%q found in %d files (%v), expected %d: the sweep read the wrong files", control.run,
				len(files), files, control.least)
		}
		if !slices.ContainsFunc(files, func(file string) bool { return strings.HasSuffix(file, control.suffix) }) {
			t.Errorf("%q found in no %s file (%v): the sweep read neither the code nor the documents it must",
				control.run, control.suffix, files)
		}
	}
}

// trackedFiles returns every file the repository tracks, by its path from this package. git names
// them: a walk of the tree would read the binaries of a build and the scratch of whoever works
// here, which hold the strings of older releases and are the text of nobody.
func trackedFiles(t *testing.T) []string {
	t.Helper()
	const root = "../.."
	listed, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("the tracked files could not be listed, which this sweep needs git for: %v", err)
	}
	var files []string
	for name := range strings.SplitSeq(string(listed), "\x00") {
		if name != "" {
			files = append(files, filepath.Join(root, name))
		}
	}
	if len(files) < 100 {
		t.Fatalf("%d tracked files listed: the sweep would pass on nothing", len(files))
	}
	return files
}
