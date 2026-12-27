package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Outcome is what we know after trying to send a message.
type Outcome int

const (
	// Delivered: Telegram confirmed the message.
	Delivered Outcome = iota
	// NotSent: the message certainly did not reach the chat; trying again is safe.
	NotSent
	// Refused: Telegram answered that it will not deliver this message.
	Refused
	// ChatGone: the chat does not exist any more or has blocked the bot.
	ChatGone
	// BadToken: Telegram does not accept the bot itself.
	BadToken
	// Unknown: the request left, and no clear answer came back. The message may
	// or may not be in the chat, and the Bot API has no way to ask.
	Unknown
)

// Result of one attempt.
type Result struct {
	Outcome    Outcome
	MessageID  int64
	RetryAfter time.Duration
	MovedTo    int64 // the group became a supergroup with this id
	Err        string
}

// Button is an inline button: either a link or a callback.
type Button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Data string `json:"callback_data,omitempty"`
}

// Message is a ready text in Telegram's HTML.
type Message struct {
	ChatID  int64
	HTML    string
	Silent  bool
	Buttons [][]Button
}

// Bot is a minimal Telegram Bot API client. It never repeats a request by
// itself: whether repeating is safe is decided one level up.
type Bot struct {
	base  string
	token string
	http  *http.Client
}

const DefaultTelegramURL = "https://api.telegram.org"

func NewBot(base, token string) *Bot {
	if base == "" {
		base = DefaultTelegramURL
	}
	return &Bot{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type reply struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Code        int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  struct {
		RetryAfter int   `json:"retry_after"`
		MigrateTo  int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// call posts JSON. reached tells whether a connection was ready to carry the
// request; without one, nothing can have been delivered.
func (b *Bot) call(ctx context.Context, method string, body any) (r reply, reached bool, err error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return r, false, err
	}
	var got atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { got.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base+"/bot"+b.token+"/"+method, bytes.NewReader(raw))
	if err != nil {
		return r, false, errors.New("telegram address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := b.http.Do(req)
	if err != nil {
		return r, got.Load(), b.hide(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return r, true, b.hide(err)
	}
	if err := json.Unmarshal(data, &r); err != nil || !r.OK && r.Code == 0 {
		return reply{}, true, fmt.Errorf("telegram answered %d without a readable result", res.StatusCode)
	}
	return r, true, nil
}

// hide keeps the token, which is a part of every address, out of logs.
func (b *Bot) hide(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), b.token, "***"))
}

var botName = regexp.MustCompile(`^[A-Za-z0-9_]{3,40}$`)

// Username asks Telegram for the bot's own @name, needed for linking addresses.
func (b *Bot) Username(ctx context.Context) (string, error) {
	r, _, err := b.call(ctx, "getMe", map[string]any{})
	if err != nil {
		return "", err
	}
	var me struct {
		Username string `json:"username"`
	}
	if !r.OK || json.Unmarshal(r.Result, &me) != nil || !botName.MatchString(me.Username) {
		return "", fmt.Errorf("getMe: %d %s", r.Code, r.Description)
	}
	return me.Username, nil
}

// Send makes one attempt to deliver a message and reports honestly what is known.
func (b *Bot) Send(ctx context.Context, m Message) Result {
	body := map[string]any{
		"chat_id": m.ChatID, "text": m.HTML, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
		"disable_notification": m.Silent,
	}
	if len(m.Buttons) > 0 {
		body["reply_markup"] = map[string]any{"inline_keyboard": m.Buttons}
	}
	r, reached, err := b.call(ctx, "sendMessage", body)
	if err != nil {
		if !reached {
			return Result{Outcome: NotSent, Err: err.Error()}
		}
		return Result{Outcome: Unknown, Err: err.Error()}
	}
	if r.OK {
		var msg struct {
			ID int64 `json:"message_id"`
		}
		_ = json.Unmarshal(r.Result, &msg)
		return Result{Outcome: Delivered, MessageID: msg.ID}
	}
	out := Result{Err: fmt.Sprintf("%d %s", r.Code, r.Description)}
	desc := strings.ToLower(r.Description)
	switch {
	case r.Code == http.StatusTooManyRequests:
		out.Outcome, out.RetryAfter = NotSent, time.Duration(max(1, r.Parameters.RetryAfter))*time.Second
	case r.Parameters.MigrateTo != 0:
		out.Outcome, out.MovedTo = NotSent, r.Parameters.MigrateTo
	case r.Code == http.StatusUnauthorized, r.Code == http.StatusNotFound:
		out.Outcome = BadToken
	case r.Code == http.StatusForbidden, strings.Contains(desc, "chat not found"), strings.Contains(desc, "chat was deactivated"):
		out.Outcome = ChatGone
	case r.Code >= 500:
		out.Outcome = Unknown // an error on their side says nothing about delivery
	default:
		out.Outcome = Refused
	}
	return out
}
