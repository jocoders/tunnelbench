package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var mdPadRe = regexp.MustCompile(` {2,}`)

// mdUnpad collapses the alignment padding inside Markdown table lines, so
// tests can compare table rows by content ("| clients | 2 |").
func mdUnpad(md string) string {
	lines := strings.Split(md, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "|") {
			lines[i] = mdPadRe.ReplaceAllString(l, " ")
		}
	}
	return strings.Join(lines, "\n")
}

func TestMDTable(t *testing.T) {
	var lines []string
	p := func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }
	tb := newMDTable("counter", "value", "note")
	tb.row("Tcp.InSegs", "900000", "a")
	tb.row("TcpExt.TCPOFODrop", "3", "ünïcode") // width counts runes, not bytes
	tb.row("x|y", "-1.5", "")
	tb.write(p)
	want := []string{
		"| counter           |  value | note    |",
		"| ----------------- | -----: | ------- |",
		"| Tcp.InSegs        | 900000 | a       |",
		"| TcpExt.TCPOFODrop |      3 | ünïcode |",
		"| x|y               |   -1.5 |         |",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	// A column with any non-number cell is text (left-aligned); no rows: header and separator only.
	lines = nil
	tb = newMDTable("a", "b")
	tb.row("1", "2")
	tb.row("2", "n/a")
	tb.write(p)
	if lines[1] != "| --: | --- |" || lines[3] != "|   2 | n/a |" {
		t.Errorf("mixed column: %q", lines)
	}
	lines = nil
	newMDTable("h").write(p)
	if strings.Join(lines, "\n") != "| h   |\n| --- |" {
		t.Errorf("empty table: %q", lines)
	}
}
