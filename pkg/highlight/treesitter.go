package highlight

import (
	"bytes"
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
	golang "github.com/odvcencio/gotreesitter/grammars/go"
	"github.com/odvcencio/gotreesitter/grammars/markdown"
	"github.com/odvcencio/gotreesitter/grammars/python"
)

// Register these groups before any buffers are opened. The capture map is
// immutable, so highlighting workers never read the mutable YAML group map.
var treeSitterGroups = func() map[string]Group {
	groups := make(map[string]Group)
	for _, entry := range []struct {
		group    string
		captures []string
	}{
		{"statement", []string{"keyword"}},
		{"constant.string", []string{"string", "text.literal"}},
		{"constant.number", []string{"number"}},
		{"constant.bool", []string{"constant.builtin"}},
		{"constant", []string{"constant", "text.reference"}},
		{"constant.specialChar", []string{"escape", "string.escape"}},
		{"comment", []string{"comment"}},
		{"identifier", []string{"function", "function.method", "property", "variable"}},
		{"preproc", []string{"function.builtin"}},
		{"type", []string{"type", "constructor"}},
		{"symbol.operator", []string{"operator"}},
		{"symbol", []string{"punctuation.delimiter"}},
		{"special", []string{"punctuation.special", "text.title"}},
		{"underlined", []string{"text.uri"}},
	} {
		group := registerGroup(entry.group)
		for _, capture := range entry.captures {
			groups[capture] = group
		}
	}
	return groups
}()

type treeSitterHighlighter struct {
	mu          sync.Mutex
	engine      *gotreesitter.Highlighter
	querySource string
	parser      *gotreesitter.Parser
	query       *gotreesitter.Query
	tree        *gotreesitter.Tree
	input       LineStates
	source      []byte
	scratch     []byte
	lineOffsets []uint32
	captures    []gotreesitter.HighlightRange
	ranges      []gotreesitter.HighlightRange
	first, last int // inclusive line range covered by ranges
}

const treeSitterEditContext = 40

// NewTreeSitterHighlighter selects Tree-sitter for a built-in filetype with a
// standalone grammar and uses the supplied YAML rules as a fallback.
func NewTreeSitterHighlighter(def *Def) *Highlighter {
	h := NewHighlighter(def)
	if def == nil || def.Header == nil {
		return h
	}
	var language *gotreesitter.Language
	var query string
	switch def.FileType {
	case "go":
		language, query = golang.Language(), golang.HighlightQuery()
	case "python":
		language, query = python.Language(), python.HighlightQuery()
	case "markdown":
		language, query = markdown.Language(), markdown.HighlightQuery()
		// The upstream query clears code contents for an injected language.
		// This prototype uses the literal style throughout the fenced block.
		query = strings.Replace(query, "(code_fence_content) @none", "(code_fence_content) @text.literal", 1)
	default:
		return h
	}
	if engine, err := gotreesitter.NewHighlighter(language, query); err == nil {
		h.tree = &treeSitterHighlighter{engine: engine, querySource: query}
	}
	return h
}

func (h *treeSitterHighlighter) highlightString(input string) ([]LineMatch, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	source := []byte(input)
	ranges, tree, err := h.engine.HighlightIncrementalStrict(source, nil)
	tree.Release()
	if err != nil {
		return nil, false
	}
	lines := bytes.Split(source, []byte{'\n'})
	matches := make([]LineMatch, len(lines))
	var offset uint32
	for i, line := range lines {
		matches[i], ranges = treeSitterLineMatch(line, offset, ranges)
		offset += uint32(len(line)) + 1
	}
	return matches, true
}

func (h *Highlighter) highlightTree(input LineStates, start, end int) int {
	h.tree.mu.Lock()
	defer h.tree.mu.Unlock()
	last, ok := h.tree.update(input, start, end)
	if !ok {
		// Restore all regex states before publishing matches after a parse failure.
		NewHighlighter(h.Def).HighlightBuffer(input)
	}
	return last
}

// update snapshots the buffer and publishes matches for the requested lines
// and any lines affected by an unprocessed edit.
func (h *treeSitterHighlighter) update(input LineStates, start, end int) (int, bool) {
	input.Lock()
	defer input.Unlock()

	n := input.LinesNum()
	last := n - 1
	sameInput := reflect.ValueOf(input).Comparable() && h.input == input
	full := end < 0 || h.tree == nil || !sameInput
	source := h.scratch[:0]
	offsets := slices.Grow(h.lineOffsets[:0], n+1)
	for i := 0; i < n; i++ {
		if i > 0 {
			source = append(source, '\n')
		}
		offsets = append(offsets, uint32(len(source)))
		source = append(source, input.LineBytes(i)...)
	}
	h.lineOffsets = append(offsets, uint32(len(source)))
	if full {
		start, end = 0, last
	}

	if h.tree == nil || !bytes.Equal(h.source, source) {
		oldTree := h.tree
		var edit gotreesitter.InputEdit
		if oldTree != nil {
			edit = treeSitterEdit(h.source, source)
			oldTree.Edit(edit)
		}
		var tree *gotreesitter.Tree
		var err error
		if full {
			h.ranges, tree, err = h.engine.HighlightIncrementalStrict(source, oldTree)
			h.first, h.last = 0, last
		} else {
			tree, err = h.parseIncremental(source, oldTree)
			if err == nil {
				// A fence, comment, or other multiline construct can change
				// syntax past the usual edit window. Include those lines too.
				start = min(start, int(edit.StartPoint.Row)-treeSitterEditContext)
				end = max(end, int(edit.NewEndPoint.Row)+treeSitterEditContext)
				for _, changed := range gotreesitter.DiffChangedRanges(oldTree, tree) {
					start = min(start, int(changed.StartPoint.Row))
					end = max(end, int(changed.EndPoint.Row))
				}
			}
			h.last = -1
		}
		if oldTree != tree {
			oldTree.Release()
		}

		if err != nil {
			tree.Release()
			h.tree, h.ranges, h.source, h.scratch = nil, nil, nil, source[:0]
			return last, false
		}
		h.tree = tree
		h.source, h.scratch = source, h.source[:0]
	} else {
		h.scratch = source[:0]
	}
	h.input = input

	start, end = max(start, 0), min(end, last)
	if start > end {
		return end, true
	}
	if start < h.first || end > h.last {
		if err := h.highlightRange(h.lineOffsets[start], h.lineOffsets[end+1]); err != nil {
			// A subsequent update must replace the regex matches throughout the buffer.
			h.tree.Release()
			h.tree = nil
			return last, false
		}
		h.first, h.last = start, end
	}
	ranges := h.ranges
	previous, canCompare := input.(interface{ Match(int) LineMatch })
	for i := start; i <= end; i++ {
		var match LineMatch
		match, ranges = treeSitterLineMatch(input.LineBytes(i), h.lineOffsets[i], ranges)
		if !canCompare || !maps.Equal(previous.Match(i), match) {
			input.SetMatch(i, match)
		}
		if input.State(i) != nil {
			input.SetState(i, nil)
		}
	}
	return end, true
}

func (h *treeSitterHighlighter) parseIncremental(source []byte, oldTree *gotreesitter.Tree) (*gotreesitter.Tree, error) {
	if h.parser == nil {
		h.parser = gotreesitter.NewParser(oldTree.Language())
	}
	return h.parser.ParseIncrementalStrict(source, oldTree)
}

func (h *treeSitterHighlighter) highlightRange(start, end uint32) error {
	if h.query == nil {
		q, err := gotreesitter.NewQuery(h.querySource, h.tree.Language())
		if err != nil {
			return err
		}
		h.query = q
	}
	root := h.tree.RootNode()
	if start == end || root == nil {
		h.ranges = h.ranges[:0]
		return nil
	}
	cursor := h.query.Exec(root, h.tree.Language(), h.source)
	cursor.SetByteRange(start, end)
	captures := h.captures[:0]
	for match, ok := cursor.NextMatch(); ok; match, ok = cursor.NextMatch() {
		for _, capture := range match.Captures {
			lo, hi := capture.ByteRange()
			if lo < end && hi > start && lo < hi {
				captures = append(captures, gotreesitter.HighlightRange{
					StartByte: lo, EndByte: hi, Capture: capture.Name, PatternIndex: match.PatternIndex,
				})
			}
		}
	}
	h.captures = captures
	h.ranges = resolveTreeSitterRanges(h.ranges[:0], captures, start, end)
	return nil
}

// The standalone queries use nested node spans at one priority. As in the
// full highlighter, inner spans win, and later patterns win on identical spans.
func resolveTreeSitterRanges(ranges, captures []gotreesitter.HighlightRange, start, end uint32) []gotreesitter.HighlightRange {
	slices.SortStableFunc(captures, func(a, b gotreesitter.HighlightRange) int {
		if a.StartByte != b.StartByte {
			return cmp.Compare(a.StartByte, b.StartByte)
		}
		if a.EndByte != b.EndByte {
			return cmp.Compare(b.EndByte, a.EndByte)
		}
		return cmp.Compare(a.PatternIndex, b.PatternIndex)
	})
	var active [8]gotreesitter.HighlightRange
	stack := active[:0]
	pos := start
	emit := func(stop uint32) {
		stop = min(stop, end)
		if pos >= stop {
			return
		}
		if len(stack) != 0 {
			capture := stack[len(stack)-1].Capture
			if n := len(ranges); n > 0 && ranges[n-1].EndByte == pos && ranges[n-1].Capture == capture {
				ranges[n-1].EndByte = stop
			} else {
				ranges = append(ranges, gotreesitter.HighlightRange{StartByte: pos, EndByte: stop, Capture: capture})
			}
		}
		pos = stop
	}
	for _, capture := range captures {
		for len(stack) != 0 && stack[len(stack)-1].EndByte <= capture.StartByte {
			emit(stack[len(stack)-1].EndByte)
			stack = stack[:len(stack)-1]
		}
		emit(capture.StartByte)
		stack = append(stack, capture)
	}
	for len(stack) != 0 {
		emit(stack[len(stack)-1].EndByte)
		stack = stack[:len(stack)-1]
	}
	return ranges
}

// treeSitterEdit describes the smallest single replacement, including changes
// with different line counts and edits inside multibyte UTF-8 text.
func treeSitterEdit(old, new []byte) gotreesitter.InputEdit {
	start := 0
	for start < min(len(old), len(new)) && old[start] == new[start] {
		start++
	}
	for start > 0 && (!runeBoundary(old, start) || !runeBoundary(new, start)) {
		start--
	}
	oldEnd, newEnd := len(old), len(new)
	for oldEnd > start && newEnd > start && old[oldEnd-1] == new[newEnd-1] {
		oldEnd--
		newEnd--
	}
	for !runeBoundary(old, oldEnd) || !runeBoundary(new, newEnd) {
		oldEnd++
		newEnd++
	}
	return gotreesitter.InputEdit{
		StartByte: uint32(start), OldEndByte: uint32(oldEnd), NewEndByte: uint32(newEnd),
		StartPoint: treeSitterPoint(old[:start]), OldEndPoint: treeSitterPoint(old[:oldEnd]),
		NewEndPoint: treeSitterPoint(new[:newEnd]),
	}
}

func runeBoundary(source []byte, at int) bool {
	return at == len(source) || utf8.RuneStart(source[at])
}

func treeSitterPoint(prefix []byte) gotreesitter.Point {
	return gotreesitter.Point{
		Row:    uint32(bytes.Count(prefix, []byte{'\n'})),
		Column: uint32(len(prefix) - bytes.LastIndexByte(prefix, '\n') - 1),
	}
}

// gotreesitter resolves overlaps before returning ranges. Convert the sorted
// ranges to micro character transitions, carrying multiline ranges forward.
func treeSitterLineMatch(line []byte, start uint32, ranges []gotreesitter.HighlightRange) (LineMatch, []gotreesitter.HighlightRange) {
	end := start + uint32(len(line))
	for len(ranges) > 0 && ranges[0].EndByte <= start {
		ranges = ranges[1:]
	}
	var match LineMatch
	var lastGroup Group
	lastByte, column := start, 0
	for len(ranges) > 0 && ranges[0].StartByte < end {
		r := ranges[0]
		lo, hi := max(start, r.StartByte), min(end, r.EndByte)
		group := treeSitterGroups[r.Capture]
		if group != 0 {
			if match == nil {
				match = make(LineMatch)
			}
			if lo > lastByte && lastGroup != 0 {
				match[column] = 0
				lastGroup = 0
			}
			column += CharacterCount(line[lastByte-start : lo-start])
			if group != lastGroup {
				match[column] = group
			}
			column += CharacterCount(line[lo-start : hi-start])
			lastByte, lastGroup = hi, group
		}
		if r.EndByte > end {
			break
		}
		ranges = ranges[1:]
	}
	if lastByte < end && lastGroup != 0 {
		match[column] = 0
	}
	return match, ranges
}
