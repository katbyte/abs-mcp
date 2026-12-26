package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/mcp/registry"
)

// described is the tools a choice of them registers; it fails the test when the choice is refused.
func described(t *testing.T, sel registry.Selection) []tools.ToolInfo {
	t.Helper()

	opts, err := (&FlagData{Tools: sel}).ToolOptions()
	if err != nil {
		t.Fatal(err)
	}
	got, err := tools.Describe(opts)
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// The binary registers core and nothing else unless asked, so a client that just points abs-mcp at a server does not spend 12,000 tokens of context
// on tools it will not call.
func TestDefaultToolsetsIsCore(t *testing.T) {
	t.Parallel()

	opts, err := (&FlagData{}).ToolOptions()
	if err != nil || !slices.Equal(opts.Toolsets, []string{coreSet}) {
		t.Errorf("default toolsets = %v, %v, want [core]", opts.Toolsets, err)
	}

	got := described(t, registry.Selection{})
	names := make([]string, 0, len(got))
	for _, ti := range got {
		names = append(names, ti.Name)
		if ti.Kind != "read" {
			t.Errorf("%s is %s; the default set should never change server state", ti.Name, ti.Kind)
		}
	}
	want := slices.Clone(tools.Toolsets[coreSet])
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("default registered %v, want %v", names, want)
	}
}

// An allow list asks for tools as toolsets do. On its own it is only the tools it names: the default set is for a binary told nothing, and would
// otherwise be added to every allow list. Beside toolsets it adds to them, "these sets and this tool as well", where it used to narrow them and so
// registered nothing for a tool the sets did not hold.
func TestAnAllowListAsksForTools(t *testing.T) {
	t.Parallel()

	names := func(sel registry.Selection) []string {
		t.Helper()

		got := described(t, sel)
		out := make([]string, 0, len(got))
		for _, ti := range got {
			out = append(out, ti.Name)
		}

		return out
	}

	if got := names(registry.Selection{EnableWrite: true, Allow: []string{scanTool}}); !slices.Equal(got, []string{scanTool}) {
		t.Errorf("--allow-tools library_scan registered %v, want that tool alone", got)
	}

	core := slices.Clone(tools.Toolsets[coreSet])
	slices.Sort(core)
	want := slices.Sorted(slices.Values(append(slices.Clone(core), scanTool)))
	if got := names(registry.Selection{EnableWrite: true, Toolsets: []string{coreSet}, Allow: []string{scanTool}}); !slices.Equal(got, want) {
		t.Errorf("--toolsets core --allow-tools library_scan registered %v, want core and the scan", got)
	}

	// and what narrows a set is a deny list
	if got := names(registry.Selection{Toolsets: []string{coreSet}, Deny: []string{"library_*"}}); len(got) == 0 || len(got) >= len(core) || slices.ContainsFunc(got, func(n string) bool { return strings.HasPrefix(n, "library_") }) {
		t.Errorf("--toolsets core --deny-tools 'library_*' registered %v, want core without its library tools", got)
	}

	// an allow list lets nothing past the gates
	if got := names(registry.Selection{Allow: []string{deleteTool, scanTool, listTool}}); !slices.Equal(got, []string{listTool}) {
		t.Errorf("an allow list with writes off registered %v, want the one read tool it names", got)
	}
	if got := names(registry.Selection{EnableWrite: true, Allow: []string{deleteTool, listTool}}); !slices.Equal(got, []string{listTool}) {
		t.Errorf("an allow list naming a delete tool, with deletes off, registered %v", got)
	}
	if got := names(registry.Selection{EnableWrite: true, EnableDelete: true, Allow: []string{deleteTool, listTool}}); !slices.Equal(got, []string{deleteTool, listTool}) {
		t.Errorf("an allow list naming a delete tool, with deletes on, registered %v", got)
	}
}

// An explicit --toolsets replaces the default rather than adding to it.
func TestExplicitToolsetsOverrideTheDefault(t *testing.T) {
	t.Parallel()

	got := described(t, registry.Selection{Toolsets: []string{"all"}})
	if len(got) <= len(tools.Toolsets[coreSet]) {
		t.Errorf("--toolsets all registered %d tools, want the whole surface", len(got))
	}
}
