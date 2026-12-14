package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// YouTube reads a public YouTube live chat with the YouTube Data API v3 and an API key.
//
// Quota, by Google's table: reading the chat costs 5 units a poll, finding a video's chat 1 unit, a channel's handle
// 1 unit, and finding a channel's live video one call of search, which has its own allowance of 100 calls a day. A
// project gets 10,000 units a day by default, so polling every 10 s uses about 1,800 units an hour.
type YouTube struct {
	APIKey string
	ChatID string
	Client *http.Client
	// Base is the API's address; tests change it.
	Base string
}

// YouTubeAPI is where the YouTube Data API v3 lives.
const YouTubeAPI = "https://youtube.googleapis.com/youtube/v3"

func (y *YouTube) Key() string { return "youtube-" + y.ChatID }

func (y *YouTube) base() string {
	if y.Base != "" {
		return y.Base
	}
	return YouTubeAPI
}

func (y *YouTube) client() *http.Client {
	if y.Client != nil {
		return y.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// apiError is the error the API returns.
type apiError struct {
	Status  int
	Reason  string
	Message string
}

func (e *apiError) Error() string {
	switch e.Reason {
	case "quotaExceeded", "dailyLimitExceeded":
		return "the API key's daily quota is used up; it starts again at midnight Pacific time"
	case "keyInvalid", "keyExpired", "API_KEY_INVALID":
		return "YouTube did not accept the API key"
	case "accessNotConfigured", "SERVICE_DISABLED":
		return "the YouTube Data API v3 is not turned on for the API key's Google Cloud project"
	case "liveChatNotFound":
		return "YouTube has no live chat with that ID"
	case "liveChatDisabled":
		return "the live chat is turned off for this stream"
	case "forbidden", "insufficientPermissions":
		return "YouTube does not let this API key read the chat (members-only and private chats need OAuth): " + e.Message
	}
	if e.Message != "" {
		return fmt.Sprintf("YouTube answered %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("YouTube answered %d", e.Status)
}

// permanent says whether waiting cannot help.
func (e *apiError) permanent() bool {
	switch e.Reason {
	case "rateLimitExceeded", "backendError", "internalError":
		return false
	}
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests && e.Status != http.StatusRequestTimeout
}

// get calls the API. The key goes in a header, so that it is in no URL and so in no error message or log.
func (y *YouTube) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, y.base()+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Goog-Api-Key", y.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := y.client().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err // the URL holds nothing secret, but it is long; the cause is what helps
		}
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
				Status  string `json:"status"`
				Errors  []struct {
					Reason string `json:"reason"`
				} `json:"errors"`
				Details []struct {
					Reason string `json:"reason"`
				} `json:"details"`
			} `json:"error"`
		}
		json.Unmarshal(body, &e)
		ae := &apiError{Status: resp.StatusCode, Message: e.Error.Message}
		if len(e.Error.Errors) > 0 {
			ae.Reason = e.Error.Errors[0].Reason
		}
		for _, d := range e.Error.Details {
			if d.Reason != "" && (ae.Reason == "" || ae.Reason == "forbidden" || ae.Reason == "badRequest") {
				ae.Reason = d.Reason
			}
		}
		if ae.Reason == "badRequest" && strings.Contains(ae.Message, "API key not valid") {
			ae.Reason = "keyInvalid"
		}
		if ae.Reason == "liveChatEnded" {
			return ErrEnded
		}
		if ae.permanent() {
			return Permanent{ae}
		}
		return ae
	}
	return json.Unmarshal(body, out)
}

type ytMessages struct {
	NextPageToken         string `json:"nextPageToken"`
	PollingIntervalMillis int64  `json:"pollingIntervalMillis"`
	OfflineAt             string `json:"offlineAt"`
	Items                 []struct {
		ID      string `json:"id"`
		Snippet struct {
			Type               string `json:"type"`
			PublishedAt        string `json:"publishedAt"`
			HasDisplayContent  bool   `json:"hasDisplayContent"`
			DisplayMessage     string `json:"displayMessage"`
			TextMessageDetails struct {
				MessageText string `json:"messageText"`
			} `json:"textMessageDetails"`
			SuperChatDetails struct {
				AmountDisplayString string `json:"amountDisplayString"`
				UserComment         string `json:"userComment"`
			} `json:"superChatDetails"`
			SuperStickerDetails struct {
				AmountDisplayString  string `json:"amountDisplayString"`
				SuperStickerMetadata struct {
					AltText string `json:"altText"`
				} `json:"superStickerMetadata"`
			} `json:"superStickerDetails"`
			MemberMilestoneChatDetails struct {
				UserComment string `json:"userComment"`
			} `json:"memberMilestoneChatDetails"`
		} `json:"snippet"`
		AuthorDetails struct {
			ChannelID       string `json:"channelId"`
			DisplayName     string `json:"displayName"`
			IsVerified      bool   `json:"isVerified"`
			IsChatOwner     bool   `json:"isChatOwner"`
			IsChatSponsor   bool   `json:"isChatSponsor"`
			IsChatModerator bool   `json:"isChatModerator"`
		} `json:"authorDetails"`
	} `json:"items"`
}

// ytKinds names the kinds of event that are shown; the rest (deleted messages, bans, members-only mode, polls) are
// left out.
var ytKinds = map[string]string{
	"textMessageEvent":            "text",
	"superChatEvent":              "superchat",
	"superStickerEvent":           "sticker",
	"newSponsorEvent":             "member",
	"memberMilestoneChatEvent":    "milestone",
	"membershipGiftingEvent":      "gift",
	"giftMembershipReceivedEvent": "gift",
	"giftEvent":                   "gift",
	"fanFundingEvent":             "superchat",
}

// Poll reads the chat once.
func (y *YouTube) Poll(ctx context.Context, cursor string) (Batch, error) {
	q := url.Values{"liveChatId": {y.ChatID}, "part": {"id,snippet,authorDetails"}, "maxResults": {"2000"}}
	if cursor != "" {
		q.Set("pageToken", cursor)
	}
	var r ytMessages
	if err := y.get(ctx, "/liveChat/messages", q, &r); err != nil {
		if errors.Is(err, ErrEnded) {
			return Batch{Cursor: cursor, Ended: true}, nil
		}
		return Batch{}, err
	}
	b := Batch{Cursor: r.NextPageToken, Wait: time.Duration(r.PollingIntervalMillis) * time.Millisecond}
	if b.Cursor == "" {
		b.Cursor = cursor
	}
	if r.OfflineAt != "" {
		b.Ended = true
	}
	for _, it := range r.Items {
		s := it.Snippet
		if s.Type == "chatEndedEvent" {
			b.Ended = true
			continue
		}
		kind, ok := ytKinds[s.Type]
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, s.PublishedAt)
		if err != nil {
			continue
		}
		m := Message{Platform: "youtube", ID: it.ID, Time: t.UTC(), Kind: kind, Text: s.DisplayMessage}
		switch kind {
		case "text":
			if s.TextMessageDetails.MessageText != "" {
				m.Text = s.TextMessageDetails.MessageText
			}
		case "superchat":
			m.Amount = s.SuperChatDetails.AmountDisplayString
			m.Text = s.SuperChatDetails.UserComment
		case "sticker":
			m.Amount = s.SuperStickerDetails.AmountDisplayString
			m.Text = s.SuperStickerDetails.SuperStickerMetadata.AltText
		case "milestone":
			if s.MemberMilestoneChatDetails.UserComment != "" {
				m.Text = s.MemberMilestoneChatDetails.UserComment
			}
		}
		a := it.AuthorDetails
		m.Author = Author{ID: a.ChannelID, Name: a.DisplayName, Owner: a.IsChatOwner, Moderator: a.IsChatModerator, Member: a.IsChatSponsor, Verified: a.IsVerified}
		b.Messages = append(b.Messages, m)
	}
	return b, nil
}

// YouTubeVideo is what LiveChat finds out about a video.
type YouTubeVideo struct {
	ID      string
	Title   string
	ChatID  string
	Ended   bool
	Started bool
}

// LiveChat finds the live chat of a video. It costs 1 unit.
func (y *YouTube) LiveChat(ctx context.Context, videoID string) (YouTubeVideo, error) {
	var r struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
			LiveStreamingDetails *struct {
				ActualStartTime  string `json:"actualStartTime"`
				ActualEndTime    string `json:"actualEndTime"`
				ActiveLiveChatID string `json:"activeLiveChatId"`
			} `json:"liveStreamingDetails"`
		} `json:"items"`
	}
	if err := y.get(ctx, "/videos", url.Values{"part": {"snippet,liveStreamingDetails"}, "id": {videoID}}, &r); err != nil {
		return YouTubeVideo{}, err
	}
	if len(r.Items) == 0 {
		return YouTubeVideo{}, Permanent{fmt.Errorf("YouTube has no public video %s", videoID)}
	}
	it := r.Items[0]
	v := YouTubeVideo{ID: it.ID, Title: it.Snippet.Title}
	if it.LiveStreamingDetails == nil {
		return v, Permanent{fmt.Errorf("%s is not a live stream", videoID)}
	}
	v.ChatID = it.LiveStreamingDetails.ActiveLiveChatID
	v.Started = it.LiveStreamingDetails.ActualStartTime != ""
	v.Ended = it.LiveStreamingDetails.ActualEndTime != ""
	if v.ChatID == "" {
		if v.Ended {
			return v, ErrEnded
		}
		return v, Permanent{fmt.Errorf("the live stream %s has no chat (it may be turned off)", videoID)}
	}
	return v, nil
}

// ChannelID turns a handle (@name) into a channel ID. It costs 1 unit; a channel ID is returned as it is.
func (y *YouTube) ChannelID(ctx context.Context, channel string) (string, error) {
	if !strings.HasPrefix(channel, "@") {
		return channel, nil
	}
	var r struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := y.get(ctx, "/channels", url.Values{"part": {"id"}, "forHandle": {channel}}, &r); err != nil {
		return "", err
	}
	if len(r.Items) == 0 {
		return "", Permanent{fmt.Errorf("YouTube has no channel %s", channel)}
	}
	return r.Items[0].ID, nil
}

// LiveVideo finds the video a channel is streaming now. It uses one call of search, of which there are 100 a day.
func (y *YouTube) LiveVideo(ctx context.Context, channelID string) (string, error) {
	var r struct {
		Items []struct {
			ID struct {
				VideoID string `json:"videoId"`
			} `json:"id"`
		} `json:"items"`
	}
	q := url.Values{"part": {"id"}, "channelId": {channelID}, "eventType": {"live"}, "type": {"video"}, "maxResults": {"5"}}
	if err := y.get(ctx, "/search", q, &r); err != nil {
		return "", err
	}
	if len(r.Items) == 0 {
		return "", Permanent{fmt.Errorf("the channel %s is not streaming now (YouTube's search can lag a minute behind; --video works at once)", channelID)}
	}
	return r.Items[0].ID.VideoID, nil
}

var (
	videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	videoURLParts  = []string{"/live/", "/shorts/", "/embed/", "youtu.be/"}
)

// VideoID takes a video ID or the address of a video: youtube.com/watch?v=ID, youtu.be/ID, youtube.com/live/ID.
func VideoID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if videoIDPattern.MatchString(s) {
		return s, nil
	}
	if u, err := url.Parse(s); err == nil {
		if v := u.Query().Get("v"); videoIDPattern.MatchString(v) {
			return v, nil
		}
	}
	for _, p := range videoURLParts {
		if i := strings.Index(s, p); i >= 0 {
			id := s[i+len(p):]
			if j := strings.IndexAny(id, "/?&#"); j >= 0 {
				id = id[:j]
			}
			if videoIDPattern.MatchString(id) {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("cannot find a video ID in %q: give the ID (11 characters) or the video's address", s)
}

// ChannelRef takes a channel ID (UC...), a handle (@name) or the address of a channel.
func ChannelRef(s string) (string, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "youtube.com/"); i >= 0 {
		s = s[i+len("youtube.com/"):]
		if j := strings.IndexAny(s, "?#"); j >= 0 {
			s = s[:j]
		}
		s = strings.TrimPrefix(s, "channel/")
		if j := strings.Index(s, "/"); j >= 0 {
			s = s[:j]
		}
	}
	if strings.HasPrefix(s, "@") && len(s) > 1 || strings.HasPrefix(s, "UC") && len(s) == 24 {
		return s, nil
	}
	return "", fmt.Errorf("cannot read %q as a channel: give its ID (UC...), its handle (@name) or its address", s)
}
