package store

import (
	"context"
	"strings"
	"time"
)

// Subscriber is a sender with links waiting to be announced.
type Subscriber struct {
	User int64
	// Addr is the chat the notice goes to: a numeric id, or "@name" for a bot.
	Addr string
}

// matches is true when the tag of link l falls under the pattern of subscription s. It means the
// same as a search: a plain tag is a prefix, a wildcard has to match the whole tag.
const matches = `l.tag GLOB CASE WHEN instr(s.pattern,'*') THEN s.pattern ELSE s.pattern||'*' END`

// Subscribe stores a pattern for a sender. It returns false when the sender already holds max
// other patterns.
func (s *Store) Subscribe(ctx context.Context, user int64, pattern, addr string, max int) (bool, error) {
	var others int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM subs WHERE user_id=? AND pattern<>?`, user, pattern).Scan(&others); err != nil {
		return false, err
	}
	if others >= max {
		return false, nil
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO subs(user_id, pattern, addr) VALUES(?,?,?)`, user, pattern, addr); err != nil {
		return false, err
	}
	// A bot may have been renamed since its last subscription.
	_, err := s.db.ExecContext(ctx, `UPDATE subs SET addr=? WHERE user_id=?`, addr, user)
	return true, err
}

// Unsubscribe removes one pattern and the waiting notices that no other pattern of the sender
// covers. It reports whether the pattern was there.
func (s *Store) Unsubscribe(ctx context.Context, user int64, pattern string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM subs WHERE user_id=? AND pattern=?`, user, pattern)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM queue WHERE user_id=? AND sent=0 AND NOT EXISTS(
		SELECT 1 FROM links l JOIN subs s ON `+matches+`
		WHERE s.user_id=queue.user_id AND l.chan=queue.chan AND l.msg=queue.msg)`, user)
	return true, err
}

// Patterns lists what a sender subscribed to.
func (s *Store) Patterns(ctx context.Context, user int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pattern FROM subs WHERE user_id=? ORDER BY pattern`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// queueNotices queues a link for every sender whose pattern covers it. A post is queued once per
// sender, however many tags or patterns match. Only the first verification counts (kind is still
// empty then), so a recheck does not announce old links again.
//
// shortcut: sent rows stay as the record of what was announced; prune old ones if the table grows.
func queueNotices(ctx context.Context, tx execer, linkID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO queue(user_id, link_id, chan, msg)
		SELECT s.user_id, l.id, l.chan, l.msg FROM links l JOIN subs s ON `+matches+`
		WHERE l.id=? AND l.kind=''`, linkID)
	return err
}

// Waiting returns the senders that have a verified link to be told about.
func (s *Store) Waiting(ctx context.Context) ([]Subscriber, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT s.user_id, s.addr FROM subs s
		JOIN queue q ON q.user_id=s.user_id AND q.sent=0
		JOIN links l ON l.id=q.link_id AND l.status='verified'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Subscriber
	for rows.Next() {
		var sub Subscriber
		if err := rows.Scan(&sub.User, &sub.Addr); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// Unsent returns the oldest verified links a sender has not been told about.
func (s *Store) Unsent(ctx context.Context, user int64, limit int) ([]Link, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM links WHERE status='verified'
		AND id IN (SELECT link_id FROM queue WHERE user_id=? AND sent=0) ORDER BY id LIMIT ?`, user, limit)
	if err != nil {
		return nil, err
	}
	return scan(rows)
}

// MarkSent records that a sender was told about these links.
func (s *Store) MarkSent(ctx context.Context, user int64, links []Link, now time.Time) error {
	if len(links) == 0 {
		return nil
	}
	args := []any{now.Unix(), user}
	for _, l := range links {
		args = append(args, l.ID)
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(links)), ",")
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue SET sent=? WHERE user_id=? AND link_id IN (`+marks+`)`, args...)
	return err
}
