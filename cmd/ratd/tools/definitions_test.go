package tools

import (
	"slices"
	"testing"
)

// TestDefinitions guards that, for any facts of a machine it is handed, the package gives the nine
// tools of ratd, sorted by name, each with a description, annotations and an input schema: rat
// lists them from there, whatever the machine of the ratd it reaches.
func TestDefinitions(t *testing.T) {
	expected := slices.Sorted(slices.Values([]string{ListWindows, CreateWindow, CloseWindow, SendText, SendKeys,
		ReadWindow, WaitWindow, WriteFile, ReadFile}))
	for bits := range 16 {
		for _, budget := range []string{"", "20 KiB", "64 KiB", "1 MiB"} {
			for _, screen := range [][2]int{{0, 0}, {80, 24}, {200, 50}} {
				facts := Facts{BracketedPaste: bits&1 != 0, Prompts: bits&2 != 0, Statuses: bits&4 != 0,
					Pipelines: bits&8 != 0, ReadBudget: budget, ScreenColumns: screen[0], ScreenRows: screen[1]}
				definitions, err := Definitions(facts)
				if err != nil {
					t.Fatalf("%+v: %v", facts, err)
				}
				names := make([]string, len(definitions))
				for i, definition := range definitions {
					names[i] = definition.Name
					if definition.Description == "" || definition.Annotations == nil || definition.InputSchema == nil {
						t.Errorf("%+v: %s: incomplete definition %+v", facts, definition.Name, definition)
					}
				}
				if !slices.Equal(names, expected) {
					t.Errorf("%+v: expected the tools %v, got %v", facts, expected, names)
				}
			}
		}
	}
}
