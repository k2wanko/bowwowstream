package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeYouTube serves pages of a chat: page n is returned for pageToken "pn" (the first for none), and pages beyond
// the last come back empty until more are added.
type fakeYouTube struct {
	mu     sync.Mutex
	pages  [][]map[string]any
	polls  int
	tokens []string
	ended  bool
	status int
	reason string
}

func (f *fakeYouTube) add(items ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = append(f.pages, items)
}

func item(id, typ string, at time.Time, text string) map[string]any {
	return map[string]any{
		"id": id,
		"snippet": map[string]any{
			"type": typ, "publishedAt": at.UTC().Format(time.RFC3339Nano), "hasDisplayContent": true,
			"displayMessage": text, "textMessageDetails": map[string]any{"messageText": text},
			"superChatDetails": map[string]any{"amountDisplayString": "¥500", "userComment": text},
		},
		"authorDetails": map[string]any{"channelId": "UC" + id, "displayName": "viewer " + id, "isChatSponsor": id == "m"},
	}
}

func (f *fakeYouTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-Goog-Api-Key") != "k" || r.URL.Query().Get("key") != "" {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","errors":[{"reason":"badRequest"}]}}`)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		fmt.Fprintf(w, `{"error":{"code":%d,"message":"no","errors":[{"reason":%q}]}}`, f.status, f.reason)
		return
	}
	switch r.URL.Path {
	case "/videos":
		fmt.Fprint(w, `{"items":[{"id":"abcdefghijk","snippet":{"title":"test live"},"liveStreamingDetails":{"actualStartTime":"2026-12-14T00:00:00Z","activeLiveChatId":"CHAT1"}}]}`)
	case "/liveChat/messages":
		f.polls++
		tok := r.URL.Query().Get("pageToken")
		f.tokens = append(f.tokens, tok)
		n := 0
		if tok != "" {
			fmt.Sscanf(tok, "p%d", &n)
		}
		var items []map[string]any
		next := n
		if n < len(f.pages) {
			items = f.pages[n]
			next = n + 1
		}
		resp := map[string]any{"items": items, "nextPageToken": fmt.Sprintf("p%d", next), "pollingIntervalMillis": 50}
		if f.ended {
			resp["offlineAt"] = "2026-12-14T01:00:00Z"
		}
		json.NewEncoder(w).Encode(resp)
	default:
		w.WriteHeader(404)
	}
}

func newFake(t *testing.T) (*fakeYouTube, *YouTube) {
	f := &fakeYouTube{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &YouTube{APIKey: "k", ChatID: "CHAT1", Base: srv.URL}
}

func TestFetchSinceAndWait(t *testing.T) {
	f, yt := newFake(t)
	dir := t.TempDir()
	t0 := time.Now().Add(-time.Minute)
	f.add(item("a", "textMessageEvent", t0, "old"), item("b", "textMessageEvent", t0.Add(10*time.Second), "hello\x1b[31m"))

	got, err := Fetch(context.Background(), dir, yt, Options{Since: t0})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "b" || got[0].Author.Name != "viewer b" {
		t.Fatalf("got %+v", got)
	}

	// Nothing after b: Fetch waits, and returns the comment that comes while it waits.
	since := got[0].Time
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.add(item("c", "superChatEvent", time.Now(), "thanks"), item("m", "newSponsorEvent", time.Now(), "welcome"))
	}()
	start := time.Now()
	got, err = Fetch(context.Background(), dir, yt, Options{Since: since, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != "superchat" || got[0].Amount != "¥500" || got[1].Kind != "member" || !got[1].Author.Member {
		t.Fatalf("got %+v", got)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("returned before the comment came")
	}
	// The cursor carried on from page to page: only the first poll had none, and none went back.
	if f.tokens[0] != "" {
		t.Fatalf("first poll had a cursor: %v", f.tokens)
	}
	for i := 1; i < len(f.tokens); i++ {
		if f.tokens[i] == "" || f.tokens[i] < f.tokens[i-1] && f.tokens[i-1] != "" {
			t.Fatalf("the cursor went back: %v", f.tokens)
		}
	}

	// An earlier --since is answered from the store, without polling again at once.
	polls := f.polls
	got, err = Fetch(context.Background(), dir, &YouTube{APIKey: "k", ChatID: "CHAT1", Base: yt.Base}, Options{Since: t0, MinWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || f.polls != polls {
		t.Fatalf("got %d messages after %d more polls", len(got), f.polls-polls)
	}
}

func TestFetchTimeoutAndOnce(t *testing.T) {
	_, yt := newFake(t)
	dir := t.TempDir()
	got, err := Fetch(context.Background(), dir, yt, Options{Since: time.Now(), Timeout: 300 * time.Millisecond})
	if err != nil || len(got) != 0 {
		t.Fatalf("timeout: %v %v", got, err)
	}
	got, err = Fetch(context.Background(), dir, yt, Options{Since: time.Now(), Once: true})
	if err != nil || len(got) != 0 {
		t.Fatalf("once: %v %v", got, err)
	}
}

func TestFetchEnded(t *testing.T) {
	f, yt := newFake(t)
	f.ended = true
	_, err := Fetch(context.Background(), t.TempDir(), yt, Options{Since: time.Now(), Timeout: 5 * time.Second})
	if !errors.Is(err, ErrEnded) {
		t.Fatalf("got %v", err)
	}
}

func TestFetchPermanentErrors(t *testing.T) {
	f, yt := newFake(t)
	f.status, f.reason = 403, "quotaExceeded"
	_, err := Fetch(context.Background(), t.TempDir(), yt, Options{Since: time.Now(), Timeout: 5 * time.Second})
	var p Permanent
	if !errors.As(err, &p) || err.Error() != "the API key's daily quota is used up; it starts again at midnight Pacific time" {
		t.Fatalf("got %v", err)
	}
	yt.APIKey = "wrong"
	f.status = 0
	_, err = Fetch(context.Background(), t.TempDir(), yt, Options{Since: time.Now(), Timeout: 5 * time.Second})
	if err == nil || err.Error() != "YouTube did not accept the API key" {
		t.Fatalf("got %v", err)
	}
}

func TestFetchRetriesPassingErrors(t *testing.T) {
	f, yt := newFake(t)
	f.status, f.reason = 503, "backendError"
	f.add(item("a", "textMessageEvent", time.Now(), "hi"))
	go func() {
		time.Sleep(500 * time.Millisecond)
		f.mu.Lock()
		f.status = 0
		f.mu.Unlock()
	}()
	var notes int
	got, err := Fetch(context.Background(), t.TempDir(), yt, Options{Since: time.Now().Add(-time.Minute), Timeout: 10 * time.Second,
		Notify: func(string, ...any) { notes++ }})
	if err != nil || len(got) != 1 || notes == 0 {
		t.Fatalf("got %v %v after %d notes", got, err, notes)
	}
}

func TestLiveChat(t *testing.T) {
	_, yt := newFake(t)
	v, err := yt.LiveChat(context.Background(), "abcdefghijk")
	if err != nil || v.ChatID != "CHAT1" || v.Title != "test live" {
		t.Fatalf("got %+v %v", v, err)
	}
}

func TestParseSince(t *testing.T) {
	jst := time.FixedZone("JST", 9*3600)
	now := time.Date(2026, 12, 14, 18, 30, 0, 0, jst)
	for in, want := range map[string]time.Time{
		"now":                       now,
		"2026-12-14T09:58:01.5Z":    time.Date(2026, 12, 14, 9, 58, 1, 5e8, time.UTC),
		"2026-12-14T18:58:01+09:00": time.Date(2026, 12, 14, 18, 58, 1, 0, jst),
		"2026-12-14 18:58:01":       time.Date(2026, 12, 14, 18, 58, 1, 0, jst),
		"18:20":                     time.Date(2026, 12, 14, 18, 20, 0, 0, jst),
		"18:20:05.25":               time.Date(2026, 12, 14, 18, 20, 5, 25e7, jst),
		"5m":                        now.Add(-5 * time.Minute),
		"-1h30m":                    now.Add(-90 * time.Minute),
		"1765706281":                time.Unix(1765706281, 0),
		"1765706281123":             time.UnixMilli(1765706281123),
	} {
		got, err := ParseSince(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("%q: got %v %v, want %v", in, got, err, want)
		}
	}
	if _, err := ParseSince("yesterday", now); err == nil {
		t.Error("yesterday was read")
	}
}

func TestVideoIDAndChannelRef(t *testing.T) {
	for _, in := range []string{"abcdefghijk", "https://www.youtube.com/watch?v=abcdefghijk&t=3", "https://youtu.be/abcdefghijk?si=x",
		"https://www.youtube.com/live/abcdefghijk?feature=share", "youtube.com/shorts/abcdefghijk"} {
		if id, err := VideoID(in); err != nil || id != "abcdefghijk" {
			t.Errorf("%q: %q %v", in, id, err)
		}
	}
	if _, err := VideoID("https://example.com/"); err == nil {
		t.Error("no ID was found")
	}
	for in, want := range map[string]string{"@wanko": "@wanko", "https://www.youtube.com/@wanko/live": "@wanko",
		"UCabcdefghijklmnopqrstuv": "UCabcdefghijklmnopqrstuv", "https://www.youtube.com/channel/UCabcdefghijklmnopqrstuv": "UCabcdefghijklmnopqrstuv"} {
		if got, err := ChannelRef(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
}
