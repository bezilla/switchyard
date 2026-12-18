package main

import (
	"regexp"
	"strings"
	"unicode"
)

// Everything in a plan is chosen by whoever wrote the pull request, and
// everything from the model is a function of that. Nothing from either reaches a
// comment except through this file.

// zwsp breaks up sequences GitHub would act on. Escaping is not enough for
// mentions and issue references: GitHub looks for those in the rendered text,
// after a backslash or an entity has already been undone.
const zwsp = "\u200b"

const maxName = 200

// plain drops what a reader cannot see, including the characters that reorder
// text, and flattens the rest to one line.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

func clip(s string, most int) string {
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "..."
	}
	return s
}

// code puts a name in a code span, where GitHub treats it as text.
func code(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(plain(s), "`", "'"))
	if s == "" {
		s = "(unnamed)"
	}
	return "`" + clip(s, maxName) + "`"
}

var notToken = regexp.MustCompile(`[^A-Za-z0-9._:/*-]+`)

// token is for a value that should come from a small vocabulary, such as a
// protocol or a managed policy's name. Anything else in it is noise.
func token(s string) string {
	return clip(notToken.ReplaceAllString(s, "?"), 64)
}

var (
	inline   = regexp.MustCompile("[\\\\`*_\\[\\]|~]")
	leading  = regexp.MustCompile(`^(\s*[0-9]*)([-+=#.)])`)
	www      = regexp.MustCompile(`(?i)\bwww\.`)
	issueRef = regexp.MustCompile(`(?i)\bGH-`)
)

// escape makes s render as the characters it is made of: no formatting, HTML,
// links, images, mentions or references.
func escape(s string) string {
	s = plain(s)
	s = strings.ReplaceAll(s, "@", "@"+zwsp)
	s = strings.ReplaceAll(s, "#", "#"+zwsp)
	s = strings.ReplaceAll(s, "://", ":"+zwsp+"//")
	s = www.ReplaceAllString(s, "www"+zwsp+".")
	s = issueRef.ReplaceAllString(s, "GH"+zwsp+"-")
	s = inline.ReplaceAllString(s, `\$0`)
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// prose is escape for a whole line, except that paired backticks still make code spans. They are
// as inert as escaped text and much easier to read in a list of resources.
func prose(s string) string {
	parts := strings.Split(s, "`")
	if len(parts)%2 == 0 { // an odd number of backticks
		parts = []string{s}
	}
	var b strings.Builder
	for i, p := range parts {
		switch {
		case i%2 == 0:
			b.WriteString(escape(p))
		case strings.TrimSpace(p) != "":
			b.WriteString(code(p))
		}
	}
	return leading.ReplaceAllString(b.String(), `$1\$2`)
}
