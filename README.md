# tenderwatch

[![CI](https://github.com/vovaddk/tenderwatch/actions/workflows/ci.yml/badge.svg)](https://github.com/vovaddk/tenderwatch/actions/workflows/ci.yml)

Finds public tenders in Prozorro, the Ukrainian procurement system, that suit a small company. It then watches
them: what changed, when offers close, who on the team is responsible. Alerts go to Telegram, the work happens on
a web board.

**Unofficial.** This project is not connected with Prozorro or Telegram. It only reads the open Prozorro API. Check
the tender on prozorro.gov.ua before you submit an offer.

![The board: tenders by deadline, each with the words that matched](docs/images/board.png)

All people, companies and tenders in the pictures are invented.

## What it does

- **Reads the change feed** of Prozorro and remembers its place, so a restart leaves no gap and makes no duplicate.
- **Searches by rules**: words in any grammatical form, minus words, ДК 021 codes with everything below them, region,
  buyer, sum and type of procedure. Before you save a rule, it shows what the rule would have found.
- **Explains itself.** Every tender shows which rule and which word brought it.
- **Tells what changed** in plain words, such as "Deadline extended: was 31 Dec, now 3 Jan". Important changes are
  apart from small ones.
- **Sends alerts** at once or in one daily digest, keeps quiet hours, and reminds before offers close.
- **Keeps the team's work**: take it or skip it, responsible person, notes, a calendar of deadlines with .ics export.
- Speaks Ukrainian and English, has a dark theme, and works on a phone. The site uses no JavaScript.

| A tender: why it is here, what changed | A rule tried before saving |
|---|---|
| ![Tender page](docs/images/tender.png) | ![Rule preview](docs/images/rule.png) |

| Calendar of deadlines | Alerts (a pretend chat) |
|---|---|
| ![Calendar](docs/images/calendar.png) | ![Chat](docs/images/chat.png) |

<details><summary>Dark theme, phone, service status</summary>

![Dark board](docs/images/board-dark.png)
![Board on a phone](docs/images/board-phone.png)
![Service status with an unconfirmed message](docs/images/status.png)

</details>

## Try the demo

You need Go 1.27.4 or newer and an empty PostgreSQL database. PostgreSQL 19 is the version it is tested on.

```sh
export DATABASE_URL=postgres://user:password@localhost:5432/tenderwatch
go run ./cmd/tenderwatch demo
```

In PowerShell, the first line is `$env:DATABASE_URL = "postgres://user:password@localhost:5432/tenderwatch"`.

Open http://localhost:8080. The login and password are on the sign-in page. The pretend Telegram chat is at
http://localhost:8081, and its buttons work.

The demo is the real service, but Prozorro and Telegram are pretend servers inside the same program. Nothing leaves
your computer. The demo lives in its own schema, `tenderwatch_demo`, which is deleted at every start.

## Run it for real

```sh
go build ./cmd/tenderwatch
export DATABASE_URL=postgres://user:password@localhost:5432/tenderwatch
./tenderwatch user add olena "Olena"
./tenderwatch serve
```

The result is one file. The dictionary, pages, fonts and time zones are inside it.

| Variable | Meaning | Default |
|---|---|---|
| `DATABASE_URL` | PostgreSQL address | required |
| `TELEGRAM_TOKEN` | token of your bot; without it alerts are not sent | empty |
| `LISTEN` | where the web server listens | `127.0.0.1:8080` |
| `PUBLIC_URL` | address people open | `http://localhost:8080` |
| `BEHIND_PROXY` | `1` when a proxy that sets `X-Forwarded-For` stands in front, else `0` | `0`; required when `PUBLIC_URL` is https |
| `BACKFILL_DAYS` | how far back the first load goes | `7` |
| `KEEP_DAYS` | when closed tenders nobody took are deleted | `180` |

Other commands: `tenderwatch user password LOGIN` and `tenderwatch user delete LOGIN`.

- The service has no HTTPS of its own. On the internet, put a proxy such as Caddy or nginx in front of it.
- To connect a chat, create a channel on the board and send the bot the code it shows.
- Give the service 35 seconds to stop (`TimeoutStopSec` in systemd, `stop_grace_period` in Docker). A message that is
  on its way is then finished, not left in doubt.
- Run one copy of the service per database.

## How it works

```
Prozorro feed ──> reader ──> queue ──> downloader ──> tender, changes, matches, alerts ──> sender ──> Telegram
                    │                      │                                                 │
                    └── place in the feed  └── all in one transaction                        └── state of every message
```

### Reading the feed

The feed lists changed tenders in order and gives an opaque position. The reader saves a page and the new position in
one transaction. The downloader then takes tenders from the queue. If either dies, what was not finished is still in
the database.

There is a pause of at least half a second between requests, `Retry-After` is respected, and the pause grows after
failures. If the feed announces a version the server does not have yet, the service asks again for about a day. If the
server refuses the saved position, the reader steps back an hour and reads that part again.

### One message per event

Telegram has no way to ask "did you already get this message?". So a lost answer leaves two choices: maybe send twice, or
maybe not send at all. The service writes `sending` to the database before the request, and what follows is this:

| What happened | What the service does |
|---|---|
| Telegram accepted | `sent`, never repeated |
| Telegram refused and asked to wait | tries again after the wait |
| No connection was made | tries again, nothing was sent |
| Telegram refuses this chat | `failed`, the channel shows why |
| The answer was lost, or the service died after `sending` | `unknown`, **not repeated**; the status page asks a person to look into the chat |

For each channel you can choose the other way for the last case. Then the message is repeated, at most three times in
all, and says that it may be a repeat.

### Rules and tenders at the same time

A rule may be saved while a tender is being stored. Then each could miss the other. A shared lock in PostgreSQL makes
one wait for the other, and a test stops both at the worst moment to prove it.

### Texts written by strangers

Anybody can publish a tender, so its texts are not trusted:

- they are escaped on the site and in Telegram, and a strict content policy forbids scripts;
- invisible characters and characters that reverse the text direction are removed;
- links lead only to known Prozorro hosts; other links are shown as plain text;
- the parser limits sizes, dates and amounts, so one broken tender cannot stop the rest.

## Why this stack

- **Go**: a long-running service with several workers, and one file to deploy.
- **PostgreSQL**: transactions and locks do the hard part, so no separate queue is needed. An index over word forms
  makes the search quick.
- **Pages from the server, no JavaScript**: the board is lists and forms. Nothing has to be built.
- **A dictionary for word forms**, not cutting of endings: see the numbers below. The service reads the Ukrainian Hunspell
  dictionary with its own code and keeps it in memory.

Only three libraries are used directly: `pgx`, `x/crypto` and `x/term`.

## Search quality

Measured on 240 real tenders and 14 topics, with 139 pairs of a topic and a tender that suits it.

| Way of comparing | Found | Missed | Extra | Precision | Recall | F1 averaged over topics |
|---|---:|---:|---:|---:|---:|---:|
| Exact words, no morphology | 108 | 31 | 10 | 92% | 78% | 0.72 |
| Cutting endings | 127 | 12 | 10 | 93% | 91% | 0.87 |
| Dictionary (used by the service) | 131 | 8 | 10 | 93% | 94% | 0.90 |
| Dictionary, long description too | 131 | 8 | 10 | 93% | 94% | 0.90 |
| Dictionary or ДК 021 code | 138 | 1 | 16 | 90% | 99% | 0.92 |

<details><summary>By topic, with the dictionary</summary>

| Topic | Relevant | Words: found / missed / extra | Words or codes: found / missed / extra |
|---|---:|---:|---:|
| Постачання електричної енергії | 53 | 53 / 0 / 0 | 53 / 0 / 0 |
| М'ясо і птиця | 8 | 8 / 0 / 0 | 8 / 0 / 0 |
| Хліб і випічка | 6 | 6 / 0 / 0 | 6 / 0 / 0 |
| Організація харчування | 14 | 13 / 1 / 0 | 14 / 0 / 0 |
| Бензин і дизельне паливо | 6 | 6 / 0 / 0 | 6 / 0 / 1 |
| Вивезення й захоронення побутових відходів | 6 | 6 / 0 / 1 | 6 / 0 / 1 |
| Охорона об'єктів | 7 | 6 / 1 / 0 | 7 / 0 / 0 |
| Ремонт автомобілів і спецтехніки | 5 | 2 / 3 / 0 | 4 / 1 / 1 |
| Ремонт і будівництво будівель та доріг | 7 | 5 / 2 / 6 | 7 / 0 / 7 |
| Ліки та вакцини | 6 | 6 / 0 / 3 | 6 / 0 / 4 |
| Доступ до інтернету | 6 | 5 / 1 / 0 | 6 / 0 / 0 |
| Молочні продукти | 7 | 7 / 0 / 0 | 7 / 0 / 0 |
| Медичний кисень | 4 | 4 / 0 / 0 | 4 / 0 / 0 |
| Реактиви й тести для лабораторії | 4 | 4 / 0 / 0 | 4 / 0 / 2 |

</details>

Precision is the share of right answers among the found ones. Recall is the share of suitable tenders that were found.

Read these numbers with care:

- The set is small, and 53 of the 139 pairs belong to one easy topic, electricity. The last column gives each topic the
  same weight.
- An AI assistant labelled the set from the titles and item names, before the first measurement, and wrote the rules
  too. No procurement specialist checked the labels.
- The gain over cutting endings is 4 more tenders found. The dictionary is better, but not by a mile.
- Words alone miss tenders that name the thing differently. Adding codes finds nearly all of them and brings more
  extra ones.

Run it yourself with `go run ./eval`. A test compares this section with its output.

## Checks

```sh
export TEST_DATABASE_URL=postgres://user:password@localhost:5432/postgres
go test ./...
golangci-lint run ./...
```

The database user must be allowed to create databases: every test gets its own. Without `TEST_DATABASE_URL` the tests
fail, they are not skipped.

Browser tests work with the demo:

```sh
export DATABASE_URL=postgres://user:password@localhost:5432/tenderwatch
cd e2e
npm ci
npx playwright install chromium firefox webkit
npm test
```

What is checked:

- **Real answers of the API**, saved with contacts removed, go through the parser and the rules.
- **A pretend Prozorro** cuts connections, answers with errors, limits, late and stale versions.
- **A pretend Telegram** accepts and hides the answer, refuses, asks to wait.
- **The main promise**: a test with random failures kills the workers at chosen moments. Every tender must arrive and no
  message may be delivered twice.
- **Matching and locking on real PostgreSQL**, and that the index never hides what the rules would find.
- **Every page** in Chromium and a phone-sized WebKit: accessibility rules, no sideways scrolling, no errors in the
  console.

What is **not** checked:

- Real Telegram: there was never a token. The bot follows the documentation and was tried only on the pretend server.
- Weeks of work with the real API. The feed and the answers were studied with a few hundred careful requests.
- Firefox during development: its test build did not start on that computer. `npm test` and CI include it.
- Load: many users, or years of history.
- Calendar subscription in real calendar programs.

## Limits

- One company per installation. All users see the same board and can change everything.
- The service does not read documents attached to tenders, only the texts of the tender itself.
- A rule preview covers only tenders the service has already downloaded.
- The calendar shows one auction time per tender, the earliest one when lots have their own.
- Some tenders give no region. A rule with a region keeps them and says so, because a missed tender is worse.
- Word forms are Ukrainian. Russian and English words are found only by a rough stem or exact spelling.

## Licences

The code is under the [MIT licence](LICENSE). Three parts have their own terms:

- the Ukrainian dictionary in [`internal/morph/data`](internal/morph/data/README.md): Mozilla Public License 1.1, from
  the dict_uk project through LibreOffice;
- the Sofia Sans fonts in `internal/web/static`: [SIL Open Font License 1.1](internal/web/static/OFL.txt);
- tender texts in `testdata` and `eval` come from the open Prozorro API. Contacts and names of people were removed.
