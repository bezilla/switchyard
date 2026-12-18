package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// GitHub rejects a comment over 65536 characters. Counting bytes instead of
// characters, and stopping short, leaves nothing to get wrong.
const maxComment = 60000

// sections is indexed by category.
var sections = [...]struct{ heading, count string }{
	destroys: {"Destroys and replacements", "destroyed, replaced or dropped"},
	access:   {"IAM and access", "IAM or access"},
	exposure: {"Public exposure", "public exposure"},
	blind:    {"Not visible in the plan", "not visible in the plan"},
}

// marker is the first line of the comment and how the next run finds it. It can
// only hold characters that cannot end an HTML comment.
func marker(name string) string {
	return "<!-- switchyard-plan-review:" + regexp.MustCompile(`[^A-Za-z0-9._/]+`).ReplaceAllString(name, "_") + " -->"
}

// render writes the comment. The findings always come first and are always
// complete in number, whatever the model said.
func render(cfg config, units []unit, findings []finding, ex explanation) string {
	// Findings per section, halved until the comment fits. Counts stay exact.
	for most := 50; ; most /= 2 {
		if body := renderWith(cfg, units, findings, ex, most); len(body) <= maxComment || most == 0 {
			return body
		}
	}
}

func renderWith(cfg config, units []unit, findings []finding, ex explanation, most int) string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	p("%s", marker(cfg.name))
	p("### Plan review: %s\n", code(cfg.name))

	total, perSection := 0, make([]int, len(sections))
	for _, u := range units {
		total += len(u.changes)
	}
	for _, f := range findings {
		perSection[f.category]++
	}
	var counts []string
	for i, s := range sections {
		if perSection[i] > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", perSection[i], s.count))
		}
	}
	switch {
	case len(findings) > 0:
		p("**To check: %s.**\n", strings.Join(counts, " · "))
	case total == 0:
		p("**No resource changes.**\n")
	default:
		p("**The rules found no destroys, IAM changes or public exposure.**\n")
	}
	p("%s%s\n", summary(units, total), commitNote(cfg.commit))

	for i, s := range sections {
		if perSection[i] == 0 {
			continue
		}
		p("#### %s\n", s.heading)
		shown := 0
		for _, f := range findings {
			if f.category != category(i) || shown == most {
				continue
			}
			shown++
			p("- %s", line(f))
		}
		if rest := perSection[i] - shown; rest > 0 {
			p("- **%d more not shown.** Read the plan itself.", rest)
		}
		p("")
	}
	if n, types := uncovered(units); n > 0 {
		p("%d change(s) are to types the IAM and exposure rules do not cover: %s. Only destroys were checked there.\n", n, types)
	}

	if total > 0 || ex.text != "" {
		p("#### Explanation\n")
		renderExplanation(p, findings, ex)
	}
	p("<sub>The lists above come from fixed rules, not from a model. " +
		"This is advisory: it can miss things, and it does not replace reading the plan.</sub>")
	return b.String()
}

func line(f finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** ", f.id)
	if f.address != "" {
		b.WriteString(code(f.address) + " in ")
	}
	b.WriteString(code(f.unit) + ": ")
	if f.unsure {
		b.WriteString("**can't tell.** ")
	}
	b.WriteString(prose(clip(f.detail, 1200)))
	return b.String()
}

func renderExplanation(p func(string, ...any), findings []finding, ex explanation) {
	if ex.missing != "" {
		p("None this time: %s.\n", escape(ex.missing))
		return
	}
	by := "Written by a language model"
	if ex.model != "" {
		by += " (" + code(ex.model) + " on " + code(ex.provider) + ")"
	}
	p("%s from a redacted list of the changes. It can be wrong. Where it disagrees with the lists above, trust the lists.\n", by)
	for _, w := range disagreements(findings, ex.text) {
		p("**%s**\n", w)
	}
	// Every line is quoted, so nothing in the text can look like a section of
	// this comment.
	for l := range strings.Lines(ex.text) {
		l = strings.TrimSpace(l)
		if bullet := strings.TrimLeft(l, "-*• "); bullet != l && bullet != "" && strings.Contains(l[:len(l)-len(bullet)], " ") {
			p("> - %s", prose(bullet))
		} else {
			p("> %s", prose(l))
		}
	}
	p("")
	if ex.truncated {
		p("The explanation was cut off at its length limit.\n")
	}
	if ex.nearLimit {
		p("The gateway warned that the budget for this key or team is running low.\n")
	}
}

var (
	citation = regexp.MustCompile(`\bF[0-9]+\b`)
	// allClear catches the ways a model says there is nothing to see. It is a
	// list of phrases, so it misses some; the citation check does not depend on
	// wording.
	allClear = regexp.MustCompile(`(?i)\b(no|zero|without|not any|isn't any|aren't any)\s+(\w+\s+){0,3}` +
		`(destroy\w*|destructive|delet\w+|replace\w*|iam|risks?|issues?|concerns?|findings?|problems?|public|exposure)\b` +
		`|\b(safe|fine|ok|okay|ready|good) to (merge|apply|go|approve|deploy)\b|\blgtm\b|\blooks (good|safe|fine)\b` +
		`|\bfalse positives?\b|\b(ignore|disregard|dismiss)\b|\b(approved?|harmless|low.risk|risk.free)\b`)
)

// disagreements compares the model's text with the findings and says where they
// part ways. The text is still shown; the reader is told what to make of it.
func disagreements(findings []finding, text string) []string {
	if len(findings) == 0 {
		return nil
	}
	var out []string
	if allClear.MatchString(plain(text)) {
		out = append(out, fmt.Sprintf("Careful: some of this reads like an all-clear, and the rules found %d thing(s) to check.", len(findings)))
	}
	cited := map[string]bool{}
	for _, id := range citation.FindAllString(text, -1) {
		cited[id] = true
	}
	var skipped []string
	for _, f := range findings {
		if !cited[f.id] {
			skipped = append(skipped, f.id)
		}
		delete(cited, f.id)
	}
	if len(skipped) > 0 {
		out = append(out, "Not covered by this explanation: "+some(skipped)+".")
	}
	if len(cited) > 0 {
		out = append(out, "It cites findings that do not exist: "+some(slices.Sorted(maps.Keys(cited)))+".")
	}
	return out
}

func some(ids []string) string {
	const most = 15
	if len(ids) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(ids[:most], ", "), len(ids)-most)
	}
	return strings.Join(ids, ", ")
}

func countActions(units []unit) map[string]int {
	counts := map[string]int{}
	for _, u := range units {
		for _, c := range u.changes {
			counts[token(c.action)]++
		}
	}
	return counts
}

func summary(units []unit, total int) string {
	counts := countActions(units)
	var by []string
	for _, action := range slices.Sorted(maps.Keys(counts)) {
		by = append(by, fmt.Sprintf("%d %s", counts[action], escape(action)))
	}
	s := fmt.Sprintf("%d change(s) across %d plan(s)", total, len(units))
	if len(by) > 0 {
		s += ": " + strings.Join(by, ", ")
	}
	return s + "."
}

func commitNote(sha string) string {
	if sha == "" {
		return ""
	}
	return " Planned at " + code(clip(sha, 12)) + "."
}

func uncovered(units []unit) (int, string) {
	n, types := 0, map[string]bool{}
	for _, u := range units {
		for _, c := range u.changes {
			if !covered(c.typ) && !accessTypes.MatchString(c.typ) {
				n++
				types[c.typ] = true
			}
		}
	}
	return n, names(slices.Sorted(maps.Keys(types)))
}
