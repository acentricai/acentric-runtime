package main

import (
	"fmt"
	"html"
	"html/template"
	"regexp"
	"strings"
)

// markdown renders the little Markdown specs use: paragraphs, lists, tables, code blocks and
// inline code, bold and links.
func markdown(src, area string) template.HTML {
	var b strings.Builder
	lines := strings.Split(strings.TrimSpace(src), "\n")
	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			i++
		case strings.HasPrefix(trimmed, "```"):
			lang := strings.TrimPrefix(trimmed, "```")
			i++
			var code []string
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			i++
			fmt.Fprintf(&b, "<pre class=\"code\" data-lang=\"%s\"><code>%s</code></pre>", html.EscapeString(lang), html.EscapeString(strings.Join(code, "\n")))
		case strings.HasPrefix(trimmed, "|"):
			var rows [][]string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
				rows = append(rows, splitRow(lines[i]))
				i++
			}
			b.WriteString("<div class=\"table\"><table>")
			for r, cells := range rows {
				if r == 1 && isRule(cells) {
					continue
				}
				tag := "td"
				if r == 0 {
					tag = "th"
					b.WriteString("<thead>")
				}
				b.WriteString("<tr>")
				for _, c := range cells {
					fmt.Fprintf(&b, "<%s>%s</%s>", tag, inline(c, area), tag)
				}
				b.WriteString("</tr>")
				if r == 0 {
					b.WriteString("</thead>")
				}
			}
			b.WriteString("</table></div>")
		case strings.HasPrefix(trimmed, "#"):
			fmt.Fprintf(&b, "<h4>%s</h4>", inline(strings.TrimLeft(trimmed, "# "), area))
			i++
		case listItem(trimmed) != "":
			tag := "ul"
			if orderedRe.MatchString(trimmed) {
				tag = "ol"
			}
			fmt.Fprintf(&b, "<%s>", tag)
			for i < len(lines) && listItem(strings.TrimSpace(lines[i])) != "" {
				item := listItem(strings.TrimSpace(lines[i]))
				i++
				for i < len(lines) && strings.HasPrefix(lines[i], "  ") && listItem(strings.TrimSpace(lines[i])) == "" && strings.TrimSpace(lines[i]) != "" {
					item += " " + strings.TrimSpace(lines[i])
					i++
				}
				fmt.Fprintf(&b, "<li>%s</li>", inline(item, area))
			}
			fmt.Fprintf(&b, "</%s>", tag)
		default:
			var para []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if t == "" || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "#") || listItem(t) != "" {
					break
				}
				para = append(para, t)
				i++
			}
			fmt.Fprintf(&b, "<p>%s</p>", inline(strings.Join(para, " "), area))
		}
	}
	return template.HTML(b.String())
}

var (
	orderedRe = regexp.MustCompile(`^\d+\.\s+`)
	codeRe    = regexp.MustCompile("`([^`]+)`")
	boldRe    = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	linkRe    = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	clauseRe  = regexp.MustCompile(`^\[([A-Z]{2,8}-\d{3})\]$`)
)

func listItem(t string) string {
	if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
		return t[2:]
	}
	if m := orderedRe.FindString(t); m != "" {
		return t[len(m):]
	}
	return ""
}

func splitRow(line string) []string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "|")
	t = strings.TrimSuffix(t, "|")
	cells := strings.Split(t, "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

func isRule(cells []string) bool {
	for _, c := range cells {
		if strings.Trim(c, "-: ") != "" {
			return false
		}
	}
	return true
}

// inline renders code spans, bold and links in one line; a code span that is a clause's ID links
// to it.
func inline(s, area string) string {
	var codes []string
	s = codeRe.ReplaceAllStringFunc(s, func(m string) string {
		codes = append(codes, m[1:len(m)-1])
		return fmt.Sprintf("\x00%d\x00", len(codes)-1)
	})
	s = html.EscapeString(s)
	s = boldRe.ReplaceAllString(s, "<strong>$1</strong>")
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		p := linkRe.FindStringSubmatch(m)
		href := p[2]
		if page, frag, _ := strings.Cut(href, "#"); strings.HasSuffix(page, ".md") && !strings.Contains(page, "/") {
			href = "/" + area + "/" + strings.TrimSuffix(page, ".md")
			if frag != "" {
				href += "#" + frag
			}
		}
		return fmt.Sprintf("<a href=\"%s\">%s</a>", href, p[1])
	})
	for i, c := range codes {
		var r string
		if m := clauseRe.FindStringSubmatch(c); m != nil {
			r = fmt.Sprintf("<a class=\"ref\" href=\"#%s\">%s</a>", m[1], m[1])
		} else {
			r = "<code>" + html.EscapeString(c) + "</code>"
		}
		s = strings.Replace(s, fmt.Sprintf("\x00%d\x00", i), r, 1)
	}
	return s
}
