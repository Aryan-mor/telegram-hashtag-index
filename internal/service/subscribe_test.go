package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Aryan-mor/telegram-hashtag-index/internal/store"
)

// outbox records notices. A chat listed in fail gets that error instead.
type outbox struct {
	sent    map[string][]string
	buttons map[string][]Button
	fail    map[string]error
}

// notify runs one round and returns what it sent.
func (r *rig) notify(fail map[string]error) (outbox, error) {
	out := outbox{sent: map[string][]string{}, buttons: map[string][]Button{}, fail: fail}
	err := r.svc.Notify(context.Background(), func(_ context.Context, addr, text string, buttons []Button) error {
		if err := out.fail[addr]; err != nil {
			return err
		}
		out.sent[addr] = append(out.sent[addr], text)
		out.buttons[addr] = buttons
		return nil
	})
	return out, err
}

func TestSubscribersHearAboutEachNewPostOnce(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MaxPerTag = 10; c.PageSize = 30 })
	r.say(reader, false, "/subscribe #TM_M")
	r.say(reader, false, "/subscribe #tm_m_6*")
	r.say(admin, false, "/subscribe #tm_tv_5_*_fa")
	r.say(writer, true, "/add #tm_m #tm_m_603 https://t.me/chan1/1\n#tm_tv_5_1_fa https://t.me/chan1/2\n#tm_tv_5_1_en https://t.me/chan1/3")

	if out, err := r.notify(nil); err != nil || len(out.sent) != 0 {
		t.Fatalf("told about unverified links: %v %v", out.sent, err)
	}
	r.verify("video")
	out, err := r.notify(nil)
	if err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]string{
		"3": "new links:\nhttps://t.me/chan1/1 video #tm_m",
		"1": "new links:\nhttps://t.me/chan1/2 video #tm_tv_5_1_fa",
	} {
		if got := out.sent[addr]; len(got) != 1 || got[0] != want {
			t.Errorf("%s got %q, want %q", addr, got, want)
		}
	}

	r.say(admin, false, "/recheck video")
	r.verify("video")
	if out, _ := r.notify(nil); len(out.sent) != 0 {
		t.Errorf("a recheck announced old links: %v", out.sent)
	}
}

func TestSubscribeListUnsubscribeAndLimit(t *testing.T) {
	r := newRig(t, func(c *Config) { c.QueriesPerMin = 0 })
	if got := r.say(writer, true, "/subscribe #tm_m"); !strings.Contains(got, "not allowed") {
		t.Errorf("writer subscribed: %q", got)
	}
	if got := r.say(reader, false, "/subscribe #a*"); !strings.HasPrefix(got, "error:") {
		t.Errorf("short wildcard: %q", got)
	}
	for i := 0; i < maxSubs; i++ {
		r.say(reader, false, fmt.Sprintf("/subscribe #tag_%03d", i))
	}
	if got := r.say(reader, false, "/subscribe #one_more"); !strings.Contains(got, "at most") {
		t.Errorf("over the limit: %q", got)
	}
	if got := r.say(reader, false, "/subscribe #tag_000"); !strings.HasPrefix(got, "subscribed") {
		t.Errorf("repeat at the limit: %q", got)
	}
	if got := r.say(reader, false, "/unsubscribe #tag_000"); got != "unsubscribed from #tag_000" {
		t.Errorf("unsubscribe: %q", got)
	}
	// A long list comes in replies Telegram accepts, and the next lines lead through all of it.
	var listed []string
	for cmd := "/subscribe"; cmd != ""; {
		got := r.say(reader, false, cmd)
		if len(got) > 4096 {
			t.Fatalf("reply of %d characters", len(got))
		}
		cmd = ""
		for _, ln := range strings.Split(got, "\n") {
			if next, ok := strings.CutPrefix(ln, "next: "); ok {
				cmd = next
			} else if strings.HasPrefix(ln, "#") {
				listed = append(listed, ln)
			}
		}
	}
	if len(listed) != maxSubs-1 || listed[0] != "#tag_001" || listed[len(listed)-1] != fmt.Sprintf("#tag_%03d", maxSubs-1) {
		t.Errorf("listed %d: %v", len(listed), listed)
	}
}

func TestUnsubscribeAndBanStopWaitingNotices(t *testing.T) {
	r := newRig(t, nil)
	r.say(reader, false, "/subscribe #tm_m")
	r.say(admin, false, "/subscribe #tm_m")
	r.st.SetRole(context.Background(), 9, store.RoleRead)
	r.say(9, false, "/subscribe #tm_m")
	r.say(writer, true, "/add #tm_m https://t.me/chan1/1")
	r.verify("video")
	r.say(admin, false, "/unsubscribe #tm_m")
	r.say(admin, false, "/deny 9")
	out, err := r.notify(nil)
	if err != nil || len(out.sent) != 1 || len(out.sent["3"]) != 1 {
		t.Fatalf("sent %v, err %v", out.sent, err)
	}
}

func TestFailedSends(t *testing.T) {
	r := newRig(t, nil)
	r.say(reader, false, "/subscribe #tm_m")
	bot := From{ID: admin, IsBot: true, Username: "some_bot"}
	r.svc.Handle(context.Background(), bot, "/subscribe #tm_m")
	r.say(writer, true, "/add #tm_m https://t.me/chan1/1")
	r.verify("video")

	// A passing failure keeps the notice and does not hold back the other subscriber.
	out, err := r.notify(map[string]error{"3": errors.New("network down")})
	if err == nil || len(out.sent["@some_bot"]) != 1 {
		t.Fatalf("first round: %v %v", out.sent, err)
	}
	if out, err = r.notify(nil); err != nil || len(out.sent) != 1 || len(out.sent["3"]) != 1 {
		t.Fatalf("retry: %v %v", out.sent, err)
	}

	// A closed chat loses that batch but keeps the subscription.
	r.say(writer, true, "/add #tm_m https://t.me/chan1/2")
	r.verify("video")
	if _, err = r.notify(map[string]error{"3": ErrUnreachable}); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("unreachable: %v", err)
	}
	if out, _ = r.notify(nil); len(out.sent) != 0 {
		t.Fatalf("dropped batch came back: %v", out.sent)
	}
	if got := r.say(reader, false, "/subscribe"); got != "subscriptions:\n#tm_m" {
		t.Fatalf("subscription lost: %q", got)
	}
}

func TestNoticeButtonsUnsubscribe(t *testing.T) {
	r := newRig(t, nil)
	for _, p := range []string{"#tm_m", "#tm_m_6*", "#tm_tv"} {
		r.say(reader, false, "/subscribe "+p)
	}
	r.say(writer, true, "/add #tm_m_603 https://t.me/chan1/1")
	r.verify("video")
	out, err := r.notify(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Only the patterns that brought this link get a button.
	want := []Button{{Text: "Unsubscribe #tm_m", Data: "tm_m"}, {Text: "Unsubscribe #tm_m_6*", Data: "tm_m_6*"}}
	if got := out.buttons["3"]; !slices.Equal(got, want) {
		t.Fatalf("buttons %v", got)
	}
	press := func(id int64, data string) string {
		return r.svc.Press(context.Background(), From{ID: id}, data)
	}
	if got := press(writer, "tm_m"); got != "" {
		t.Fatalf("a sender who may not search pressed: %q", got)
	}
	if got := press(admin, "tm_m"); got != "not found" {
		t.Fatalf("someone else's subscription: %q", got)
	}
	if got := press(reader, "tm_m_6*"); got != "unsubscribed from #tm_m_6*" {
		t.Fatal(got)
	}
	if got := r.say(reader, false, "/subscribe"); got != "subscriptions:\n#tm_m\n#tm_tv" {
		t.Fatal(got)
	}
}

func TestNoticeHasNoMoreThanMaxButtons(t *testing.T) {
	r := newRig(t, nil)
	name := strings.Repeat("a", maxButtons+5)
	for i := 1; i <= len(name); i++ {
		r.say(reader, false, "/subscribe #"+name[:i])
	}
	r.say(writer, true, "/add #"+name+" https://t.me/chan1/1")
	r.verify("video")
	if out, err := r.notify(nil); err != nil || len(out.buttons["3"]) != maxButtons {
		t.Fatalf("%d buttons, err %v", len(out.buttons["3"]), err)
	}
}
