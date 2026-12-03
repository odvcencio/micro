package highlight

import (
	"bytes"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"
)

type highlightTestBuffer struct {
	sync.Mutex
	lines   [][]byte
	states  []State
	matches []LineMatch
}

func newHighlightTestBuffer(source string) *highlightTestBuffer {
	lines := bytes.Split([]byte(source), []byte{'\n'})
	return &highlightTestBuffer{lines: lines, states: make([]State, len(lines)), matches: make([]LineMatch, len(lines))}
}

func (b *highlightTestBuffer) LineBytes(i int) []byte      { return b.lines[i] }
func (b *highlightTestBuffer) LinesNum() int               { return len(b.lines) }
func (b *highlightTestBuffer) State(i int) State           { return b.states[i] }
func (b *highlightTestBuffer) SetState(i int, s State)     { b.states[i] = s }
func (b *highlightTestBuffer) SetMatch(i int, m LineMatch) { b.matches[i] = m }
func (b *highlightTestBuffer) Match(i int) LineMatch       { return b.matches[i] }

func runtimeSyntax(t testing.TB, name string) *Def {
	t.Helper()
	data, err := os.ReadFile("../../runtime/syntax/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	file, err := ParseFile(data)
	if err != nil {
		t.Fatal(err)
	}
	def, err := ParseDef(file, &Header{FileType: file.FileType})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func requireGroup(t *testing.T, match LineMatch, column int, group Group) {
	t.Helper()
	var got Group
	for i := 0; i <= column; i++ {
		if value, ok := match[i]; ok {
			got = value
		}
	}
	if got != group {
		t.Errorf("column %d: got group %q, want %q (transitions %v)", column, got, group, match)
	}
}

func TestTreeSitterGo(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "go"))
	if h.tree == nil {
		t.Fatal("Go grammar did not initialize")
	}
	matches := h.HighlightString("package main\nfunc greet(name string) string {\n\treturn \"cafe\u0301\" + name // greeting\n}\n")
	requireGroup(t, matches[0], 0, Groups["statement"])
	requireGroup(t, matches[1], 5, Groups["identifier"])
	requireGroup(t, matches[1], 16, Groups["type"])
	requireGroup(t, matches[2], 13, Groups["constant.string"])
	requireGroup(t, matches[2], 15, Groups["symbol.operator"])
	requireGroup(t, matches[2], 17, Groups["identifier"])
	requireGroup(t, matches[2], 22, Groups["comment"])
}

func TestTreeSitterPython(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "python3"))
	if h.tree == nil {
		t.Fatal("Python grammar did not initialize")
	}
	b := newHighlightTestBuffer("def area(radius: float):\n    return 3.14 * radius # approximate\nprint('area')\n")
	h.HighlightBuffer(b)
	requireGroup(t, b.Match(0), 0, Groups["statement"])
	requireGroup(t, b.Match(0), 4, Groups["identifier"])
	requireGroup(t, b.Match(0), 17, Groups["type"])
	requireGroup(t, b.Match(1), 11, Groups["constant.number"])
	requireGroup(t, b.Match(1), 25, Groups["comment"])
	requireGroup(t, b.Match(2), 0, Groups["preproc"])
	requireGroup(t, b.Match(2), 6, Groups["constant.string"])
}

func TestTreeSitterMarkdown4307(t *testing.T) {
	def := runtimeSyntax(t, "markdown")
	// The issue's repro.md contents, including the lone backtick in the INI fence.
	const source = "```ini\n[main]\n` = f11\nkatakanahiragana = f12\n```\n\n## Heading after the code block\n\nThis is ordinary text.\n"
	baseline := NewHighlighter(def).HighlightString(source)
	requireGroup(t, baseline[3], 0, 0)
	requireGroup(t, baseline[8], 0, Groups["special"])

	h := NewTreeSitterHighlighter(def)
	if h.tree == nil {
		t.Fatal("Markdown grammar did not initialize")
	}
	b := newHighlightTestBuffer(source)
	h.HighlightBuffer(b)
	requireGroup(t, b.Match(0), 0, Groups["symbol"])
	requireGroup(t, b.Match(1), 0, Groups["constant.string"])
	requireGroup(t, b.Match(2), 0, Groups["constant.string"])
	requireGroup(t, b.Match(2), 6, Groups["constant.string"])
	requireGroup(t, b.Match(3), 0, Groups["constant.string"])
	requireGroup(t, b.Match(4), 0, Groups["symbol"])
	requireGroup(t, b.Match(6), 3, Groups["special"])
	requireGroup(t, b.Match(8), 0, 0)

	// Removing the closing fence recolors both later lines. Restoring it
	// must recover the same highlighting without opening a new highlighter.
	b.lines[4] = nil
	h.ReHighlight(b, 4, 4)
	requireGroup(t, b.Match(6), 3, Groups["constant.string"])
	requireGroup(t, b.Match(8), 0, Groups["constant.string"])
	b.lines[4] = []byte("```")
	h.ReHighlight(b, 4, 4)
	requireGroup(t, b.Match(6), 3, Groups["special"])
	requireGroup(t, b.Match(8), 0, 0)
}

func TestTreeSitterIncremental(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "go"))
	fresh := NewTreeSitterHighlighter(h.Def)
	b := newHighlightTestBuffer("package main\nvar message = \"α\"\nfunc f() int { return 42 }\n")
	h.HighlightStates(b)
	h.HighlightMatches(b, 0, b.LinesNum()-1)
	requireGroup(t, b.Match(1), 14, Groups["constant.string"])

	for _, replacement := range []string{"var message = \"β\"", "var message = `β", "var message = 123", "var message = `one\ntwo`", "var message = \"β\"", ""} {
		// Only the edited line is replaced when its line count is unchanged.
		source := "package main\n" + replacement + "\nfunc f() int { return 42 }\n"
		lines := bytes.Split([]byte(source), []byte{'\n'})
		if len(lines) != b.LinesNum() {
			b.states = make([]State, len(lines))
			b.matches = make([]LineMatch, len(lines))
		}
		b.lines = lines
		last := h.ReHighlightStates(b, 1)
		h.HighlightMatches(b, 1, last)
		if h.tree.tree == nil || string(h.tree.tree.Source()) != source {
			t.Fatalf("tree did not update after %q", replacement)
		}
		for i, want := range fresh.HighlightString(source) {
			if !maps.Equal(b.Match(i), want) {
				t.Errorf("after %q, line %d: got %v, want %v", replacement, i, b.Match(i), want)
			}
		}
	}
}

func TestTreeSitterEditWindow(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "go"))
	source := benchmarkGoSource()
	b := newHighlightTestBuffer(source)
	h.HighlightBuffer(b)

	line := b.LinesNum() / 2
	for !bytes.Contains(b.lines[line], []byte("value + 100")) {
		line++
	}
	b.lines[line] = bytes.Replace(b.lines[line], []byte("100"), []byte(`len("\n")`), 1)
	last := h.ReHighlightStates(b, line)
	if last != line+treeSitterEditContext || h.tree.first != line-treeSitterEditContext {
		t.Fatalf("edit on line %d queried lines %d–%d", line, h.tree.first, last)
	}
	want := h.HighlightString(string(bytes.Join(b.lines, []byte{'\n'})))
	for i := range want {
		if !maps.Equal(b.Match(i), want[i]) {
			t.Errorf("after edit, line %d: got %v, want %v", i, b.Match(i), want[i])
		}
	}

	// A viewport outside the cached edit window can request fresh matches.
	b.SetMatch(0, nil)
	h.HighlightMatches(b, 0, 0)
	if h.tree.first != 0 || h.tree.last != 0 || !maps.Equal(b.Match(0), want[0]) {
		t.Fatalf("viewport line 0: queried lines %d–%d and got %v", h.tree.first, h.tree.last, b.Match(0))
	}
}

func TestTreeSitterEditBeyondWindow(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "markdown"))
	const lines = 100
	b := newHighlightTestBuffer("```ini\nvalue = true\n```\n" + strings.Repeat("ordinary text\n", lines) + "\n# Heading\n")
	h.HighlightBuffer(b)

	for _, fence := range []string{"", "```"} {
		b.lines[2] = []byte(fence)
		h.ReHighlight(b, 2, 2)
		want := h.HighlightString(string(bytes.Join(b.lines, []byte{'\n'})))
		for i := range want {
			if !maps.Equal(b.Match(i), want[i]) {
				t.Fatalf("with fence %q, line %d: got %v, want %v", fence, i, b.Match(i), want[i])
			}
		}
	}
}

func TestTreeSitterConcurrent(t *testing.T) {
	def := runtimeSyntax(t, "go")
	shared := NewTreeSitterHighlighter(def)
	const source = "package main\nvar value = 123\n"
	b := newHighlightTestBuffer(source)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			local := NewTreeSitterHighlighter(def)
			for j := 0; j < 12; j++ {
				if worker%2 == 0 {
					b.Lock()
					b.lines[1] = []byte("var value = " + strings.Repeat("1", j+1))
					b.Unlock()
					shared.ReHighlight(b, 1, 1)
				} else {
					shared.HighlightBuffer(b)
				}
				matches := local.HighlightString(source)
				requireGroup(t, matches[1], 12, Groups["constant.number"])
				requireGroup(t, shared.HighlightString(source)[1], 12, Groups["constant.number"])
			}
		}(i)
	}
	wg.Wait()
	requireGroup(t, b.Match(1), 12, Groups["constant.number"])
}

func TestTreeSitterFallback(t *testing.T) {
	h := NewTreeSitterHighlighter(runtimeSyntax(t, "default"))
	if h.tree != nil {
		t.Fatal("default syntax should use regex")
	}
	matches := h.HighlightString("https://example.com")
	requireGroup(t, matches[0], 0, Groups["identifier"])
}
