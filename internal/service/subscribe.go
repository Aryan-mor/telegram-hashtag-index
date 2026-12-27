package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aryan-mor/telegram-hashtag-index/internal/store"
	"github.com/Aryan-mor/telegram-hashtag-index/internal/tag"
)

const (
	// maxSubs is how many patterns one sender may subscribe to.
	maxSubs = 500
	// maxButtons keeps the keyboard under a notice short enough for Telegram to accept.
	maxButtons = 20
	// notifyEvery is the pause between two rounds of notices. Links that arrive within it share
	// one message.
	notifyEvery = 5 * time.Second
	// sendGap keeps notices under Telegram's limit of about 30 messages per second.
	sendGap = 50 * time.Millisecond
)

// Sender sends one notice and its buttons to a chat: a numeric id, or "@name" for a bot.
type Sender func(ctx context.Context, addr, text string, buttons []Button) error

// Button is one inline button under a notice.
type Button struct{ Text, Data string }

// ErrUnreachable is what a Sender returns for a chat that takes no message from the bot.
var ErrUnreachable = errors.New("subscriber unreachable")

// addr is where notices for a sender go. Telegram addresses a bot by its username.
func (f From) addr() string {
	if f.IsBot && f.Username != "" {
		return "@" + f.Username
	}
	return strconv.FormatInt(f.ID, 10)
}

// subscription handles /subscribe and /unsubscribe.
func (s *Service) subscription(ctx context.Context, from From, cmd, args string) string {
	f := strings.Fields(args)
	if cmd == "/subscribe" {
		if len(f) == 0 {
			return s.listSubscriptions(ctx, from, 0)
		}
		// "next: /subscribe 400" continues a long list.
		if n, err := strconv.Atoi(f[0]); err == nil && n > 0 && len(f) == 1 {
			return s.listSubscriptions(ctx, from, n)
		}
	}
	if len(f) != 1 || !strings.HasPrefix(f[0], "#") {
		return "usage: " + cmd + " #tag"
	}
	p, err := tag.ParsePattern(f[0])
	if err != nil {
		return "error: " + err.Error()
	}
	if !s.mayRead(from) {
		return rateLimited
	}
	if cmd == "/unsubscribe" {
		ok, err := s.st.Unsubscribe(ctx, from.ID, p.Text)
		if err != nil {
			return "error: try again later"
		}
		if !ok {
			return "not found"
		}
		return "unsubscribed from #" + p.Text
	}
	ok, err := s.st.Subscribe(ctx, from.ID, p.Text, from.addr(), maxSubs)
	if err != nil {
		return "error: try again later"
	}
	if !ok {
		return fmt.Sprintf("you may hold at most %d subscriptions", maxSubs)
	}
	return "subscribed to #" + p.Text + ". New links come to your private chat with me"
}

// listSubscriptions shows the sender's patterns after the first skip, as many as fit in a reply.
func (s *Service) listSubscriptions(ctx context.Context, from From, skip int) string {
	if !s.mayRead(from) {
		return rateLimited
	}
	patterns, err := s.st.Patterns(ctx, from.ID)
	if err != nil {
		return "error: try again later"
	}
	if skip >= len(patterns) {
		return "none"
	}
	var b strings.Builder
	b.WriteString("subscriptions:")
	for i, p := range patterns[skip:] {
		if b.Len()+len(p)+2 > maxReply {
			fmt.Fprintf(&b, "\nnext: /subscribe %d", skip+i)
			break
		}
		b.WriteString("\n#" + p)
	}
	return b.String()
}

// Press handles a button under a notice and returns the note to show. The button's data is the
// pattern alone, because Telegram allows 64 bytes and a pattern may use all of them.
func (s *Service) Press(ctx context.Context, from From, data string) string {
	role, err := s.role(ctx, from.ID)
	if err != nil {
		return "error: try again later"
	}
	if role&store.RoleRead == 0 {
		return ""
	}
	return s.subscription(ctx, from, "/unsubscribe", "#"+data)
}

// unsubscribeButtons offers one button for each pattern that brought a link in a notice.
func unsubscribeButtons(patterns []string, links []store.Link) []Button {
	var out []Button
	for _, p := range patterns {
		if len(out) == maxButtons {
			break
		}
		glob := p
		if !strings.Contains(p, "*") {
			glob += "*"
		}
		// Tags and patterns hold only a-z, 0-9, _ and *, so path.Match reads them as the database does.
		if slices.ContainsFunc(links, func(l store.Link) bool { ok, _ := path.Match(glob, l.Tag); return ok }) {
			out = append(out, Button{Text: "Unsubscribe #" + p, Data: p})
		}
	}
	return out
}

// RunNotifier announces new links until ctx ends.
func (s *Service) RunNotifier(ctx context.Context, send Sender, log *slog.Logger) {
	for ctx.Err() == nil {
		if err := s.Notify(ctx, send); err != nil && ctx.Err() == nil {
			log.Warn("notify failed", "err", err)
		}
		sleep(ctx, notifyEvery)
	}
}

// Notify sends one message to every subscriber with new links. A failure for one subscriber
// does not hold back the others.
func (s *Service) Notify(ctx context.Context, send Sender) error {
	subs, err := s.st.Waiting(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, sub := range subs {
		if err := s.notifyOne(ctx, sub, send); err != nil {
			errs = append(errs, fmt.Errorf("subscriber %d: %w", sub.User, err))
		}
		sleep(ctx, sendGap)
	}
	return errors.Join(errs...)
}

// notifyOne sends one subscriber's next batch. What fails for a passing reason stays queued.
// A batch nobody can receive is dropped, and the subscription stays.
func (s *Service) notifyOne(ctx context.Context, sub store.Subscriber, send Sender) error {
	role, err := s.role(ctx, sub.User)
	if err != nil {
		return err
	}
	links, err := s.st.Unsent(ctx, sub.User, s.cfg.PageSize)
	if err != nil || len(links) == 0 {
		return err
	}
	if role&store.RoleRead == 0 {
		return s.st.MarkSent(ctx, sub.User, links, s.cfg.Now())
	}
	patterns, err := s.st.Patterns(ctx, sub.User)
	if err != nil {
		return err
	}
	text, fit := notice(links)
	err = send(ctx, sub.Addr, text, unsubscribeButtons(patterns, links[:fit]))
	if err != nil && !errors.Is(err, ErrUnreachable) {
		return err
	}
	return errors.Join(err, s.st.MarkSent(ctx, sub.User, links[:fit], s.cfg.Now()))
}

// notice writes the message for new links and reports how many of them fit in it.
func notice(links []store.Link) (string, int) {
	var b strings.Builder
	b.WriteString("new links:")
	for i, l := range links {
		line := resultLine(l)
		if b.Len()+len(line)+1 > maxReply {
			return b.String(), i
		}
		b.WriteString("\n" + line)
	}
	return b.String(), len(links)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
