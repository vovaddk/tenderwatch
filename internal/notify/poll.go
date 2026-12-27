package notify

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/i18n"
)

// Poller receives what people send to the bot: the code that links a chat to a
// channel, and presses of the buttons under messages.
type Poller struct {
	DB   *pgxpool.Pool
	Bot  *Bot
	Now  func() time.Time
	Log  *slog.Logger
	Wait time.Duration // how long Telegram may hold an empty answer
}

// NewLinkCode returns a one-time code and the hash to store.
func NewLinkCode() (code string, hash []byte) {
	b := make([]byte, 15)
	_, _ = rand.Read(b)
	code = base32.StdEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(code))
	return code, h[:]
}

type update struct {
	ID      int64 `json:"update_id"`
	Message *struct {
		Text string `json:"text"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
	Callback *struct {
		ID      string `json:"id"`
		Data    string `json:"data"`
		Message *struct {
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

// Step receives and handles one batch of updates.
func (p *Poller) Step(ctx context.Context) error {
	// After a week of silence Telegram starts the numbers from a random place, so
	// the old position means nothing. What was handled was also confirmed by then.
	if _, err := p.DB.Exec(ctx, `UPDATE telegram_state SET next_update = 0 WHERE update_at < $1`, p.Now().Add(-6*24*time.Hour)); err != nil {
		return err
	}
	var next int64
	if err := p.DB.QueryRow(ctx, `SELECT next_update FROM telegram_state`).Scan(&next); err != nil {
		return err
	}
	call, cancel := context.WithTimeout(ctx, p.Wait+20*time.Second)
	defer cancel()
	r, _, err := p.Bot.call(call, "getUpdates", map[string]any{
		"offset": next, "timeout": int(p.Wait / time.Second), "allowed_updates": []string{"message", "callback_query"},
	})
	if err != nil {
		return err
	}
	if !r.OK {
		return fmt.Errorf("getUpdates: %d %s", r.Code, r.Description)
	}
	var list []json.RawMessage
	if err := json.Unmarshal(r.Result, &list); err != nil {
		return fmt.Errorf("getUpdates: %w", err)
	}
	for _, raw := range list {
		var u update
		if err := json.Unmarshal(raw, &u); err != nil {
			p.Log.Warn("telegram update not understood", "error", err)
			id := struct {
				ID int64 `json:"update_id"`
			}{}
			if err := json.Unmarshal(raw, &id); err != nil {
				return fmt.Errorf("getUpdates: %w", err)
			}
			u = update{ID: id.ID} // skipped, or it would come back for ever
		}
		if err := p.handle(ctx, u); err != nil {
			return err
		}
	}
	_, err = p.DB.Exec(ctx, `UPDATE telegram_state SET error = NULL, error_at = NULL WHERE error IS NOT NULL`)
	return err
}

// handle applies an update and moves the position in one transaction, so an
// update that Telegram delivers twice is applied once. The answer to the person
// comes after that and may be lost: it is a courtesy, not a record.
func (p *Poller) handle(ctx context.Context, u update) error {
	var after func(context.Context)
	err := pgx.BeginFunc(ctx, p.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE telegram_state SET next_update = $1 + 1, update_at = $2 WHERE next_update <= $1`, u.ID, p.Now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		switch {
		case u.Message != nil:
			after, err = p.link(ctx, tx, u.Message.Chat.ID, u.Message.Text)
		case u.Callback != nil && u.Callback.Message != nil:
			var text string
			text, err = p.press(ctx, tx, u.Callback.Message.Chat.ID, u.Callback.Data)
			after = func(ctx context.Context) {
				_, _, _ = p.Bot.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": u.Callback.ID, "text": text})
			}
		}
		return err
	})
	if err == nil && after != nil {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		after(ctx)
	}
	return err
}

// link ties the chat to the channel whose code was sent as "/start CODE".
// Everything else people write is ignored without an answer.
func (p *Poller) link(ctx context.Context, tx pgx.Tx, chat int64, text string) (func(context.Context), error) {
	cmd, code, _ := strings.Cut(strings.TrimSpace(text), " ")
	if name, _, _ := strings.Cut(cmd, "@"); name != "/start" {
		return nil, nil
	}
	hash := sha256.Sum256([]byte(strings.TrimSpace(code)))
	var name, lang string
	err := tx.QueryRow(ctx, `UPDATE channels SET chat_id = $1, link_hash = NULL, link_until = NULL, enabled = true, error = NULL, fail_streak = 0
		WHERE link_hash = $2 AND link_until > $3 RETURNING name, lang`, chat, hash[:], p.Now()).Scan(&name, &lang)
	w := writer{Printer: i18n.Printer{Lang: lang, Loc: time.UTC}}
	answer := w.T("tg.linked", esc(name))
	if errors.Is(err, pgx.ErrNoRows) {
		answer, err = w.T("tg.link_bad"), nil
	}
	return func(ctx context.Context) { p.Bot.Send(ctx, Message{ChatID: chat, HTML: answer}) }, err
}

var tenderID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// press handles "take" and "not for us". The chat itself is the permission:
// only a chat linked to a channel that reports this tender may decide.
func (p *Poller) press(ctx context.Context, tx pgx.Tx, chat int64, data string) (string, error) {
	action, id, _ := strings.Cut(data, ":")
	state := map[string]string{"take": "taken", "skip": "dismissed"}[action]
	if state == "" || !tenderID.MatchString(id) {
		return i18n.Printer{Lang: "uk", Loc: time.UTC}.T("tg.not_linked"), nil
	}
	var channel, owner int64
	var lang string
	err := tx.QueryRow(ctx, `SELECT c.id, coalesce(c.owner_id, 0), c.lang FROM channels c WHERE c.chat_id = $1 AND c.enabled
		AND EXISTS (SELECT FROM notifications n WHERE n.channel_id = c.id AND n.tender_id = $2) ORDER BY c.id LIMIT 1`, chat, id).Scan(&channel, &owner, &lang)
	w := i18n.Printer{Lang: lang, Loc: time.UTC}
	if errors.Is(err, pgx.ErrNoRows) {
		return w.T("tg.not_linked"), nil
	}
	if err != nil {
		return "", err
	}
	if state != "taken" {
		owner = 0
	}
	now, err := board.Decide(ctx, tx, p.Now(), id, state, owner, 0, board.Actor{Channel: channel})
	switch {
	case errors.Is(err, board.ErrNotFound):
		return w.T("tg.gone"), nil
	case errors.Is(err, board.ErrConflict) && now.State == "taken":
		name := now.Name
		if name == "" {
			name = w.T("tg.nobody")
		}
		return w.T("tg.already_taken", name), nil
	case errors.Is(err, board.ErrConflict):
		return w.T("tg.already"), nil
	case err != nil:
		return "", err
	}
	return w.T("tg.done_" + state), nil
}

// Run polls until the context ends.
func (p *Poller) Run(ctx context.Context) {
	pause := time.Second
	for ctx.Err() == nil {
		if err := p.Step(ctx); err != nil && ctx.Err() == nil {
			p.Log.Warn("telegram updates", "error", err)
			_, _ = p.DB.Exec(ctx, `UPDATE telegram_state SET error = $1, error_at = $2`, err.Error(), p.Now())
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
			pause = min(pause*2, time.Minute)
			continue
		}
		pause = time.Second
	}
}
