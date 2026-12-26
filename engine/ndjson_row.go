package engine

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// rowParser parses a line that holds one row, several times faster than
// encoding/json does. It gives what decodeRow gives, or says that the line is
// not one JSON object and leaves it to decodeRow, which knows what to report.
type rowParser struct {
	line []byte
	at   int
	keys []string // of the last row, whose text the next one shares
	buf  []byte   // to build a text in
}

// maxRowDepth is how deep a list or an object can be in others in a row that
// rowParser takes.
const maxRowDepth = 100

func (p *rowParser) parse(line []byte) (common.DataRow, bool) {
	p.line, p.at = line, 0
	if !p.take('{') {
		return nil, false
	}
	row := make(common.DataRow, len(p.keys))
	ok := p.object(row, 0)
	p.skipSpace()
	return row, ok && p.at == len(p.line)
}

// object reads the rest of an object, whose brace has been read, into cells.
func (p *rowParser) object(cells map[string]any, depth int) bool {
	if p.take('}') {
		return true
	}
	for n := 0; ; n++ {
		raw, plain, ok := p.text()
		if !ok || !p.take(':') {
			return false
		}
		key := ""
		if plain && n < len(p.keys) && p.keys[n] == string(raw) {
			key = p.keys[n]
		} else {
			if key, ok = p.unquoted(raw, plain); !ok {
				return false
			}
			if depth == 0 {
				p.keys = append(p.keys[:min(n, len(p.keys))], key)
			}
		}
		if cells[key], ok = p.value(depth); !ok {
			return false
		}
		if p.take('}') {
			return true
		}
		if !p.take(',') {
			return false
		}
	}
}

func (p *rowParser) list(depth int) ([]any, bool) {
	items := []any{}
	if p.take(']') {
		return items, true
	}
	for {
		item, ok := p.value(depth)
		if !ok {
			return nil, false
		}
		items = append(items, item)
		if p.take(']') {
			return items, true
		}
		if !p.take(',') {
			return nil, false
		}
	}
}

func (p *rowParser) value(depth int) (any, bool) {
	p.skipSpace()
	if p.at == len(p.line) {
		return nil, false
	}
	switch p.line[p.at] {
	case '"':
		raw, plain, ok := p.text()
		if !ok {
			return nil, false
		}
		return p.unquoted(raw, plain)
	case 't':
		return true, p.word("true")
	case 'f':
		return false, p.word("false")
	case 'n':
		return nil, p.word("null")
	case '[':
		p.at++
		if depth == maxRowDepth {
			return nil, false
		}
		return p.list(depth + 1)
	case '{':
		p.at++
		if depth == maxRowDepth {
			return nil, false
		}
		cells := map[string]any{}
		return cells, p.object(cells, depth+1)
	}
	return p.number()
}

// text reads a string. raw is what is between the quotes, and plain says that
// this is the text itself: nothing is escaped, and it is valid UTF-8.
func (p *rowParser) text() (raw []byte, plain, ok bool) {
	if !p.take('"') {
		return nil, false, false
	}
	start, escaped, ascii := p.at, false, true
	for ; p.at < len(p.line); p.at++ {
		switch c := p.line[p.at]; {
		case c == '"':
			raw = p.line[start:p.at]
			p.at++
			return raw, !escaped && (ascii || utf8.Valid(raw)), true
		case c == '\\':
			escaped = true
			p.at++ // what follows does not end the string
		case c >= utf8.RuneSelf:
			ascii = false
		case c < ' ':
			return nil, false, false
		}
	}
	return nil, false, false
}

func (p *rowParser) unquoted(raw []byte, plain bool) (string, bool) {
	if plain {
		return string(raw), true
	}
	if !utf8.Valid(raw) {
		var text string
		err := json.Unmarshal(slices.Concat([]byte{'"'}, raw, []byte{'"'}), &text)
		return text, err == nil
	}
	p.buf = p.buf[:0]
	for {
		at := bytes.IndexByte(raw, '\\')
		if at < 0 {
			return string(append(p.buf, raw...)), true
		}
		p.buf = append(p.buf, raw[:at]...)
		escape := raw[at+1]
		raw = raw[at+2:]
		switch escape {
		case '"', '\\', '/':
			p.buf = append(p.buf, escape)
		case 'b':
			p.buf = append(p.buf, '\b')
		case 'f':
			p.buf = append(p.buf, '\f')
		case 'n':
			p.buf = append(p.buf, '\n')
		case 'r':
			p.buf = append(p.buf, '\r')
		case 't':
			p.buf = append(p.buf, '\t')
		case 'u':
			r, ok := hexRune(raw)
			if !ok {
				return "", false
			}
			raw = raw[4:]
			if utf16.IsSurrogate(r) {
				// Two make one character. Half of one is written as U+FFFD.
				var low rune
				if bytes.HasPrefix(raw, []byte(`\u`)) {
					low, _ = hexRune(raw[2:])
				}
				if r = utf16.DecodeRune(r, low); r != utf8.RuneError {
					raw = raw[6:]
				}
			}
			p.buf = utf8.AppendRune(p.buf, r)
		default:
			return "", false
		}
	}
}

// hexRune reads the four digits of a \u escape.
func hexRune(digits []byte) (rune, bool) {
	var unit [2]byte
	if len(digits) < 4 {
		return 0, false
	}
	if _, err := hex.Decode(unit[:], digits[:4]); err != nil {
		return 0, false
	}
	return rune(unit[0])<<8 | rune(unit[1]), true
}

// number reads a number that JSON allows, as NormalizeJSONNumbers gives it.
func (p *rowParser) number() (any, bool) {
	start, whole := p.at, true
	p.skip('-')
	if !p.skip('0') && !p.digits() {
		return nil, false
	}
	if p.skip('.') {
		whole = false
		if !p.digits() {
			return nil, false
		}
	}
	if p.skip('e') || p.skip('E') {
		whole = false
		if !p.skip('+') {
			p.skip('-')
		}
		if !p.digits() {
			return nil, false
		}
	}
	text := p.line[start:p.at]
	if whole {
		if n, err := strconv.ParseInt(string(text), 10, 64); err == nil {
			return n, true
		}
	} else if f, err := strconv.ParseFloat(string(text), 64); err == nil {
		return f, true
	}
	return common.NormalizeJSONNumbers(json.Number(text)), true
}

func (p *rowParser) digits() bool {
	start := p.at
	for p.at < len(p.line) && '0' <= p.line[p.at] && p.line[p.at] <= '9' {
		p.at++
	}
	return p.at > start
}

func (p *rowParser) word(w string) bool {
	if len(p.line)-p.at < len(w) || string(p.line[p.at:p.at+len(w)]) != w {
		return false
	}
	p.at += len(w)
	return true
}

// skip goes past c if it is next.
func (p *rowParser) skip(c byte) bool {
	if p.at == len(p.line) || p.line[p.at] != c {
		return false
	}
	p.at++
	return true
}

// take goes past c if it is next, and past the space before it.
func (p *rowParser) take(c byte) bool {
	p.skipSpace()
	return p.skip(c)
}

func (p *rowParser) skipSpace() {
	for p.at < len(p.line) {
		switch p.line[p.at] {
		case ' ', '\t', '\r', '\n':
			p.at++
		default:
			return
		}
	}
}
