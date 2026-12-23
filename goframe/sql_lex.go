package goframe

import (
	"errors"
	"fmt"
	"strings"
)

type sqlToken struct {
	text  string
	upper string
	start int
	end   int
	kind  sqlTokenKind
}

type sqlTokenKind uint8

const (
	sqlTokenWord sqlTokenKind = iota + 1
	sqlTokenNumber
	sqlTokenQuotedIdent
	sqlTokenString
	sqlTokenSymbol
)

// scanSQLTokens tokenizes SQL while skipping comments and preserving string
// and quoted-identifier boundaries so keyword/delimiter checks never trigger
// on user data inside string literals.
func scanSQLTokens(statement string) []sqlToken {
	var tokens []sqlToken
	n := len(statement)
	i := 0
	for i < n {
		c := statement[i]
		// Skip whitespace.
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		// Skip line comment -- ...
		if c == '-' && i+1 < n && statement[i+1] == '-' {
			i += 2
			for i < n && statement[i] != '\n' {
				i++
			}
			continue
		}
		// Skip block comment /* ... */
		if c == '/' && i+1 < n && statement[i+1] == '*' {
			i += 2
			for i+1 < n && !(statement[i] == '*' && statement[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// Single-quoted string literal ('...' with '' escape).
		if c == '\'' {
			start := i
			i++
			for i < n {
				if statement[i] == '\'' {
					i++
					if i < n && statement[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			tokens = append(tokens, sqlToken{text: statement[start:i], start: start, end: i, kind: sqlTokenString})
			continue
		}
		// Backtick or double-quoted identifier (`...` or "...").
		if c == '`' || c == '"' {
			quote := c
			start := i
			i++
			for i < n {
				if statement[i] == quote {
					i++
					if i < n && statement[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
			tokens = append(tokens, sqlToken{text: statement[start:i], start: start, end: i, kind: sqlTokenQuotedIdent})
			continue
		}
		// Number literal.
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && statement[i] >= '0' && statement[i] <= '9' {
				i++
			}
			text := statement[start:i]
			tokens = append(tokens, sqlToken{text: text, upper: text, start: start, end: i, kind: sqlTokenNumber})
			continue
		}
		// Bare word / identifier / keyword.
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
			start := i
			i++
			for i < n {
				ch := statement[i]
				if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '$' {
					i++
					continue
				}
				break
			}
			text := statement[start:i]
			tokens = append(tokens, sqlToken{text: text, upper: strings.ToUpper(text), start: start, end: i, kind: sqlTokenWord})
			continue
		}
		// Single symbol token.
		text := statement[i : i+1]
		tokens = append(tokens, sqlToken{text: text, upper: text, start: i, end: i + 1, kind: sqlTokenSymbol})
		i++
	}
	return tokens
}

// hasExtraStatementSemicolon reports whether tokens contain a semicolon other
// than a single optional trailing semicolon at the very end of the statement.
func hasExtraStatementSemicolon(tokens []sqlToken) bool {
	for i, tok := range tokens {
		if tok.kind == sqlTokenSymbol && tok.text == ";" && i < len(tokens)-1 {
			return true
		}
	}
	return false
}

func stripTrailingSemicolonTokens(tokens []sqlToken) []sqlToken {
	if len(tokens) > 0 && tokens[len(tokens)-1].kind == sqlTokenSymbol && tokens[len(tokens)-1].text == ";" {
		return tokens[:len(tokens)-1]
	}
	return tokens
}

func hasKeywordToken(tokens []sqlToken, upperKeyword string) bool {
	for _, tok := range tokens {
		if tok.kind == sqlTokenWord && tok.upper == upperKeyword {
			return true
		}
	}
	return false
}

func hasKeywordSequence(tokens []sqlToken, seq ...string) bool {
	if len(seq) == 0 || len(tokens) < len(seq) {
		return false
	}
	for i := 0; i <= len(tokens)-len(seq); i++ {
		matched := true
		for j, want := range seq {
			if tokens[i+j].kind != sqlTokenWord || tokens[i+j].upper != want {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func unquoteSavepointIdent(tok sqlToken) (string, bool) {
	raw := tok.text
	if tok.kind == sqlTokenQuotedIdent && len(raw) >= 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
		raw = raw[1 : len(raw)-1]
	} else if tok.kind != sqlTokenWord {
		return "", false
	}
	if !identifier.MatchString(raw) {
		return "", false
	}
	return raw, true
}

// normalizeSavepointSQL recognizes single-statement SAVEPOINT, RELEASE [SAVEPOINT],
// and ROLLBACK [WORK|TRANSACTION] TO [SAVEPOINT] commands (including GoFrame's
// backtick-quoted savepoint identifiers) and normalizes them for Talon Core.
func normalizeSavepointSQL(tokens []sqlToken) (op string, normalized string, ok bool) {
	if hasExtraStatementSemicolon(tokens) {
		return "", "", false
	}
	t := stripTrailingSemicolonTokens(tokens)
	if len(t) < 2 || t[0].kind != sqlTokenWord {
		return "", "", false
	}
	switch t[0].upper {
	case "SAVEPOINT":
		if len(t) != 2 {
			return "", "", false
		}
		name, valid := unquoteSavepointIdent(t[1])
		if !valid {
			return "", "", false
		}
		return "SAVEPOINT", "SAVEPOINT " + name, true
	case "RELEASE":
		idx := 1
		if idx < len(t) && t[idx].kind == sqlTokenWord && t[idx].upper == "SAVEPOINT" {
			idx++
		}
		if idx != len(t)-1 {
			return "", "", false
		}
		name, valid := unquoteSavepointIdent(t[idx])
		if !valid {
			return "", "", false
		}
		return "RELEASE SAVEPOINT", "RELEASE SAVEPOINT " + name, true
	case "ROLLBACK":
		idx := 1
		if idx < len(t) && t[idx].kind == sqlTokenWord && (t[idx].upper == "WORK" || t[idx].upper == "TRANSACTION") {
			idx++
		}
		if idx >= len(t) || t[idx].kind != sqlTokenWord || t[idx].upper != "TO" {
			return "", "", false
		}
		idx++
		if idx < len(t) && t[idx].kind == sqlTokenWord && t[idx].upper == "SAVEPOINT" {
			idx++
		}
		if idx != len(t)-1 {
			return "", "", false
		}
		name, valid := unquoteSavepointIdent(t[idx])
		if !valid {
			return "", "", false
		}
		return "ROLLBACK TO SAVEPOINT", "ROLLBACK TO SAVEPOINT " + name, true
	default:
		return "", "", false
	}
}

// rewriteOffsetCommaLimit rewrites MySQL-style `LIMIT <offset>, <count>`
// clauses outside string literals/comments into standard SQL
// `LIMIT <count> OFFSET <offset>` so JOIN/CTE/window queries paginate cleanly
// in Talon Core.
func rewriteOffsetCommaLimit(statement string) string {
	tokens := scanSQLTokens(statement)
	type replacement struct {
		start int
		end   int
		text  string
	}
	var reps []replacement
	for i := 0; i+3 < len(tokens); i++ {
		if tokens[i].kind == sqlTokenWord && tokens[i].upper == "LIMIT" &&
			tokens[i+1].kind == sqlTokenNumber &&
			tokens[i+2].kind == sqlTokenSymbol && tokens[i+2].text == "," &&
			tokens[i+3].kind == sqlTokenNumber {
			reps = append(reps, replacement{
				start: tokens[i].start,
				end:   tokens[i+3].end,
				text:  fmt.Sprintf("LIMIT %s OFFSET %s", tokens[i+3].text, tokens[i+1].text),
			})
			i += 3
		}
	}
	if len(reps) == 0 {
		return statement
	}
	var b strings.Builder
	b.Grow(len(statement) + len(reps)*8)
	cursor := 0
	for _, rep := range reps {
		b.WriteString(statement[cursor:rep.start])
		b.WriteString(rep.text)
		cursor = rep.end
	}
	b.WriteString(statement[cursor:])
	return b.String()
}

// checkUnsupportedLockClauses rejects MySQL/Postgres row-locking clauses that
// Talon Core does not implement so callers fail fast instead of silently
// running without a lock.
func checkUnsupportedLockClauses(statement string) error {
	tokens := scanSQLTokens(statement)
	if hasKeywordSequence(tokens, "FOR", "UPDATE") ||
		hasKeywordSequence(tokens, "FOR", "SHARE") ||
		hasKeywordSequence(tokens, "FOR", "NO", "KEY", "UPDATE") ||
		hasKeywordSequence(tokens, "FOR", "KEY", "SHARE") ||
		hasKeywordSequence(tokens, "LOCK", "IN", "SHARE", "MODE") {
		return errors.New("talon: row locking clauses (FOR UPDATE / FOR SHARE / FOR NO KEY UPDATE / FOR KEY SHARE / LOCK IN SHARE MODE) are unsupported")
	}
	return nil
}
