// Package users keeps accounts, passwords and browser sessions.
package users

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
)

var (
	ErrDenied   = errors.New("wrong login or password")
	ErrWait     = errors.New("too many attempts, wait a minute")
	ErrTaken    = errors.New("this login is taken")
	ErrLogin    = errors.New("a login is 2 to 60 lowercase latin letters, digits, dots, dashes or underscores")
	ErrName     = errors.New("a name is 1 to 100 characters")
	ErrPassword = errors.New("a password is 10 to 200 characters")
)

const (
	MinPassword = 10
	maxPassword = 200
	SessionTime = 30 * 24 * time.Hour
)

type User struct {
	ID       int64
	Login    string
	Name     string
	Lang     string
	Calendar bool // a calendar address exists
}

type Service struct {
	DB  *pgxpool.Pool
	Now func() time.Time

	throttle throttle
}

// Hashing takes 19 MiB each time (OWASP's setting for argon2id). Two at once is
// plenty for a small team and keeps a flood of logins from eating the memory.
const (
	argonTime   = 2
	argonMemory = 19 * 1024
	saltSize    = 16
	hashSize    = 32
)

var hashing = make(chan struct{}, 2)

// maxWaiting bounds the queue for hashing. Whoever finds it full is asked to try
// again instead of waiting behind a flood.
const maxWaiting = 20

var waiting atomic.Int32

func derive(ctx context.Context, password string, salt []byte) ([]byte, error) {
	if waiting.Add(1) > maxWaiting {
		waiting.Add(-1)
		return nil, ErrWait
	}
	defer waiting.Add(-1)
	select {
	case hashing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-hashing }()
	return argon2.IDKey([]byte(password), salt, argonTime, argonMemory, 1, hashSize), nil
}

var b64 = base64.RawURLEncoding

func hashPassword(ctx context.Context, password string) (string, error) {
	salt := make([]byte, saltSize)
	_, _ = rand.Read(salt)
	key, err := derive(ctx, password, salt)
	return "argon2id." + b64.EncodeToString(salt) + "." + b64.EncodeToString(key), err
}

var errDamaged = errors.New("a stored password hash is damaged")

func checkPassword(ctx context.Context, password, stored string) (bool, error) {
	parts := strings.Split(stored, ".")
	if len(parts) != 3 || parts[0] != "argon2id" {
		return false, errDamaged
	}
	salt, err1 := b64.DecodeString(parts[1])
	want, err2 := b64.DecodeString(parts[2])
	if err1 != nil || err2 != nil {
		return false, errDamaged
	}
	key, err := derive(ctx, password, salt)
	return err == nil && subtle.ConstantTimeCompare(key, want) == 1, err
}

// nobody is checked for unknown logins, so that the answer takes equally long
// and does not reveal which logins exist.
var nobody = "argon2id." + b64.EncodeToString(make([]byte, saltSize)) + "." + b64.EncodeToString(make([]byte, hashSize))

func validPassword(p string) error {
	if n := utf8.RuneCountInString(p); n < MinPassword || n > maxPassword {
		return ErrPassword
	}
	return nil
}

func validLogin(s string) bool {
	return len(s) >= 2 && len(s) <= 60 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// Create adds an account.
func (s *Service) Create(ctx context.Context, login, name, password, lang string) (int64, error) {
	if !validLogin(login) {
		return 0, ErrLogin
	}
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 100 {
		return 0, ErrName
	}
	if err := validPassword(password); err != nil {
		return 0, err
	}
	hash, err := hashPassword(ctx, password)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.DB.QueryRow(ctx, `INSERT INTO users (login, name, pass_hash, lang) VALUES ($1, $2, $3, $4) RETURNING id`,
		login, name, hash, lang).Scan(&id)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.ConstraintName == "users_login_key" {
		return 0, ErrTaken
	}
	return id, err
}

const columns = `u.id, u.login, u.name, u.lang, u.calendar_hash IS NOT NULL`

func scan(row pgx.Row, more ...any) (User, error) {
	var u User
	err := row.Scan(append([]any{&u.ID, &u.Login, &u.Name, &u.Lang, &u.Calendar}, more...)...)
	return u, err
}

// List returns everybody, for choosing who is responsible.
func (s *Service) List(ctx context.Context) ([]User, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+columns+` FROM users u ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) { return scan(r) })
}

func newToken() (token string, hash []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token = b64.EncodeToString(b)
	return token, digest(token)
}

// digest is what the database keeps instead of a secret: a stolen copy of the
// database opens neither sessions nor calendars. The secrets are random, so a
// fast hash is enough for them.
func digest(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Login checks the password and opens a session. from is the caller's address.
func (s *Service) Login(ctx context.Context, login, password, from string) (string, error) {
	now := s.Now()
	login = strings.ToLower(strings.TrimSpace(login))
	if !validLogin(login) || utf8.RuneCountInString(password) > maxPassword {
		return "", ErrDenied // cannot exist, so there is nothing to count or to hide
	}
	from = network(from)
	key := login + "\n" + from
	if !s.throttle.allow(from, addressTries, now) || !s.throttle.allow(key, loginTries, now) {
		return "", ErrWait
	}
	var id int64
	stored := nobody
	err := s.DB.QueryRow(ctx, `SELECT id, pass_hash FROM users WHERE login = $1`, login).Scan(&id, &stored)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	ok, err := checkPassword(ctx, password, stored)
	if err != nil {
		return "", err
	}
	if !ok || id == 0 {
		return "", ErrDenied
	}
	s.throttle.forget(key)
	token, hash := newToken()
	// The password may have been changed while it was being compared. A session
	// is made only for the hash that was compared, and the row lock puts the two
	// in order: a change that comes later will find this session and close it.
	made, err := s.DB.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
		SELECT $1, id, $3 FROM users WHERE id = $2 AND pass_hash = $4 FOR SHARE`, hash, id, now.Add(SessionTime), stored)
	if err != nil {
		return "", err
	}
	if made.RowsAffected() == 0 {
		return "", ErrDenied
	}
	return token, nil
}

// BySession returns ErrDenied for an unknown or expired session.
func (s *Service) BySession(ctx context.Context, token string) (User, error) {
	u, err := scan(s.DB.QueryRow(ctx, `SELECT `+columns+` FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = $1 AND s.expires_at > $2`,
		digest(token), s.Now()))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrDenied
	}
	return u, err
}

func (s *Service) Logout(ctx context.Context, token string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, digest(token))
	return err
}

// ChangePassword also closes all other sessions of the person and their calendar
// address: a changed password must lock out whoever knew the old one.
func (s *Service) ChangePassword(ctx context.Context, id int64, old, fresh, keepToken string) error {
	key := fmt.Sprintf("password of %d", id)
	if !s.throttle.allow(key, loginTries, s.Now()) {
		return ErrWait
	}
	var stored string
	if err := s.DB.QueryRow(ctx, `SELECT pass_hash FROM users WHERE id = $1`, id).Scan(&stored); err != nil {
		return err
	}
	if utf8.RuneCountInString(old) > maxPassword {
		return ErrDenied
	}
	if ok, err := checkPassword(ctx, old, stored); err != nil {
		return err
	} else if !ok {
		return ErrDenied
	}
	if err := validPassword(fresh); err != nil {
		return err
	}
	s.throttle.forget(key)
	return s.setPassword(ctx, id, stored, fresh, digest(keepToken))
}

// Delete removes an account with its sessions and calendar address. Tenders the
// person was responsible for stay in work without a responsible person.
func (s *Service) Delete(ctx context.Context, login string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// The lock keeps anybody from giving this user one more channel meanwhile.
		var id int64
		err := tx.QueryRow(ctx, `SELECT id FROM users WHERE login = $1 FOR UPDATE`, login).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no user %q", login)
		}
		if err != nil {
			return err
		}
		// Their own chat must stop hearing about tenders and stop deciding.
		if _, err := tx.Exec(ctx, `UPDATE channels SET enabled = false, chat_id = NULL, link_hash = NULL, link_until = NULL WHERE owner_id = $1`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, id)
		return err
	})
}

// ResetPassword is for the command line: it closes every session and the
// calendar address.
func (s *Service) ResetPassword(ctx context.Context, login, fresh string) error {
	if err := validPassword(fresh); err != nil {
		return err
	}
	var id int64
	err := s.DB.QueryRow(ctx, `SELECT id FROM users WHERE login = $1`, login).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no user %q", login)
	}
	if err != nil {
		return err
	}
	return s.setPassword(ctx, id, "", fresh, nil)
}

// setPassword replaces the password. When was is not empty, it must still be the
// stored hash: somebody who proved the old password must not undo a reset that
// happened meanwhile.
func (s *Service) setPassword(ctx context.Context, id int64, was, fresh string, keep []byte) error {
	hash, err := hashPassword(ctx, fresh)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `UPDATE users SET pass_hash = $2, calendar_hash = NULL WHERE id = $1 AND ($3 = '' OR pass_hash = $3)`, id, hash, was)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrDenied
		}
		_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash IS DISTINCT FROM $2`, id, keep)
		return err
	})
}

func (s *Service) SetLang(ctx context.Context, id int64, lang string) error {
	_, err := s.DB.Exec(ctx, `UPDATE users SET lang = $2 WHERE id = $1`, id, lang)
	return err
}

// NewCalendar creates the secret part of a personal calendar address. The
// previous address stops working.
func (s *Service) NewCalendar(ctx context.Context, id int64) (string, error) {
	token, hash := newToken()
	_, err := s.DB.Exec(ctx, `UPDATE users SET calendar_hash = $2 WHERE id = $1`, id, hash)
	return token, err
}

func (s *Service) DropCalendar(ctx context.Context, id int64) error {
	_, err := s.DB.Exec(ctx, `UPDATE users SET calendar_hash = NULL WHERE id = $1`, id)
	return err
}

func (s *Service) ByCalendar(ctx context.Context, token string) (User, error) {
	u, err := scan(s.DB.QueryRow(ctx, `SELECT `+columns+` FROM users u WHERE u.calendar_hash = $1`, digest(token)))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrDenied
	}
	return u, err
}

// Prune deletes expired sessions.
func (s *Service) Prune(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, s.Now())
	return err
}
