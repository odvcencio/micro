package highlight

import (
	"fmt"
	"strings"
	"testing"
)

// Produce a service-shaped Go file with 100 methods and 100 registration
// functions. Each method includes a comment, error path and compound literal.
func benchmarkGoSource() string {
	var source strings.Builder
	source.WriteString(`package service

import (
	"context"
	"fmt"
)

type Handler func(context.Context, string) (Result, error)
type Service struct { records map[string]int }
type Result struct { Key string; Value int }
`)
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&source, `
// lookup%[1]03d resolves a record for this endpoint.
func (s *Service) lookup%[1]03d(ctx context.Context, key string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	value, ok := s.records[key]
	if !ok {
		return Result{}, fmt.Errorf("missing record %%q", key)
	}
	return Result{Key: key, Value: value + 100}, nil
}

func register%[1]03d(s *Service, handlers map[string]Handler) {
	handlers["/records/%[1]03d"] = s.lookup%[1]03d
}
`, i)
	}
	return source.String()
}

func BenchmarkGoHighlight(b *testing.B) {
	def := runtimeSyntax(b, "go")
	source := benchmarkGoSource()
	for _, backend := range []struct {
		name string
		new  func(*Def) *Highlighter
	}{
		{"regex", NewHighlighter},
		{"treesitter", NewTreeSitterHighlighter},
	} {
		b.Run("Full/backend="+backend.name, func(b *testing.B) {
			input := newHighlightTestBuffer(source)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// A fresh highlighter mirrors opening a new buffer.
				clear(input.matches)
				backend.new(def).HighlightBuffer(input)
			}
		})
		b.Run("Edit/backend="+backend.name, func(b *testing.B) {
			input := newHighlightTestBuffer(source)
			line := input.LinesNum() / 2
			for !strings.Contains(string(input.lines[line]), "value + 100") {
				line++
			}
			original := input.lines[line]
			changed := []byte(strings.Replace(string(original), "value + 100", "value + s.records[key]", 1))
			h := backend.new(def)
			h.HighlightBuffer(input)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i%2 == 0 {
					input.lines[line] = changed
				} else {
					input.lines[line] = original
				}
				h.ReHighlight(input, line, line)
			}
		})
	}
}
