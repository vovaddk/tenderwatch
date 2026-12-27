// Command tenderwatch finds public tenders in Prozorro that fit your rules,
// follows their changes and reports them in Telegram.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/app"
	"github.com/vovaddk/tenderwatch/internal/demo"
	"github.com/vovaddk/tenderwatch/internal/store"
	"github.com/vovaddk/tenderwatch/internal/users"

	"time"
)

const usage = `tenderwatch — tender alerts from Prozorro (unofficial)

  tenderwatch serve                    run the service
  tenderwatch user add LOGIN NAME      create an account; asks for a password
  tenderwatch user password LOGIN      set a new password
  tenderwatch user delete LOGIN        remove an account and everything it can open
  tenderwatch demo                     try it with invented tenders and a pretend Telegram

Settings are environment variables:
  DATABASE_URL     PostgreSQL address, required
  TELEGRAM_TOKEN   token of your bot; without it alerts are not sent
  LISTEN           where the web server listens, default 127.0.0.1:8080
  PUBLIC_URL       address people open, default http://localhost:8080
  BEHIND_PROXY     1 when a proxy that sets X-Forwarded-For stands in front, else 0; required with https
  BACKFILL_DAYS    how far back the first load goes, default 7
  KEEP_DAYS        when closed tenders nobody took are deleted, default 180
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(ctx, log, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "tenderwatch:", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return errors.New("no command given")
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "demo":
		fs := flag.NewFlagSet("demo", flag.ContinueOnError)
		listen := fs.String("listen", "127.0.0.1:8080", "address of the board")
		chat := fs.String("chat", "127.0.0.1:8081", "address of the pretend Telegram chat")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return demo.Run(ctx, log, os.Getenv("DATABASE_URL"), *listen, *chat)
	}
	cfg, err := app.Load(os.Getenv)
	if err != nil {
		return err
	}
	switch {
	case args[0] == "serve" && len(args) == 1:
		db, err := open(ctx, cfg)
		if err != nil {
			return err
		}
		defer db.Close()
		a, err := app.New(cfg, db, log)
		if err != nil {
			return err
		}
		return a.Run(ctx)
	case args[0] == "user" && len(args) >= 4 && args[1] == "add":
		db, err := open(ctx, cfg)
		if err != nil {
			return err
		}
		defer db.Close()
		password, err := readPassword()
		if err != nil {
			return err
		}
		svc := &users.Service{DB: db, Now: time.Now}
		if _, err := svc.Create(ctx, args[2], strings.Join(args[3:], " "), password, "uk"); err != nil {
			return err
		}
		fmt.Println("created", args[2])
		return nil
	case args[0] == "user" && len(args) == 3 && args[1] == "password":
		db, err := open(ctx, cfg)
		if err != nil {
			return err
		}
		defer db.Close()
		password, err := readPassword()
		if err != nil {
			return err
		}
		svc := &users.Service{DB: db, Now: time.Now}
		if err := svc.ResetPassword(ctx, args[2], password); err != nil {
			return err
		}
		fmt.Println("password changed; all sessions and the calendar address of", args[2], "are closed")
		return nil
	case args[0] == "user" && len(args) == 3 && args[1] == "delete":
		db, err := open(ctx, cfg)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := (&users.Service{DB: db, Now: time.Now}).Delete(ctx, args[2]); err != nil {
			return err
		}
		fmt.Println("deleted", args[2])
		return nil
	}
	fmt.Print(usage)
	return fmt.Errorf("unknown command %q", strings.Join(args, " "))
}

func open(ctx context.Context, cfg app.Config) (*pgxpool.Pool, error) {
	db, err := store.Open(ctx, cfg.DatabaseURL, "")
	if err != nil {
		return nil, err
	}
	if err := store.Migrate(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// readPassword asks without showing the letters, or takes the first line of a
// pipe. A password in the command line would stay in the shell's history.
func readPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, "Password: ")
	raw, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	return string(raw), err
}
