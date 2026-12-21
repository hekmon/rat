package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// TestReadmeListsTransferTools guards that the README of rat lists the tools rat adds with a
// transfers directory, each with every parameter, as it lists those of ratd (see the tools
// package): users want to know what rat adds to their harness before adding it. A parameter
// added without documenting it fails here.
func TestReadmeListsTransferTools(t *testing.T) {
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(data)
	for name, input := range map[string]reflect.Type{
		uploadTool: reflect.TypeFor[uploadInput](), downloadTool: reflect.TypeFor[downloadInput](),
	} {
		schema, err := jsonschema.ForType(input, &jsonschema.ForOptions{})
		if err != nil {
			t.Fatal(err)
		}
		row := ""
		for line := range strings.SplitSeq(readme, "\n") {
			if strings.HasPrefix(line, "| `"+name+"` |") {
				row = line
			}
		}
		if row == "" {
			t.Errorf("%s: no row in the tools of the README", name)
			continue
		}
		for parameter := range schema.Properties {
			if !strings.Contains(row, "`"+parameter+"`") {
				t.Errorf("%s: parameter %s missing from its row in the README", name, parameter)
			}
		}
	}
}

// toolListSize matches the size the texts give for the nine tool definitions one harness entry per
// machine repeats, in kilobytes of 1000 bytes. Matched against the text with its runs of whitespace
// collapsed: a sentence of a document is wrapped where the line ends, and a figure read line by line
// is missed wherever the wrap falls inside it.
var toolListSize = regexp.MustCompile(`about ([0-9]+(?:\.[0-9]+)?) kB each`)

// wrapped matches the runs of whitespace a document wraps its sentences with.
var wrapped = regexp.MustCompile(`\s+`)

// TestTextsSizeOfToolDefinitions guards that the size the texts give for the nine tool definitions
// is the size of what ratd serves: both texts give one figure, the same one, and it lies within the
// recorded definitions, the smallest combination of what a machine records to the largest. The
// figure is what makes the case for one harness entry reaching several machines, in the README of
// rat and in the manual, and a reader comparing it with their own context budget is told a fact:
// read from the record rather than believed. It once said 17.8 kB, which is the size of the eleven
// tools a bridge with a transfers directory serves, not of the nine definitions.
//
// The record is the one of a 64 KiB read budget (cmd/ratd/record_test.go writes it): the 1 MiB half
// differs by two bytes per file, where the texts give one figure.
func TestTextsSizeOfToolDefinitions(t *testing.T) {
	records, err := filepath.Glob("../ratd/testdata/tools/*.64KiB.json")
	if err != nil || len(records) == 0 {
		t.Fatalf("no recorded tool definitions to compare with: %v", err)
	}
	smallest, largest := -1, -1
	for _, record := range records {
		info, err := os.Stat(record)
		if err != nil {
			t.Fatal(err)
		}
		size := int(info.Size())
		if smallest < 0 || size < smallest {
			smallest = size
		}
		if size > largest {
			largest = size
		}
	}
	told := 0.0
	for _, text := range []string{"README.md", "../../MANUAL.md"} {
		data, err := os.ReadFile(text)
		if err != nil {
			t.Fatal(err)
		}
		found := toolListSize.FindAllStringSubmatch(wrapped.ReplaceAllString(string(data), " "), -1)
		if len(found) != 1 {
			t.Errorf("%s: expected one size of the tool definitions, found %d", text, len(found))
			continue
		}
		size, err := strconv.ParseFloat(found[0][1], 64)
		if err != nil {
			t.Fatal(err)
		}
		if told == 0 {
			told = size
		} else if size != told {
			t.Errorf("%s: gives %g kB where the other text gives %g kB", text, size, told)
		}
		if bytes := int(size * 1000); bytes < smallest || bytes > largest {
			t.Errorf("%s: gives %g kB (%d bytes), outside the %d to %d bytes of the %d recorded definitions",
				text, size, bytes, smallest, largest, len(records))
		}
	}
}
