package main

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// mdTable renders a GitHub Markdown table whose columns also line up in a
// terminal: every cell is padded to its column's width (in runes). A column
// whose cells are all numbers is right-aligned and marked "---:"; any other
// column is left-aligned. Cells are written as given (escape "|" first).
type mdTable struct {
	head []string
	rows [][]string
}

func newMDTable(head ...string) *mdTable { return &mdTable{head: head} }

func (t *mdTable) row(cells ...string) { t.rows = append(t.rows, cells) }

var mdNumericRe = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?$`)

// write emits the table one line at a time through p (a Printf-style line writer).
func (t *mdTable) write(p func(string, ...any)) {
	n := len(t.head)
	width := make([]int, n)
	numeric := make([]bool, n)
	for c := range n {
		width[c] = max(3, utf8.RuneCountInString(t.head[c])) // "---" is the shortest separator
		numeric[c] = len(t.rows) > 0
	}
	for _, r := range t.rows {
		for c := range n {
			cell := t.cell(r, c)
			width[c] = max(width[c], utf8.RuneCountInString(cell))
			if !mdNumericRe.MatchString(cell) {
				numeric[c] = false
			}
		}
	}
	line := func(cells []string) {
		var b strings.Builder
		b.WriteString("|")
		for c := range n {
			cell := t.cell(cells, c)
			pad := strings.Repeat(" ", width[c]-utf8.RuneCountInString(cell))
			if numeric[c] {
				b.WriteString(" " + pad + cell + " |")
			} else {
				b.WriteString(" " + cell + pad + " |")
			}
		}
		p("%s", b.String())
	}
	line(t.head)
	sep := make([]string, n)
	for c := range n {
		if numeric[c] {
			sep[c] = strings.Repeat("-", width[c]-1) + ":"
		} else {
			sep[c] = strings.Repeat("-", width[c])
		}
	}
	var b strings.Builder
	b.WriteString("|")
	for _, s := range sep {
		b.WriteString(" " + s + " |")
	}
	p("%s", b.String())
	for _, r := range t.rows {
		line(r)
	}
}

func (t *mdTable) cell(r []string, c int) string {
	if c < len(r) {
		return r[c]
	}
	return ""
}
