package repo

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/arqueon/dux-mail/core/ent/message"
	"github.com/arqueon/dux-mail/core/ent/predicate"
	"github.com/arqueon/dux-mail/core/ent/thread"
)

// External-content indexes avoid storing another copy of cached mail bodies.
// Triggers cover sync, optimistic mutations, pruning and cascading deletes.
// Backfill and trigger installation are atomic, and only run once per index.
// See https://www.sqlite.org/fts5.html#the_trigram_tokenizer.
func migrateSearch(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, index := range []struct{ table, name, columns string }{
		{"threads", "thread_search", "subject, snippet"},
		{"messages", "message_search", `"from", body_text`},
	} {
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", index.name).Scan(&exists); err != nil {
			return err
		}
		// Identifiers are constants above, never user input.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(
			`CREATE VIRTUAL TABLE IF NOT EXISTS %s USING fts5(%s, content='%s', content_rowid='id', tokenize='trigram', detail=none, columnsize=0)`,
			index.name, index.columns, index.table)); err != nil {
			return err
		}
		oldValues, newValues := "old.id", "new.id"
		for _, column := range strings.Split(index.columns, ", ") {
			oldValues += ", old." + column
			newValues += ", new." + column
		}
		insert := fmt.Sprintf("INSERT INTO %s(rowid, %s) VALUES (%s);", index.name, index.columns, newValues)
		remove := fmt.Sprintf("INSERT INTO %s(%s, rowid, %s) VALUES ('delete', %s);", index.name, index.name, index.columns, oldValues)
		for _, trigger := range []struct{ suffix, event, body string }{
			{"ai", "INSERT", insert},
			{"ad", "DELETE", remove},
			{"au", "UPDATE OF " + index.columns, remove + insert},
		} {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS %s_%s AFTER %s ON %s BEGIN %s END",
				index.name, trigger.suffix, trigger.event, index.table, trigger.body)); err != nil {
				return err
			}
		}
		if exists == 0 {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s(%s) VALUES ('rebuild')", index.name, index.name)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func searchPredicate(query string) predicate.Thread {
	preds := buildSearchPredicates(query)
	if len(preds) == 0 {
		return func(s *entsql.Selector) {}
	}
	if len(preds) == 1 {
		return preds[0]
	}
	return thread.And(preds...)
}

type searchToken struct {
	op    string
	value string
}

func buildSearchPredicates(raw string) []predicate.Thread {
	tokens := tokenizeSearch(raw)
	preds := make([]predicate.Thread, 0, len(tokens))
	for _, tok := range tokens {
		switch tok.op {
		case "from":
			preds = append(preds, fromSearchPredicate(tok.value))
		case "to":
			preds = append(preds, toSearchPredicate(tok.value))
		case "subject":
			preds = append(preds, subjectSearchPredicate(tok.value))
		case "has":
			switch strings.ToLower(tok.value) {
			case "attachment", "attachments":
				preds = append(preds, thread.HasAttachmentsEQ(true))
			default:
				preds = append(preds, literalSearchPredicate(tok.op+":"+tok.value))
			}
		case "is":
			switch strings.ToLower(tok.value) {
			case "unread":
				preds = append(preds, thread.UnreadEQ(true))
			case "read":
				preds = append(preds, thread.UnreadEQ(false))
			case "starred":
				preds = append(preds, thread.StarredEQ(true))
			case "unstarred":
				preds = append(preds, thread.StarredEQ(false))
			default:
				preds = append(preds, literalSearchPredicate(tok.op+":"+tok.value))
			}
		case "since", "after":
			if t, ok := parseSearchDate(tok.value); ok {
				preds = append(preds, thread.LastMessageAtGTE(t))
			} else {
				preds = append(preds, literalSearchPredicate(tok.op+":"+tok.value))
			}
		case "before":
			if t, ok := parseSearchDate(tok.value); ok {
				preds = append(preds, thread.LastMessageAtLT(t))
			} else {
				preds = append(preds, literalSearchPredicate(tok.op+":"+tok.value))
			}
		default:
			preds = append(preds, literalSearchPredicate(tok.value))
		}
	}
	return preds
}

func parseSearchDate(value string) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-01-02", value, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func tokenizeSearch(raw string) []searchToken {
	var tokens []searchToken
	i := 0
	for i < len(raw) {
		for i < len(raw) {
			r, size := utf8.DecodeRuneInString(raw[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		if i >= len(raw) {
			break
		}
		if raw[i] == '"' {
			if end := strings.IndexByte(raw[i+1:], '"'); end >= 0 {
				val := raw[i+1 : i+1+end]
				i += end + 2
				if val != "" {
					tokens = append(tokens, searchToken{value: val})
				}
				continue
			}
		}
		start := i
		for i < len(raw) {
			r, size := utf8.DecodeRuneInString(raw[i:])
			if unicode.IsSpace(r) {
				break
			}
			if raw[i] == '"' && i > start && raw[i-1] == ':' {
				op := strings.ToLower(raw[start : i-1])
				if isSearchOperator(op) {
					if end := strings.IndexByte(raw[i+1:], '"'); end >= 0 {
						val := raw[i+1 : i+1+end]
						i += end + 2
						if val != "" {
							tokens = append(tokens, searchToken{op: op, value: val})
						}
						goto nextToken
					}
				}
			}
			i += size
		}
		{
			word := raw[start:i]
			if colon := strings.IndexByte(word, ':'); colon > 0 && colon < len(word)-1 {
				op := strings.ToLower(word[:colon])
				if isSearchOperator(op) {
					tokens = append(tokens, searchToken{op: op, value: word[colon+1:]})
					goto nextToken
				}
			}
			tokens = append(tokens, searchToken{value: word})
		}
	nextToken:
	}
	return tokens
}

func isSearchOperator(op string) bool {
	switch op {
	case "from", "to", "subject", "has", "is", "since", "after", "before":
		return true
	default:
		return false
	}
}

func columnSearchSQL(table, sqlCol, term string) (string, []any) {
	if asciiRun := longestSearchASCIIRun(term); len(asciiRun) >= 3 {
		// LIKE without ESCAPE lets FTS5 use its trigram index. Limiting the LIKE
		// needle to an ASCII non-wildcard run avoids SQLite's ASCII-only LIKE
		// rejecting non-ASCII uppercase characters (e.g. 'INFORMACIÓN'), while
		// instr(utf8_lower(...)) enforces exact UTF-8 literal matching.
		ftsTable := "thread_search"
		if table == "messages" {
			ftsTable = "message_search"
		}
		return fmt.Sprintf(`SELECT rowid FROM %s WHERE %s LIKE ? AND instr(utf8_lower(%s), ?) > 0`, ftsTable, sqlCol, sqlCol), []any{"%" + asciiRun + "%", term}
	}
	return fmt.Sprintf(`SELECT id FROM %s WHERE instr(utf8_lower(%s), ?) > 0`, table, sqlCol), []any{term}
}

func longestSearchASCIIRun(s string) string {
	bestStart, bestLen := 0, 0
	curStart := -1
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < utf8.RuneSelf && b != '%' && b != '_' {
			if curStart < 0 {
				curStart = i
			}
			if curLen := i - curStart + 1; curLen > bestLen {
				bestStart = curStart
				bestLen = curLen
			}
		} else {
			curStart = -1
		}
	}
	return s[bestStart : bestStart+bestLen]
}

func literalSearchPredicate(term string) predicate.Thread {
	term = strings.ToLower(term)
	if len(longestSearchASCIIRun(term)) < 3 {
		return func(s *entsql.Selector) {
			s.Where(entsql.ExprP(s.C("id")+` IN (
				SELECT id FROM threads WHERE instr(utf8_lower(subject), ?) > 0 OR instr(utf8_lower(snippet), ?) > 0
				UNION SELECT `+message.ThreadColumn+` FROM messages WHERE instr(utf8_lower("from"), ?) > 0 OR instr(utf8_lower(body_text), ?) > 0
			)`, term, term, term, term))
		}
	}
	subSQL, subArgs := columnSearchSQL("threads", "subject", term)
	snipSQL, snipArgs := columnSearchSQL("threads", "snippet", term)
	fromSQL, fromArgs := columnSearchSQL("messages", `"from"`, term)
	bodySQL, bodyArgs := columnSearchSQL("messages", "body_text", term)
	args := make([]any, 0, len(subArgs)+len(snipArgs)+len(fromArgs)+len(bodyArgs))
	args = append(args, subArgs...)
	args = append(args, snipArgs...)
	args = append(args, fromArgs...)
	args = append(args, bodyArgs...)
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP(s.C("id")+` IN (
			`+subSQL+`
			UNION `+snipSQL+`
			UNION SELECT `+message.ThreadColumn+` FROM messages WHERE id IN (
				`+fromSQL+`
				UNION `+bodySQL+`
			))`, args...))
	}
}

func subjectSearchPredicate(term string) predicate.Thread {
	term = strings.ToLower(term)
	q, args := columnSearchSQL("threads", "subject", term)
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP(s.C("id")+` IN (`+q+`)`, args...))
	}
}

func fromSearchPredicate(term string) predicate.Thread {
	term = strings.ToLower(term)
	q, args := columnSearchSQL("messages", `"from"`, term)
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP(s.C("id")+` IN (
			SELECT `+message.ThreadColumn+` FROM messages WHERE id IN (`+q+`)
		)`, args...))
	}
}

func toSearchPredicate(term string) predicate.Thread {
	term = strings.ToLower(term)
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP(s.C("id")+` IN (
			SELECT `+message.ThreadColumn+` FROM messages WHERE instr(utf8_lower("to"), ?) > 0
		)`, term))
	}
}
