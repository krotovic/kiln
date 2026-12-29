package language

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

type tokenKind uint8

const (
	tokEOF tokenKind = iota
	tokNumber
	tokString
	tokIdent
	tokOp // operators and punctuation; the text says which
)

type token struct {
	kind tokenKind
	text string  // the operator, identifier or decoded string
	num  float64 // for numbers
	pos  int     // 0-based byte offset
	end  int     // the byte offset after it
	nl   bool    // a line break comes before it (scripts end statements there)
}

// comment is a // or /* */ comment of a script, kept for doc comments and the formatter.
type comment struct {
	start, end int
	text       string
}

// operators, longest first so "<=" wins over "<".
var operators = []string{"&&", "||", "==", "!=", "<=", ">=", "+", "-", "*", "/", "%", "<", ">", "!", "?", ":", "(", ")", ","}

// scriptOperators are the operators and punctuation of scripts, longest first.
var scriptOperators = []string{
	"===", "!==", "...",
	"&&", "||", "==", "!=", "<=", ">=", "+=", "-=", "*=", "/=", "%=", "++", "--",
	"+", "-", "*", "/", "%", "<", ">", "!", "?", ":", "(", ")", ",", ".", "[", "]", "{", "}", ";", "=",
}

// lex reads an expression's tokens. Punctuation only scripts use is refused with a message that says so.
func lex(src string) ([]token, error) {
	toks, _, err := lexMode(src, false)
	return toks, err
}

// lexScript reads a script's tokens: it also skips // and /* */ comments, reads strings in single quotes and the
// escapes \n, \t, \r and \', and knows the punctuation of statements.
func lexScript(src string) ([]token, []comment, error) { return lexMode(src, true) }

func lexMode(src string, script bool) ([]token, []comment, error) {
	var failed *Error
	toks, comments := lexAll(src, script, func(err *Error) bool {
		failed = err
		return false
	})
	if failed != nil {
		return nil, nil, failed
	}
	return toks, comments, nil
}

// lexTolerant reads a script's tokens past what isn't one, for tools, and gives every error it met.
func lexTolerant(src string) ([]token, []comment, []*Error) {
	var errs []*Error
	toks, comments := lexAll(src, true, func(err *Error) bool {
		errs = append(errs, err)
		return true
	})
	return toks, comments, errs
}

// lexAll reads the tokens of src. It gives each error to fail, and goes on when that says so: a text that doesn't
// end does with its line, a comment with the source, a bad number stands, and other characters are left out.
func lexAll(src string, script bool, fail func(*Error) bool) ([]token, []comment) {
	ops := operators
	if script {
		ops = scriptOperators
	}
	var toks []token
	var comments []comment
	nl, emitted := false, 0
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			nl = true
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case script && c == '/' && i+1 < len(src) && src[i+1] == '/':
			start := i
			for i < len(src) && src[i] != '\n' {
				i++
			}
			comments = append(comments, comment{start: start, end: i, text: src[start:i]})
		case script && c == '/' && i+1 < len(src) && src[i+1] == '*':
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				if !fail(compileErr(i, "unterminated comment")) {
					return nil, nil
				}
				comments = append(comments, comment{start: i, end: len(src), text: src[i:]})
				i = len(src)
				continue
			}
			if strings.Contains(src[i:i+2+end], "\n") {
				nl = true
			}
			comments = append(comments, comment{start: i, end: i + end + 4, text: src[i : i+end+4]})
			i += end + 4
		case isDigit(c) || (c == '.' && i+1 < len(src) && isDigit(src[i+1])):
			start := i
			for i < len(src) && (isDigit(src[i]) || src[i] == '.' || digitSeparator(src, i)) {
				i++
			}
			if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
				j := i + 1
				if j < len(src) && (src[j] == '+' || src[j] == '-') {
					j++
				}
				if j < len(src) && isDigit(src[j]) {
					for i = j; i < len(src) && (isDigit(src[i]) || digitSeparator(src, i)); i++ {
					}
				}
			}
			f, err := strconv.ParseFloat(strings.ReplaceAll(src[start:i], "_", ""), 64)
			var bad *Error
			switch {
			case err != nil || math.IsInf(f, 0):
				bad = compileErr(start, "bad number %q", src[start:i])
			case i < len(src) && src[i] == '_':
				bad = compileErr(i, "a _ in a number goes between two digits, as in 1_000_000")
			case i < len(src) && isIdentStart(src[i]):
				bad = compileErr(start, "bad number %q", src[start:i+1])
			}
			if bad != nil {
				if !fail(bad) {
					return nil, nil
				}
				for f = 0; i < len(src) && (isIdentStart(src[i]) || isDigit(src[i])); i++ {
				}
			}
			toks = append(toks, token{kind: tokNumber, num: f, pos: start, nl: nl})
		case c == '"' || (script && c == '\''):
			start := i
			text, next, err := lexString(src, i, script)
			if err != nil {
				if !fail(err) {
					return nil, nil
				}
				next = stringEnd(src, i)
			}
			i = next
			toks = append(toks, token{kind: tokString, text: text, pos: start, nl: nl})
		case isIdentStart(c):
			start := i
			for i < len(src) && (isIdentStart(src[i]) || isDigit(src[i])) {
				i++
			}
			toks = append(toks, token{kind: tokIdent, text: src[start:i], pos: start, nl: nl})
		default:
			op := ""
			for _, o := range ops {
				if strings.HasPrefix(src[i:], o) {
					op = o
					break
				}
			}
			if op == "" {
				if !script && strings.ContainsRune(".[]{};='", rune(c)) {
					fail(compileErr(i, "%q is not allowed in an expression", string(c)))
					return nil, nil
				}
				what, size := string(src[i]), 1
				if script {
					r, n := utf8.DecodeRuneInString(src[i:])
					what, size = string(r), n
				}
				if !fail(compileErr(i, "unexpected %q", what)) {
					return nil, nil
				}
				i += size
				continue
			}
			toks = append(toks, token{kind: tokOp, text: op, pos: i, nl: nl})
			i += len(op)
		}
		if len(toks) > emitted {
			toks[len(toks)-1].end = i
			emitted, nl = len(toks), false
		}
	}
	return append(toks, token{kind: tokEOF, pos: len(src), end: len(src), nl: nl}), comments
}

// stringEnd is where a text that can't be read ends: after its closing quote, or at the end of the line.
func stringEnd(src string, i int) int {
	quote := src[i]
	for i++; i < len(src) && src[i] != '\n'; i++ {
		if src[i] == '\\' && i+1 < len(src) && src[i+1] != '\n' {
			i++
		} else if src[i] == quote {
			return i + 1
		}
	}
	return i
}

// lexString reads the string literal starting at src[i] and returns its text and the offset after it.
// Expressions allow only \" and \\; scripts also \', \n, \t and \r, and strings in single quotes.
func lexString(src string, i int, script bool) (string, int, *Error) {
	start := i
	quote := src[i]
	var b strings.Builder
	i++
	for {
		if i >= len(src) || (script && src[i] == '\n') {
			return "", 0, compileErr(start, "unterminated string")
		}
		if src[i] == quote {
			return b.String(), i + 1, nil
		}
		if src[i] == '\\' {
			if i+1 >= len(src) {
				return "", 0, compileErr(start, "unterminated string")
			}
			e := src[i+1]
			switch {
			case e == '"' || e == '\\':
				b.WriteByte(e)
			case script && e == '\'':
				b.WriteByte(e)
			case script && e == 'n':
				b.WriteByte('\n')
			case script && e == 't':
				b.WriteByte('\t')
			case script && e == 'r':
				b.WriteByte('\r')
			case script:
				return "", 0, compileErr(i, `unknown escape \%c (use \", \', \\, \n, \t or \r)`, e)
			default:
				return "", 0, compileErr(i, `only \" and \\ escapes are allowed`)
			}
			i += 2
			continue
		}
		b.WriteByte(src[i])
		i++
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// digitSeparator reports whether src[i] is a _ between two digits, which numbers may have for readability:
// 1_000_000.
func digitSeparator(src string, i int) bool {
	return src[i] == '_' && i > 0 && isDigit(src[i-1]) && i+1 < len(src) && isDigit(src[i+1])
}
func isIdentStart(c byte) bool { return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
