// Package service turns one incoming message into one reply, and announces new links to
// subscribers. It knows nothing about the Bot API, so it can be tested without a network.
package service

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aryan-mor/telegram-hashtag-index/internal/link"
	"github.com/Aryan-mor/telegram-hashtag-index/internal/store"
	"github.com/Aryan-mor/telegram-hashtag-index/internal/tag"
)

// Config holds the limits.
type Config struct {
	// Admins may do everything. They are set by the operator, not by a command.
	Admins map[int64]bool
	// Open lets any sender who is not banned add and search. When false only members
	// (set with /allow) and admins get answers.
	Open bool
	// MaxPerTag is the most links one tag can hold.
	MaxPerTag int
	// MaxPerSender is the most links under one tag that one sender may own, so that nobody fills
	// a tag alone. Admins have no such limit. Zero means no limit.
	MaxPerSender int
	// MaxPending is how many links may wait for a check at once. Zero means no limit.
	MaxPending int
	// ItemsPerMin is how many links one sender may submit per minute.
	ItemsPerMin int
	// QueriesPerMin is how many searches one sender may run per minute.
	QueriesPerMin int
	// PageSize is how many links one reply holds.
	PageSize int
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// From is the sender of a message.
type From struct {
	ID    int64
	IsBot bool
	// Username is the sender's public name without "@". It may be empty.
	Username string
}

// Service answers messages.
type Service struct {
	cfg Config
	st  *store.Store
	lim *limiter

	mu    sync.Mutex
	convs map[int64]*conv
}

// New builds a Service.
func New(cfg Config, st *store.Store) *Service {
	if cfg.MaxPerTag <= 0 {
		cfg.MaxPerTag = 100
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = 30
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, st: st, lim: newLimiter(), convs: map[int64]*conv{}}
}

// maxReply keeps a reply under Telegram's 4096 character limit.
const maxReply = 3800

// Handle answers one message. An empty reply means stay silent. Plain text is answered only
// to a sender who is in the guided /create flow. Every other reply needs a command or a
// hashtag, which keeps two bots from starting a conversation with each other.
func (s *Service) Handle(ctx context.Context, from From, text string) string {
	role, err := s.role(ctx, from.ID)
	if err != nil {
		return "error: try again later"
	}
	if role == 0 {
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if reply, ok := s.continueConv(ctx, from, text); ok {
		return reply
	}
	// A bare hashtag is a search.
	if strings.HasPrefix(text, "#") {
		text = "/q " + text
	}
	if !strings.HasPrefix(text, "/") {
		return ""
	}
	cmd, rest := text, ""
	if i := strings.IndexAny(text, " \t\n"); i >= 0 {
		cmd, rest = text[:i], text[i+1:]
	}
	if i := strings.IndexByte(cmd, '@'); i >= 0 {
		cmd = cmd[:i]
	}
	cmd = strings.ToLower(cmd)
	if i := strings.IndexByte(rest, '\n'); i >= 0 && cmd != "/add" && cmd != "/create" {
		rest = rest[:i]
	}
	admin := s.cfg.Admins[from.ID]

	switch cmd {
	case "/start", "/help":
		return helpText
	case "/create", "/add":
		if role&store.RoleWrite == 0 {
			return "not allowed to add links"
		}
		if strings.TrimSpace(rest) == "" {
			return s.startConv(from)
		}
		return s.add(ctx, from, rest)
	case "/cancel":
		return "nothing to cancel"
	case "/q":
		if role&store.RoleRead == 0 {
			return "not allowed to search"
		}
		return s.query(ctx, from, rest)
	case "/subscribe", "/unsubscribe":
		if role&store.RoleRead == 0 {
			return "not allowed to search"
		}
		return s.subscription(ctx, from, cmd, rest)
	case "/del", "/allow", "/deny", "/purge", "/stats", "/recheck":
		if !admin {
			return ""
		}
		return s.admin(ctx, cmd, rest)
	}
	return ""
}

func (s *Service) role(ctx context.Context, id int64) (int, error) {
	if s.cfg.Admins[id] {
		return store.RoleWrite | store.RoleRead, nil
	}
	r, err := s.st.Role(ctx, id)
	if err != nil || r&store.RoleBanned != 0 {
		return 0, err
	}
	if r == 0 && s.cfg.Open {
		return store.RoleWrite | store.RoleRead, nil
	}
	return r, nil
}

const helpText = `commands:
#tag  or  /q #tag [kind:video,audio] [all] [cursor]
/create   (I ask for the hashtags, then the link)
/create #tag1 #tag2 https://t.me/channel/123   (one message, several lines allowed)
/subscribe #tag   (I message you when a new link under it is verified; alone it lists yours)
/unsubscribe #tag
every hashtag must be visible on the linked post, or the link is rejected
tags use a-z 0-9 _ ; a tag also matches longer tags that start with it ; * is a wildcard after at least 6 characters
kinds: video audio voice document photo animation sticker text other`

func (s *Service) add(ctx context.Context, from From, body string) string {
	var lines []string
	for _, ln := range strings.Split(body, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) == 0 {
		return "usage: /create #tag https://t.me/channel/123"
	}
	return s.addLines(ctx, from, lines)
}

// addLines stores "#tag link" lines for a sender and reports what happened.
func (s *Service) addLines(ctx context.Context, from From, lines []string) string {
	now := s.cfg.Now()
	granted := s.lim.take("w:"+strconv.FormatInt(from.ID, 10), len(lines), s.cfg.ItemsPerMin, now)
	limits := store.Limits{PerTag: s.cfg.MaxPerTag, PerSender: s.cfg.MaxPerSender, Pending: s.cfg.MaxPending}
	if s.cfg.Admins[from.ID] {
		limits.PerSender = 0
	}

	var added, dup, bad, full int
	var notes []string
	note := func(i int, msg string) {
		if len(notes) < 5 {
			notes = append(notes, fmt.Sprintf("line %d: %s", i+1, msg))
		}
	}
	for i, ln := range lines[:granted] {
		tags, ref, err := parseItem(ln)
		if err != nil {
			bad++
			note(i, err.Error())
			continue
		}
		for _, t := range tags {
			res, err := s.st.Add(ctx, t, ref, from.ID, limits, now)
			if err != nil {
				bad++
				note(i, "storage error")
				continue
			}
			switch res {
			case store.Added:
				added++
			case store.Duplicate:
				dup++
			case store.Full:
				full++
				note(i, "#"+t+" is full")
			case store.Taken:
				full++
				note(i, "you hold as many links under #"+t+" as one sender may")
			case store.Busy:
				full++
				note(i, "too many links wait for a check, try later")
			}
		}
	}
	out := fmt.Sprintf("added %d, duplicate %d, rejected %d, full %d", added, dup, bad, full)
	if limited := len(lines) - granted; limited > 0 {
		out += fmt.Sprintf(", over the rate limit %d", limited)
	}
	if len(notes) > 0 {
		out += "\n" + strings.Join(notes, "\n")
	}
	return out
}

// maxTagsPerLink is the most hashtags one line may give a link.
const maxTagsPerLink = 10

// parseItem reads "#tag [#tag ...] link": one or more hashtags and one link, in any order.
// Repeated hashtags count once.
func parseItem(line string) ([]string, link.Ref, error) {
	var tags []string
	var raw string
	for _, f := range strings.Fields(line) {
		if !strings.HasPrefix(f, "#") {
			if raw != "" {
				return nil, link.Ref{}, fmt.Errorf("expected: #tag [#tag ...] link")
			}
			raw = f
			continue
		}
		t, err := tag.Normalize(f)
		if err != nil {
			return nil, link.Ref{}, err
		}
		if !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	if len(tags) == 0 || raw == "" {
		return nil, link.Ref{}, fmt.Errorf("expected: #tag [#tag ...] link")
	}
	if len(tags) > maxTagsPerLink {
		return nil, link.Ref{}, fmt.Errorf("at most %d hashtags per link", maxTagsPerLink)
	}
	ref, err := link.Parse(raw)
	if err != nil {
		return nil, link.Ref{}, err
	}
	return tags, ref, nil
}

func (s *Service) query(ctx context.Context, from From, args string) string {
	var q store.Query
	var havePattern bool
	var kindsText string
	for _, tok := range strings.Fields(args) {
		low := strings.ToLower(tok)
		switch {
		case strings.HasPrefix(tok, "#"):
			p, err := tag.ParsePattern(tok)
			if err != nil {
				return "error: " + err.Error()
			}
			q.Pattern, havePattern = p, true
		case strings.HasPrefix(low, "kind:"):
			kindsText = low[len("kind:"):]
			for _, k := range strings.Split(kindsText, ",") {
				if !store.ValidKind(k) {
					return "error: unknown kind " + k
				}
				q.Kinds = append(q.Kinds, k)
			}
		case low == "all":
			q.Pending = true
		default:
			n, err := strconv.ParseInt(tok, 10, 64)
			if err != nil || n <= 0 {
				return "error: unknown option " + tok
			}
			q.Before = n
		}
	}
	if !havePattern {
		return "usage: /q #tag [kind:video,audio] [all] [cursor]"
	}
	if !s.mayRead(from) {
		return rateLimited
	}
	q.Limit = s.cfg.PageSize
	links, more, err := s.st.Find(ctx, q)
	if err != nil {
		return "error: try again later"
	}
	if len(links) == 0 {
		return "none"
	}
	var b strings.Builder
	last := links[0].ID
	for i, l := range links {
		line := resultLine(l)
		if b.Len()+len(line)+1 > maxReply {
			more = true
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
		last = links[i].ID
	}
	if more {
		next := "next: /q #" + q.Pattern.Text
		if kindsText != "" {
			next += " kind:" + kindsText
		}
		if q.Pending {
			next += " all"
		}
		b.WriteString(next + " " + strconv.FormatInt(last, 10))
	}
	return strings.TrimRight(b.String(), "\n")
}

const rateLimited = "over the rate limit, try again in a minute"

// mayRead takes one token from the sender's budget for searches and subscriptions.
func (s *Service) mayRead(from From) bool {
	return s.lim.take("r:"+strconv.FormatInt(from.ID, 10), 1, s.cfg.QueriesPerMin, s.cfg.Now()) == 1
}

// resultLine is how one link reads in a search reply and in a notice.
func resultLine(l store.Link) string {
	line := l.Ref().String() + " " + kindOrDash(l.Kind) + " #" + l.Tag
	if l.Status == store.StatusPending {
		line += " unverified"
	}
	return line
}

func kindOrDash(k string) string {
	if k == "" {
		return "-"
	}
	return k
}

func (s *Service) admin(ctx context.Context, cmd, args string) string {
	f := strings.Fields(args)
	switch cmd {
	case "/stats":
		c, err := s.st.Counts(ctx)
		if err != nil {
			return "error: try again later"
		}
		return fmt.Sprintf("verified %d, pending %d, dead %d", c[store.StatusVerified], c[store.StatusPending], c[store.StatusDead])
	case "/recheck":
		if len(f) != 1 || !store.ValidKind(strings.ToLower(f[0])) {
			return "usage: /recheck <kind>"
		}
		n, err := s.st.Recheck(ctx, strings.ToLower(f[0]))
		if err != nil {
			return "error: try again later"
		}
		return fmt.Sprintf("%d links queued for a new check", n)
	case "/del":
		if len(f) != 2 {
			return "usage: /del #tag link"
		}
		tags, ref, err := parseItem(f[0] + " " + f[1])
		if err != nil {
			return "error: " + err.Error()
		}
		ok, err := s.st.Delete(ctx, tags[0], ref)
		if err != nil {
			return "error: try again later"
		}
		if !ok {
			return "not found"
		}
		return "deleted"
	case "/allow":
		if len(f) != 2 {
			return "usage: /allow <id> write|read|both"
		}
		id, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return "error: bad id"
		}
		role := map[string]int{"write": store.RoleWrite, "read": store.RoleRead, "both": store.RoleWrite | store.RoleRead}[strings.ToLower(f[1])]
		if role == 0 {
			return "usage: /allow <id> write|read|both"
		}
		if err := s.st.SetRole(ctx, id, role); err != nil {
			return "error: try again later"
		}
		return "allowed"
	case "/deny", "/purge":
		if len(f) != 1 {
			return "usage: " + cmd + " <id>"
		}
		id, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return "error: bad id"
		}
		if err := s.st.SetRole(ctx, id, store.RoleBanned); err != nil {
			return "error: try again later"
		}
		if cmd == "/deny" {
			return "banned"
		}
		n, err := s.st.DeleteBy(ctx, id)
		if err != nil {
			return "error: try again later"
		}
		return fmt.Sprintf("banned, %d links deleted", n)
	}
	return ""
}
