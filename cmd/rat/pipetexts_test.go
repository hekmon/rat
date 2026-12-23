package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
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
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, source, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		t.Fatal("no source file of the package was read: the sweep would pass on nothing")
	}
	// the constants first: a chain may end in one (the sentence two texts of a cut share), and
	// flattening it without them would read the half before it as a text of its own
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
