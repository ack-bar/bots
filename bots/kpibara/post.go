package kpibara

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ack-bar/bots/wire"
)

// Post reads every number for a day and writes the lines to send. A source that
// fails is said to have no data: never 0, and never an older number.
func (s *Settings) Post(ctx context.Context, day string, log *slog.Logger) []string {
	var items []string
	for _, k := range s.KPIs {
		items = append(items, k.item(ctx, day, log))
	}
	return lines(s.Title, items, s.Suffix)
}

func (k KPI) item(ctx context.Context, day string, log *slog.Logger) string {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	n, err := k.source().Value(ctx, day)
	if err == nil && k.Times != 0 {
		n *= k.Times
	}
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		log.Warn("no number", "kpi", k.Label, "error", err)
		return "no data for " + k.Label
	}
	label, number := k.Label, format(n)
	if number == "1" && k.One != "" {
		label = k.One
	}
	if k.Basis != "" {
		return "~" + number + " " + label + " (estimate: " + k.Basis + ")"
	}
	return number + " " + label
}

// format writes a number with thousands separated and two decimals at most.
func format(n float64) string {
	s := strconv.FormatFloat(n, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "-0" {
		return "0"
	}
	sign := ""
	if rest, ok := strings.CutPrefix(s, "-"); ok {
		sign, s = "-", rest
	}
	whole, part, _ := strings.Cut(s, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if part != "" {
		whole += "." + part
	}
	return sign + whole
}

// lines puts the items into as few messages as they fit in.
func lines(title string, items []string, suffix string) []string {
	var out []string
	line := ""
	if title != "" {
		line = title + ": "
	}
	empty := true
	for _, item := range items {
		next := line + item
		if !empty {
			next = line + ", " + item
		}
		// Room is left for the full stop.
		if !empty && utf8.RuneCountInString(next) >= wire.MaxText {
			out, next = append(out, line+"."), item
		}
		line, empty = next, false
	}
	line += "."
	if suffix != "" {
		if utf8.RuneCountInString(line)+1+utf8.RuneCountInString(suffix) > wire.MaxText {
			return append(out, line, suffix)
		}
		line += " " + suffix
	}
	return append(out, line)
}
