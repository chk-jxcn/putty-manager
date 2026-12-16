package main

import (
	"strings"
	"unicode/utf8"
)

// CleanText converts raw terminal output into plain text: escape
// sequences are removed, CR/LF are normalised and carriage-return or
// backspace overwrites are applied per line, so progress bars and
// shell line editing end up as their final visible text.
func CleanText(b []byte) string {
	var out strings.Builder
	line := make([]rune, 0, 256)
	col := 0

	flush := func() {
		// trim trailing spaces
		end := len(line)
		for end > 0 && line[end-1] == ' ' {
			end--
		}
		out.WriteString(string(line[:end]))
		line = line[:0]
		col = 0
	}
	put := func(r rune) {
		if col < len(line) {
			line[col] = r
		} else {
			for len(line) < col {
				line = append(line, ' ')
			}
			line = append(line, r)
		}
		col++
	}

	i := 0
	n := len(b)
	for i < n {
		c := b[i]
		switch {
		case c == 0x1b:
			i = skipEscape(b, i)
			continue
		case c == 0x9b: // 8-bit CSI (only if not valid UTF-8 lead)
			i = skipCSI(b, i+1)
			continue
		case c == '\r':
			if i+1 < n && b[i+1] == '\n' {
				flush()
				out.WriteByte('\n')
				i += 2
				continue
			}
			col = 0
			i++
			continue
		case c == '\n':
			flush()
			out.WriteByte('\n')
			i++
			continue
		case c == '\b':
			if col > 0 {
				col--
			}
			i++
			continue
		case c == '\t':
			next := (col/8 + 1) * 8
			for col < next {
				put(' ')
			}
			i++
			continue
		case c < 0x20 || c == 0x7f:
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size <= 1 {
			// Not UTF-8: treat as Latin-1 so nothing is lost.
			r = rune(c)
			size = 1
		}
		put(r)
		i += size
	}
	if len(line) > 0 {
		// The last, unterminated line is usually a prompt: keep its
		// trailing spaces so patterns like `\$ $` match.
		out.WriteString(string(line))
	}
	return out.String()
}

func skipCSI(b []byte, i int) int {
	for i < len(b) {
		c := b[i]
		i++
		if c >= 0x40 && c <= 0x7e {
			break
		}
	}
	return i
}

// skipEscape returns the index just past the escape sequence starting
// at b[i] (which is ESC).
func skipEscape(b []byte, i int) int {
	n := len(b)
	if i+1 >= n {
		return n
	}
	c := b[i+1]
	switch {
	case c == '[':
		return skipCSI(b, i+2)
	case c == ']' || c == 'P' || c == '^' || c == '_' || c == 'X':
		// string terminated by BEL or ST (ESC \)
		j := i + 2
		for j < n {
			if b[j] == 0x07 {
				return j + 1
			}
			if b[j] == 0x1b && j+1 < n && b[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	case c == '(' || c == ')' || c == '*' || c == '+' || c == '-' ||
		c == '.' || c == '/' || c == '#' || c == '%' || c == ' ':
		if i+2 < n {
			return i + 3
		}
		return n
	default:
		return i + 2
	}
}

// lastLine returns the last line of s (after the final newline).
func lastLine(s string) string {
	if k := strings.LastIndexByte(s, '\n'); k >= 0 {
		return s[k+1:]
	}
	return s
}
