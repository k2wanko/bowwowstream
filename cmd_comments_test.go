package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureStdout runs f and returns what it printed.
func captureStdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	ferr := f()
	w.Close()
	os.Stdout = old
	return <-done, ferr
}

func TestCommentsYouTube(t *testing.T) {
	var mu sync.Mutex
	at := time.Now().Add(-30 * time.Second).UTC()
	items := []map[string]any{
		{"id": "1", "snippet": map[string]any{"type": "textMessageEvent", "publishedAt": at.Format(time.RFC3339Nano),
			"textMessageDetails": map[string]any{"messageText": "hi\x1b[2Jthere\nnext"}},
			"authorDetails": map[string]any{"displayName": "Ann", "isChatModerator": true}},
		{"id": "2", "snippet": map[string]any{"type": "superChatEvent", "publishedAt": at.Add(time.Second).Format(time.RFC3339Nano),
			"superChatDetails": map[string]any{"amountDisplayString": "¥1,000", "userComment": "good luck"}},
			"authorDetails": map[string]any{"displayName": "Bo"}},
	}
	videos := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/videos":
			videos++
			fmt.Fprint(w, `{"items":[{"id":"abcdefghijk","snippet":{"title":"t"},"liveStreamingDetails":{"activeLiveChatId":"C1"}}]}`)
		case "/liveChat/messages":
			var out []map[string]any
			if r.URL.Query().Get("pageToken") == "" {
				out = items
			}
			json.NewEncoder(w).Encode(map[string]any{"items": out, "nextPageToken": "n", "pollingIntervalMillis": 100})
		}
	}))
	defer srv.Close()
	youtubeBase = srv.URL
	defer func() { youtubeBase = "" }()
	t.Setenv("BOWWOW_HOME", t.TempDir())
	t.Setenv("YOUTUBE_API_KEY", "k")

	out, err := captureStdout(t, func() error {
		return runComments(context.Background(), []string{"youtube", "--video", "https://youtu.be/abcdefghijk", "--since", "1m"})
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " Ann [moderator]: hi [2Jthere next") ||
		!strings.HasSuffix(lines[1], " Bo [superchat ¥1,000]: good luck") {
		t.Fatalf("printed:\n%s", out)
	}
	// The time printed is one that --since reads back.
	stamp := strings.Fields(lines[1])[0]
	if got, err := time.Parse(time.RFC3339Nano, stamp); err != nil || !got.Equal(at.Add(time.Second)) {
		t.Fatalf("time %q: %v %v", stamp, got, err)
	}

	// The platform and the stream are kept, and without --since it reads on after what it printed.
	out, err = captureStdout(t, func() error {
		return runComments(context.Background(), []string{"--once"})
	})
	if err != nil || out != "" {
		t.Fatalf("printed %q, %v", out, err)
	}
	out, err = captureStdout(t, func() error {
		return runComments(context.Background(), []string{"--since", lines[0][:strings.Index(lines[0], " ")], "--json", "--once"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal([]byte(out), &m) != nil || m["kind"] != "superchat" || m["amount"] != "¥1,000" {
		t.Fatalf("printed %q", out)
	}
	if videos != 1 {
		t.Fatalf("looked the video up %d times", videos)
	}

	if err := runComments(context.Background(), []string{"twitch"}); err == nil || !strings.Contains(err.Error(), "planned") {
		t.Fatalf("twitch: %v", err)
	}
}
