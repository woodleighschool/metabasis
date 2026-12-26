package main

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/dustin/go-humanize"
	"github.com/fatih/color"
	"github.com/mattn/go-runewidth"
)

type activity struct {
	stage, progress, status    bool
	label, scope, detail, unit string
	current, total             int64
}

func readActivity(record slog.Record, attrs []slog.Attr) activity {
	a := activity{label: record.Message}
	read := func(attr slog.Attr) bool {
		switch attr.Key {
		case "stage":
			a.stage = attr.Value.Kind() == slog.KindBool && attr.Value.Bool()
		case "progress":
			a.progress = attr.Value.Kind() == slog.KindBool && attr.Value.Bool()
		case "stage_result":
			a.status = attr.Value.Kind() == slog.KindBool && attr.Value.Bool()
		case "current":
			a.current = activityCount(attr.Value)
		case "total":
			a.total = activityCount(attr.Value)
		case "unit":
			a.unit = attr.Value.String()
		case "detail":
			a.detail = attr.Value.String()
		case "subject":
			a.scope = attr.Value.String()
		}
		return true
	}
	for _, attr := range attrs {
		read(attr)
	}
	record.Attrs(read)
	return a
}

func activityCount(value slog.Value) int64 {
	if value.Kind() == slog.KindInt64 {
		return value.Int64()
	}
	return 0
}

const progressDelay = 250 * time.Millisecond

type progressLine struct {
	activity

	started   time.Time
	announced time.Time
}

type progressGroup struct {
	scope string
	rows  []progressLine
}

type progressState struct {
	style  textStyle
	groups []*progressGroup
}

func (p *progressState) update(a activity) {
	index := slices.IndexFunc(p.groups, func(g *progressGroup) bool { return g.scope == a.scope })
	if index < 0 {
		if !a.stage {
			return
		}
		index = len(p.groups)
		p.groups = append(p.groups, &progressGroup{scope: a.scope})
	}
	group := p.groups[index]
	switch {
	case a.stage:
		group.rows = append(group.rows, progressLine{activity: a, started: time.Now()})
	case a.progress:
		for i, row := range slices.Backward(group.rows) {
			if row.label == a.label {
				group.rows[i].current, group.rows[i].total, group.rows[i].unit = a.current, a.total, a.unit
				break
			}
		}
	case a.status:
		for i, row := range slices.Backward(group.rows) {
			if row.label == a.label {
				group.rows = slices.Delete(group.rows, i, i+1)
				break
			}
		}
		if len(group.rows) == 0 {
			p.groups = slices.Delete(p.groups, index, index+1)
		}
	}
}

func (p *progressState) complete(scope string) {
	p.groups = slices.DeleteFunc(p.groups, func(g *progressGroup) bool { return g.scope == scope })
}

func (p *progressState) view(now time.Time, width, height int) string {
	var lines []string
	budget := min(6, max(0, height-1))
	frame := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}[(now.UnixMilli()/100)%10]
	for index, group := range p.groups {
		if len(group.rows) == 0 {
			continue
		}
		row := group.rows[len(group.rows)-1]
		if now.Sub(row.started) < progressDelay {
			continue
		}
		needed := 1
		if group.scope != "" {
			needed++
		}
		if len(lines)+needed > budget || (index < len(p.groups)-1 && len(lines)+needed == budget && budget >= 3) {
			if len(lines) < budget {
				more := fmt.Sprintf("… %d more active operations", len(p.groups)-index)
				lines = append(lines, runewidth.Truncate(more, max(0, width-1), "…"))
			}
			break
		}
		if group.scope != "" {
			lines = append(lines, p.style.paint(runewidth.Truncate(cleanLine(group.scope)+":", max(0, width-1), "…"), color.Bold, color.FgHiMagenta))
		}
		lines = append(lines, progressText(p.style, &row, width, now, frame))
	}
	return strings.Join(lines, "\n")
}

func (p *progressState) plain(now time.Time) string {
	var text strings.Builder
	for _, group := range p.groups {
		if len(group.rows) == 0 {
			continue
		}
		row := &group.rows[len(group.rows)-1]
		if now.Sub(row.started) < 2*time.Second || !row.announced.IsZero() && now.Sub(row.announced) < 30*time.Second {
			continue
		}
		line := cleanLine(row.label)
		if group.scope != "" {
			line = cleanLine(group.scope) + ": " + line
		}

		if row.detail != "" {
			line += ": " + cleanLine(row.detail)
		}
		if row.total > 0 {
			line += fmt.Sprintf(" (%d / %d %s)", row.current, row.total, cleanLine(row.unit))
		}
		fmt.Fprintf(&text, "%s (%s)\n", line, now.Sub(row.started).Round(time.Second))
		row.announced = now
	}
	return text.String()
}

const barWidth = 20

// segment is rendered text with the plain text that sets its width.
type segment struct{ plain, painted string }

func progressText(style textStyle, line *progressLine, width int, now time.Time, frame string) string {
	mark := frame
	if line.total > 0 {
		mark = ""
	}
	const indent = "  "
	attribute := color.Faint
	faint := func(text string) segment { return segment{text, style.paint(text, color.Faint)} }
	var bar, counts segment
	if line.unit != "" {
		counts = faint(amount(line.current, line.unit))
		if line.total > 0 {
			counts = faint(amounts(line.current, line.total, line.unit))
			filled := int(min(barWidth, max(0, barWidth*line.current/line.total)))
			done, left := strings.Repeat("━", filled), strings.Repeat("─", barWidth-filled)
			bar = segment{done + left, style.paint(done, color.Bold) + style.paint(left, color.Faint)}
		}
	}
	var elapsed segment
	if duration := now.Sub(line.started).Round(time.Second); duration > 0 {
		elapsed = faint("(" + duration.String() + ")")
	}
	label, detail := cleanLine(line.label), cleanLine(line.detail)
	available := max(0, width-runewidth.StringWidth(indent+mark)-2)
	measure := func(parts ...segment) int {
		total := 0
		for i, part := range parts {
			if part.plain != "" {
				separator := 1
				if i == 0 {
					separator = 2
				}
				total += separator + runewidth.StringWidth(part.plain)
			}
		}
		return total
	}
	// Drop the bar, then shorten the detail, then drop the counts and the
	// time; the label is shortened last.
	room := available - runewidth.StringWidth(label)
	if measure(faint(detail), bar, counts, elapsed) > room {
		bar = segment{}
	}
	if over := measure(faint(detail), counts, elapsed) - room; over > 0 && detail != "" {
		detail = runewidth.Truncate(detail, max(0, runewidth.StringWidth(detail)-over), "…")
		if runewidth.StringWidth(detail) < 8 {
			detail = ""
		}
	}
	if measure(faint(detail), counts, elapsed) > room {
		counts = segment{}
	}
	if measure(faint(detail), elapsed) > room {
		elapsed = segment{}
	}
	parts := []segment{faint(detail), bar, counts, elapsed}
	tail := "…"
	if available-measure(parts...) < runewidth.StringWidth(tail) {
		tail = ""
	}
	var text strings.Builder
	text.WriteString(indent)
	if mark != "" {
		text.WriteString(style.paint(mark, attribute) + " ")
	}
	text.WriteString(runewidth.Truncate(label, max(0, available-measure(parts...)), tail))
	for i, part := range parts {
		if part.plain != "" {
			separator := " "
			if i == 0 {
				separator = ": "
			}
			text.WriteString(separator + part.painted)
		}
	}
	return text.String()
}

// amount formats a transfer count in its unit.
func amount(count int64, unit string) string {
	if unit == "bytes" {
		return humanize.IBytes(uint64(max(0, count)))
	}
	return humanize.Comma(count) + " " + unit
}

// amounts formats progress toward a known total.
func amounts(current, total int64, unit string) string {
	if unit == "bytes" {
		return amount(current, unit) + " / " + amount(total, unit)
	}
	return humanize.Comma(current) + " / " + amount(total, unit)
}

func cleanLine(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
}
