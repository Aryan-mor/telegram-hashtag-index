package botapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunRepliesAndSkipsSilence(t *testing.T) {
	var mu sync.Mutex
	var sent, answered []map[string]any
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			polls++
			if polls == 1 {
				io.WriteString(w, `{"ok":true,"result":[
				 {"update_id":10,"message":{"from":{"id":5,"is_bot":true},"chat":{"id":99},"text":"#tm_m_603"}},
				 {"update_id":11,"message":{"from":{"id":6,"is_bot":false},"chat":{"id":98},"text":"quiet"}},
				 {"update_id":12,"edited_message":{}},
				 {"update_id":13,"message":{"chat":{"id":1},"text":"no sender"}},
				 {"update_id":14,"callback_query":{"id":"cb1","from":{"id":5},"data":"tm_m"}}]}`)
				return
			}
			if req["offset"].(float64) != 15 {
				t.Errorf("offset %v", req["offset"])
			}
			io.WriteString(w, `{"ok":true,"result":[]}`)
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
			answered = append(answered, req)
			io.WriteString(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			sent = append(sent, req)
			io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	}))
	defer srv.Close()

	c := New("123:SECRET")
	c.base = srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		for {
			mu.Lock()
			n := polls
			mu.Unlock()
			if n >= 2 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	c.Run(ctx, func(_ context.Context, from User, text string) string {
		if text == "quiet" {
			return ""
		}
		if !from.IsBot || from.ID != 5 {
			t.Errorf("sender %d bot=%v", from.ID, from.IsBot)
		}
		return "reply to " + text
	}, func(_ context.Context, from User, data string) string {
		return fmt.Sprintf("%d pressed %s", from.ID, data)
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0]["chat_id"].(float64) != 99 || sent[0]["text"] != "reply to #tm_m_603" {
		t.Fatalf("sent %v", sent)
	}
	if sent[0]["link_preview_options"].(map[string]any)["is_disabled"] != true {
		t.Error("link previews left on")
	}
	if sent[0]["reply_markup"] != nil {
		t.Error("a plain reply got buttons")
	}
	if len(answered) != 1 || answered[0]["callback_query_id"] != "cb1" || answered[0]["text"] != "5 pressed tm_m" {
		t.Fatalf("answered %v", answered)
	}
}

func TestRetryAfterAndTokenScrub(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"ok":false,"description":"slow down","parameters":{"retry_after":1}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	c := New("123:SECRET")
	c.base = srv.URL
	start := time.Now()
	if err := c.Send(context.Background(), 1, "x"); err != nil || calls != 2 || time.Since(start) < time.Second {
		t.Fatalf("retry: err=%v calls=%d", err, calls)
	}
	srv.Close()
	err := c.Send(context.Background(), 1, "x")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestSendTellsUnreachableChatsApart(t *testing.T) {
	status, desc := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, `{"ok":false,"description":"`+desc+`"}`)
	}))
	defer srv.Close()
	c := New("123:SECRET")
	c.base = srv.URL
	for _, tc := range []struct {
		status      int
		desc        string
		unreachable bool
	}{
		{403, "Forbidden: bot was blocked by the user", true},
		{400, "Bad Request: chat not found", true},
		{500, "Internal Server Error", false},
	} {
		status, desc = tc.status, tc.desc
		if err := c.Send(context.Background(), "@some_bot", "x"); errors.Is(err, ErrUnreachable) != tc.unreachable {
			t.Errorf("%s: unreachable=%v, err=%v", tc.desc, !tc.unreachable, err)
		}
	}
}

func TestSendPutsEachButtonOnItsOwnRow(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer srv.Close()
	c := New("123:SECRET")
	c.base = srv.URL
	if err := c.Send(context.Background(), 1, "x", Button{Text: "A", Data: "a"}, Button{Text: "B", Data: "b"}); err != nil {
		t.Fatal(err)
	}
	want := `"reply_markup":{"inline_keyboard":[[{"text":"A","callback_data":"a"}],[{"text":"B","callback_data":"b"}]]}`
	if !strings.Contains(string(got), want) {
		t.Fatalf("body %s", got)
	}
}
