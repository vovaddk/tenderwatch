package demo

import (
	"encoding/json"
	"html/template"
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/vovaddk/tenderwatch/internal/fake"
)

var chatTemplate = template.Must(template.New("").Parse(`<!doctype html><html lang="uk"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<meta http-equiv="refresh" content="4"><title>Pretend chat</title><style>
body{margin:0;background:#d5dfe3;color:#101b20;font:16px/1.45 "Segoe UI",sans-serif}main{max-width:34rem;margin:auto;padding:1.25rem;display:grid;gap:.75rem}
h1{font-size:1rem;margin:0;color:#42555d}article{background:#fff;border-radius:4px 14px 14px;padding:.8rem 1rem;white-space:pre-line;overflow-wrap:anywhere}
form{display:grid;gap:.4rem;margin-top:-.4rem;grid-auto-flow:column;grid-auto-columns:1fr}button{font:inherit;padding:.6rem;border:0;border-radius:8px;background:#5d7986;color:#fff;cursor:pointer}
a{color:#0b5e8f}.answer{font-size:.9rem;color:#42555d}</style>
<main><h1>Pretend Telegram chat «Відділ продажу» · nothing here was really sent</h1>
{{range .Messages}}<article>{{.Text}}</article>{{if .Buttons}}<form method="post">{{range .Buttons}}<button name="data" value="{{.Data}}">{{.Text}}</button>{{end}}</form>{{end}}{{else}}<p>Поки тихо. / Quiet so far.</p>{{end}}
{{if .Answer}}<p class="answer">{{.Answer}}</p>{{end}}</main></html>`))

type chatMessage struct {
	Text    template.HTML
	Buttons []struct {
		Text string `json:"text"`
		Data string `json:"callback_data"`
	}
}

// chatPage shows what the pretend Telegram received, newest first.
func chatPage(tg *fake.Telegram) http.Handler {
	var updates atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			tg.Press(updates.Add(1), chatID, r.PostFormValue("data"))
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		var view struct {
			Messages []chatMessage
			Answer   string
		}
		sent := tg.Messages()
		for i := len(sent) - 1; i >= 0; i-- {
			// This is the markup the service made for Telegram. Showing it as is
			// demonstrates that strangers' texts were escaped on the way.
			m := chatMessage{Text: template.HTML(sent[i].Text)} //nolint:gosec // see above
			var kb struct {
				Rows [][]json.RawMessage `json:"inline_keyboard"`
			}
			_ = json.Unmarshal(sent[i].Markup, &kb)
			for _, row := range kb.Rows {
				raw, _ := json.Marshal(row)
				buttons := m.Buttons
				if json.Unmarshal(raw, &buttons) == nil && len(buttons) > 0 && buttons[0].Data != "" {
					m.Buttons = buttons
				}
			}
			view.Messages = append(view.Messages, m)
		}
		if a := tg.Answers(); len(a) > 0 {
			view.Answer = "№ " + strconv.Itoa(len(a)) + ": " + a[len(a)-1]
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
		_ = chatTemplate.Execute(w, view)
	})
	return http.NewCrossOriginProtection().Handler(h)
}
