package engine

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokKind int

const (
	tokEOF tokKind = iota
	tokIdent
	tokNumber
	tokString
	tokOp
)

type token struct {
	kind tokKind
	text string
	// numValue holds parsed number tokens.
	num any
	pos int
}

type lexer struct {
	src  string
	i    int
	toks []token
}

func tokenize(src string) ([]token, error) {
	l := &lexer{src: src}
	for l.i < len(l.src) {
		ch := l.src[l.i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			l.i++
		case ch == '-' && l.peek(1) == '-':
			l.skipLineComment()
		case ch == '/' && l.peek(1) == '*':
			l.skipBlockComment()
		case ch == '\'':
			if err := l.lexString(); err != nil {
				return nil, err
			}
		case ch == '"':
			// Double-quoted identifiers are accepted as identifier tokens.
			if err := l.lexQuotedIdent(); err != nil {
				return nil, err
			}
		case ch >= '0' && ch <= '9':
			l.lexNumber()
		case isIdentStart(ch):
			l.lexIdent()
		case strings.ContainsRune("(),;.*+-/=<>", rune(ch)):
			l.lexOp()
		default:
			r, _ := utf8.DecodeRuneInString(l.src[l.i:])
			return nil, fmt.Errorf("位置 %d: 无法识别的字符 %q", l.i, r)
		}
	}
	l.toks = append(l.toks, token{kind: tokEOF, text: "", pos: l.i})
	return l.toks, nil
}

func (l *lexer) peek(n int) byte {
	j := l.i + n
	if j >= len(l.src) {
		return 0
	}
	return l.src[j]
}

func (l *lexer) skipLineComment() {
	l.i += 2
	for l.i < len(l.src) && l.src[l.i] != '\n' {
		l.i++
	}
}

func (l *lexer) skipBlockComment() {
	l.i += 2
	for l.i+1 < len(l.src) {
		if l.src[l.i] == '*' && l.src[l.i+1] == '/' {
			l.i += 2
			return
		}
		l.i++
	}
	l.i = len(l.src)
}

func (l *lexer) lexString() error {
	start := l.i
	l.i++ // opening quote
	var sb strings.Builder
	for l.i < len(l.src) {
		c := l.src[l.i]
		if c == '\'' {
			if l.peek(1) == '\'' {
				sb.WriteByte('\'')
				l.i += 2
				continue
			}
			l.i++ // closing quote
			l.toks = append(l.toks, token{kind: tokString, text: sb.String(), pos: start, num: sb.String()})
			return nil
		}
		if c == '\n' {
			return fmt.Errorf("位置 %d: 字符串未闭合", start)
		}
		sb.WriteByte(c)
		l.i++
	}
	return fmt.Errorf("位置 %d: 字符串未闭合", start)
}

func (l *lexer) lexQuotedIdent() error {
	start := l.i
	l.i++
	var sb strings.Builder
	for l.i < len(l.src) {
		c := l.src[l.i]
		if c == '"' {
			if l.peek(1) == '"' {
				sb.WriteByte('"')
				l.i += 2
				continue
			}
			l.i++
			l.toks = append(l.toks, token{kind: tokIdent, text: sb.String(), pos: start})
			return nil
		}
		sb.WriteByte(c)
		l.i++
	}
	return fmt.Errorf("位置 %d: 标识符未闭合", start)
}

func isIdentStart(b byte) bool {
	if b < 0x80 {
		return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
	}
	r, _ := utf8.DecodeRuneInString(string(b))
	return unicode.IsLetter(r)
}

func isIdentPart(b byte) bool {
	if b < 0x80 {
		return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
	}
	r, _ := utf8.DecodeRuneInString(string(b))
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func (l *lexer) lexIdent() {
	start := l.i
	for l.i < len(l.src) {
		c := l.src[l.i]
		if c < 0x80 {
			if !isIdentPart(c) {
				break
			}
			l.i++
			continue
		}
		r, size := utf8.DecodeRuneInString(l.src[l.i:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			l.i += size
			continue
		}
		break
	}
	word := l.src[start:l.i]
	l.toks = append(l.toks, token{kind: tokIdent, text: word, pos: start})
}

func (l *lexer) lexNumber() {
	start := l.i
	isFloat := false
	for l.i < len(l.src) && l.src[l.i] >= '0' && l.src[l.i] <= '9' {
		l.i++
	}
	if l.i < len(l.src) && l.src[l.i] == '.' {
		// A dot followed by a digit is a decimal point; a trailing dot is
		// handled by the operator lexer for qualified names (not needed here
		// but we only consume when a digit follows).
		if l.i+1 < len(l.src) && l.src[l.i+1] >= '0' && l.src[l.i+1] <= '9' {
			isFloat = true
			l.i++
			for l.i < len(l.src) && l.src[l.i] >= '0' && l.src[l.i] <= '9' {
				l.i++
			}
		}
	}
	// exponent
	if l.i < len(l.src) && (l.src[l.i] == 'e' || l.src[l.i] == 'E') {
		j := l.i + 1
		if j < len(l.src) && (l.src[j] == '+' || l.src[j] == '-') {
			j++
		}
		if j < len(l.src) && l.src[j] >= '0' && l.src[j] <= '9' {
			isFloat = true
			l.i = j
			for l.i < len(l.src) && l.src[l.i] >= '0' && l.src[l.i] <= '9' {
				l.i++
			}
		}
	}
	text := l.src[start:l.i]
	var num any
	if isFloat {
		f, err := parseFloatLenient(text)
		if err != nil {
			l.toks = append(l.toks, token{kind: tokNumber, text: text, pos: start, num: int64(0)})
			return
		}
		num = f
	} else {
		var n int64
		_, err := fmt.Sscanf(text, "%d", &n)
		if err != nil {
			// overflow: keep as float
			f, _ := parseFloatLenient(text)
			num = f
		} else {
			num = n
		}
	}
	l.toks = append(l.toks, token{kind: tokNumber, text: text, pos: start, num: num})
}

func (l *lexer) lexOp() {
	start := l.i
	c := l.src[l.i]
	two := string(c)
	if l.i+1 < len(l.src) {
		pair := l.src[l.i : l.i+2]
		if pair == "<=" || pair == ">=" || pair == "<>" || pair == "!=" {
			two = pair
			l.i += 2
			l.toks = append(l.toks, token{kind: tokOp, text: two, pos: start})
			return
		}
	}
	l.i++
	l.toks = append(l.toks, token{kind: tokOp, text: two, pos: start})
}
