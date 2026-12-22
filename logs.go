package main

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

const keptLogLines = 5000

var (
	ansiPattern  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	errorPattern = regexp.MustCompile(`(?i)\b(err|errors?|fatal|panic|exception|fail(ed|ure)?)\b|:\d+:\d+: `)
)

type logLine struct {
	run  int // of the task
	task string
	text string
}

// logBuffer keeps the latest output of the tasks for asynk logs.
type logBuffer struct {
	mu    sync.Mutex
	lines []logLine
	runs  map[string]int
}

func (b *logBuffer) add(task, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) >= 2*keptLogLines { // drops many at once, so that adding stays cheap
		b.lines = append([]logLine(nil), b.lines[len(b.lines)-keptLogLines:]...)
	}
	b.lines = append(b.lines, logLine{b.runs[task], task, ansiPattern.ReplaceAllString(text, "")})
}

func (b *logBuffer) startRun(task string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.runs[task]++
}

type logFilter struct {
	task       string
	errors     bool
	currentRun bool // only what the latest run of each task wrote
	grep       *regexp.Regexp
	limit      int
}

// entries returns the latest entries that f matches, and how many earlier
// matches it left out. An entry is a line with the indented lines below it, so
// that a match keeps its cause.
func (b *logBuffer) entries(f logFilter) (matched []string, omitted int) {
	b.mu.Lock()
	lines := b.lines
	runs := make(map[string]int, len(b.runs))
	for task, run := range b.runs {
		runs[task] = run
	}
	b.mu.Unlock()

	type entry struct {
		task string
		text []string
	}
	var all []*entry
	latest := map[string]*entry{}
	for _, line := range lines {
		if f.task != "" && line.task != f.task || f.currentRun && line.run != runs[line.task] {
			continue
		}
		if e := latest[line.task]; e != nil && (line.text == "" || strings.TrimLeft(line.text, " \t") != line.text) {
			e.text = append(e.text, line.text)
			continue
		}
		e := &entry{line.task, []string{line.text}}
		latest[line.task] = e
		all = append(all, e)
	}

	for _, e := range all {
		text := strings.TrimRight(strings.Join(e.text, "\n"), " \t\n")
		if text == "" || f.errors && !errorPattern.MatchString(text) || f.grep != nil && !f.grep.MatchString(text) {
			continue
		}
		if f.task == "" {
			text = fmt.Sprintf("%s | %s", e.task, text)
		}
		matched = append(matched, text)
	}
	if f.limit > 0 && len(matched) > f.limit {
		omitted = len(matched) - f.limit
		matched = matched[omitted:]
	}
	return matched, omitted
}
