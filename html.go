package main

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

var (
	skipTags  = set("script", "style", "head", "title", "template", "noscript")
	blockTags = set("p", "div", "tr", "table", "ul", "ol", "blockquote", "section", "article", "header", "footer",
		"h1", "h2", "h3", "h4", "h5", "h6", "hr", "pre")

	padding    = regexp.MustCompile("(?:[\u200b-\u200f\u2007\u034f\u00ad\ufeff][ \u00a0]*){3,}")
	anySpace   = regexp.MustCompile(`[\s\x{00a0}]+`)
	inlineGaps = regexp.MustCompile("[ \t\u00a0]+")
	lineEdges  = regexp.MustCompile(` ?\n ?`)
	blankLines = regexp.MustCompile(`\n{3,}`)
	webLink    = regexp.MustCompile(`(?i)^(https?|mailto):`)
)

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, i := range items {
		m[i] = true
	}
	return m
}

// stripPadding removes the runs of invisible characters newsletters pad previews with.
// A lone zero-width non-joiner, which Persian needs, survives.
func stripPadding(s string) string { return padding.ReplaceAllString(s, " ") }

// htmlToText reads the token stream, never a tree, so deeply nested mail costs nothing extra.
func htmlToText(src string) string {
	var out strings.Builder
	href, linkStart := "", 0 // the open link; HTML does not nest them
	skip := 0
	z := html.NewTokenizer(strings.NewReader(src))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.TextToken {
			if skip == 0 {
				out.WriteString(anySpace.ReplaceAllString(string(z.Token().Data), " "))
			}
			continue
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken && tt != html.EndTagToken {
			continue
		}
		t := z.Token()
		name := t.Data
		if tt == html.EndTagToken {
			switch {
			case skipTags[name]:
				skip = max(0, skip-1)
			case skip > 0:
			case name == "a":
				if webLink.MatchString(href) && !strings.Contains(out.String()[linkStart:], href) {
					out.WriteString(" (" + href + ")")
				}
				href = ""
			case blockTags[name]:
				out.WriteByte('\n')
			}
			continue
		}
		if name == "body" {
			skip = 0 // an unclosed <head> must not hide the message
		}
		if skipTags[name] && tt == html.StartTagToken {
			skip++
		}
		if skip > 0 {
			continue
		}
		switch {
		case name == "br" || blockTags[name]:
			out.WriteByte('\n')
		case name == "li":
			out.WriteString("\n- ")
		case name == "td" || name == "th":
			out.WriteByte(' ')
		case name == "img":
			if alt := strings.TrimSpace(attr(t, "alt")); alt != "" {
				out.WriteString(" [" + alt + "] ")
			}
		case name == "a" && tt == html.StartTagToken:
			href, linkStart = attr(t, "href"), out.Len()
		}
	}
	s := stripPadding(out.String())
	s = inlineGaps.ReplaceAllString(s, " ")
	s = lineEdges.ReplaceAllString(s, "\n")
	return strings.TrimSpace(blankLines.ReplaceAllString(s, "\n\n"))
}

func attr(t html.Token, key string) string {
	for _, a := range t.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
