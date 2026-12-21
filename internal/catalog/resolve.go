package catalog

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bochlab/waystone/internal/auth"
)

// Visit counts are best effort; don't make a valid redirect wait for the
// database's usual write lock timeout.
const visitAccountingTimeout = 100 * time.Millisecond

func (s Store) Resolve(ctx context.Context, user auth.User, provider, input string, navigate bool) (Resolution, error) {
	result := Resolution{Suggestions: []Shortcut{}}
	provider = key(provider)
	input = strings.TrimSpace(input)
	if !keyPattern.MatchString(provider) || !clean(input, 4096) {
		return result, invalid("Invalid provider or query. Use at most 4096 bytes of plain text.")
	}
	keyword, args := input, ""
	if i := strings.IndexFunc(input, unicode.IsSpace); i >= 0 {
		keyword, args = input[:i], strings.TrimSpace(input[i:])
	}
	keyword = key(keyword)
	// Read the fallback and effective shortcut in one snapshot. A rename must
	// never turn a saved keyword into an external search.
	var providerID, template, id, target string
	err := s.DB.QueryRowContext(ctx, `SELECT p.id,p.template,COALESCE(s.id,''),COALESCE(s.url,'')
 FROM providers p
 LEFT JOIN keywords k ON k.provider=p.key AND k.keyword=$2 AND k.scope IN ('',$3)
 LEFT JOIN shortcuts s ON s.id=k.shortcut AND NOT s.stale AND (s.owner IS NULL OR s.owner=$3)
 WHERE p.key=$1 AND p.enabled
 ORDER BY s.id IS NULL,k.scope DESC LIMIT 1`, provider, keyword, user.ID).Scan(&providerID, &template, &id, &target)
	if errors.Is(err, sql.ErrNoRows) {
		result.Message = "This provider is unavailable."
		return result, nil
	}
	if err != nil {
		return result, err
	}
	switch {
	case id != "":
		result.URL, result.Message = expand(target, args)
	case input == "":
		result.Message = "Enter a keyword to continue."
	case template != "":
		result.URL, result.Message = expand(template, input)
	default:
		result.Message = "No matching shortcut."
	}
	if result.URL == "" {
		// The browser fetches suggestions through /api/resolve after loading a miss.
		if !navigate && user.ID != "" && len(keyword) <= 64 {
			result.Suggestions, err = s.suggestions(ctx, user, provider, keyword)
			return result, err
		}
		return result, nil
	}
	if navigate {
		visitCtx, cancel := context.WithTimeout(ctx, visitAccountingTimeout)
		defer cancel()
		if err := s.transaction(visitCtx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(visitCtx, "UPDATE providers SET uses=uses+1 WHERE id=$1", providerID); err != nil {
				return err
			}
			if id != "" {
				_, err := tx.ExecContext(visitCtx, "UPDATE shortcuts SET uses=uses+1 WHERE id=$1", id)
				return err
			}
			return nil
		}); err != nil {
			// Database errors may contain query values or other private details.
			slog.Warn("could not record redirect visit", "timed_out", errors.Is(visitCtx.Err(), context.DeadlineExceeded))
		}
	}
	return result, nil
}

func (s Store) suggestions(ctx context.Context, user auth.User, provider, q string) ([]Shortcut, error) {
	// Suggestions launch by keyword. Exclude destinations hidden by personal overrides.
	rows, err := s.DB.QueryContext(ctx, "SELECT "+shortcutColumns+` FROM shortcuts s
 WHERE (s.owner IS NULL OR s.owner=$1) AND s.provider=$2 AND NOT s.stale AND NOT EXISTS (
 SELECT 1 FROM keywords k WHERE k.provider=s.provider AND k.keyword=s.keyword
 AND k.scope=$1 AND k.shortcut<>s.id)
 ORDER BY s.uses DESC,s.keyword,s.owner IS NULL,s.id`, user.ID, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		item     Shortcut
		distance int
	}
	const size = 5
	ranked := make([]candidate, 0, size+1)
	for rows.Next() {
		item, err := scanShortcut(rows)
		if err != nil {
			return nil, err
		}
		score := 65
		for _, k := range append([]string{item.Keyword}, item.Aliases...) {
			if strings.HasPrefix(k, q) {
				score = 0
				break
			}
			score = min(score, distance(q, k))
		}
		if score > max(2, len(q)/3) {
			continue
		}
		// Rows arrive in tie-break order. Keep only the five closest matches.
		pos := len(ranked)
		for pos > 0 && ranked[pos-1].distance > score {
			pos--
		}
		if pos < size {
			ranked = slices.Insert(ranked, pos, candidate{item, score})
			ranked = ranked[:min(size, len(ranked))]
		}
		if len(ranked) == size && ranked[size-1].distance == 0 {
			break
		}
	}
	out := []Shortcut{}
	for _, c := range ranked {
		out = append(out, c.item)
	}
	return out, rows.Err()
}

// Levenshtein distance for the bounded ASCII keyword space.
func distance(a, b string) int {
	var row [65]int
	for i := 0; i <= len(b); i++ {
		row[i] = i
	}
	for i := 0; i < len(a); i++ {
		diagonal := row[0]
		row[0]++
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i] == b[j-1] {
				cost = 0
			}
			row[j], diagonal = min(row[j]+1, row[j-1]+1, diagonal+cost), row[j]
		}
	}
	return row[len(b)]
}
