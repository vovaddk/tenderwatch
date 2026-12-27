package fake

import (
	"encoding/json"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

var tags = regexp.MustCompile(`<[^>]*>`)

// Sent is a message that reached a chat.
type Sent struct {
	Chat    int64           `json:"chat_id"`
	Text    string          `json:"text"`
	Mode    string          `json:"parse_mode"`
	Silent  bool            `json:"disable_notification"`
	Markup  json.RawMessage `json:"reply_markup"`
	Preview struct {
		Disabled bool `json:"is_disabled"`
	} `json:"link_preview_options"`
}

// Telegram keeps delivered messages in memory, as chats would.
type Telegram struct {
	mu      sync.Mutex
	sent    []Sent
	faults  []Fault
	updates []map[string]any
	answers []string
}

func (t *Telegram) Fail(f ...Fault) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.faults = append(t.faults, f...)
}

func (t *Telegram) Messages() []Sent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Sent(nil), t.sent...)
}

// Answers returns the texts shown after button presses.
func (t *Telegram) Answers() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.answers...)
}

// Write imitates a person writing to the bot.
func (t *Telegram) Write(id, chat int64, text string) {
	t.push(map[string]any{"update_id": id, "message": map[string]any{"text": text, "chat": map[string]any{"id": chat}}})
}

// Press imitates a pressed button.
func (t *Telegram) Press(id, chat int64, data string) {
	t.push(map[string]any{"update_id": id, "callback_query": map[string]any{"id": "q", "data": data, "message": map[string]any{"chat": map[string]any{"id": chat}}}})
}

func (t *Telegram) push(u map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.updates = append(t.updates, u)
}

func (t *Telegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	reply := func(code int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	refuse := func(code int, text string, params map[string]any) {
		reply(code, map[string]any{"ok": false, "error_code": code, "description": text, "parameters": params})
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch method {
	case "getUpdates":
		var q struct {
			Offset int64 `json:"offset"`
		}
		_ = json.Unmarshal(raw, &q)
		// Asking from a position confirms everything before it.
		t.updates = slices.DeleteFunc(t.updates, func(u map[string]any) bool { return u["update_id"].(int64) < q.Offset })
		out := append([]map[string]any{}, t.updates...)
		if len(out) == 0 { // the demo would otherwise spin
			t.mu.Unlock()
			time.Sleep(200 * time.Millisecond)
			t.mu.Lock()
		}
		reply(200, map[string]any{"ok": true, "result": out})
	case "getMe":
		reply(200, map[string]any{"ok": true, "result": map[string]any{"id": 1, "is_bot": true, "username": "tenderwatch_demo_bot"}})
	case "answerCallbackQuery":
		var q struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &q)
		t.answers = append(t.answers, q.Text)
		reply(200, map[string]any{"ok": true, "result": true})
	case "sendMessage":
		fault := None
		if len(t.faults) > 0 {
			fault, t.faults = t.faults[0], t.faults[1:]
		}
		switch fault {
		case TooMany:
			refuse(429, "Too Many Requests: retry after 7", map[string]any{"retry_after": 7})
			return
		case ServerError:
			refuse(500, "Internal Server Error", nil)
			return
		case Gateway:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502</html>"))
			return
		case Forbidden:
			refuse(403, "Forbidden: bot was blocked by the user", nil)
			return
		case Unauthorized:
			refuse(401, "Unauthorized", nil)
			return
		case BadRequest:
			refuse(400, "Bad Request: can't parse entities", nil)
			return
		case Migrated:
			refuse(400, "Bad Request: group chat was upgraded to a supergroup chat", map[string]any{"migrate_to_chat_id": -100777})
			return
		case Hang:
			t.mu.Unlock()
			<-r.Context().Done()
			t.mu.Lock()
			return
		}
		var m Sent
		if err := json.Unmarshal(raw, &m); err != nil {
			refuse(400, "Bad Request", nil)
			return
		}
		plain := html.UnescapeString(tags.ReplaceAllString(m.Text, ""))
		if len(utf16.Encode([]rune(plain))) > 4096 {
			refuse(400, "Bad Request: message is too long", nil)
			return
		}
		t.sent = append(t.sent, m)
		if fault == AcceptThenCut {
			panic(http.ErrAbortHandler)
		}
		reply(200, map[string]any{"ok": true, "result": map[string]any{"message_id": len(t.sent)}})
	default:
		refuse(404, "Not Found", nil)
	}
}
