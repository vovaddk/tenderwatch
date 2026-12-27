-- People who work with the board.
CREATE TABLE users (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    login         text NOT NULL UNIQUE CHECK (login = lower(login) AND length(login) BETWEEN 2 AND 60),
    name          text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    pass_hash     text NOT NULL,
    lang          text NOT NULL DEFAULT 'uk' CHECK (lang IN ('uk', 'en')),
    -- SHA-256 of the secret in the calendar address. Calendars cannot log in.
    calendar_hash bytea UNIQUE,
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    expires_at timestamptz NOT NULL
);

-- The single row that remembers where reading of the change feed stopped.
CREATE TABLE feed_state (
    id          int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    cursor      text NOT NULL,
    started_at  timestamptz NOT NULL,           -- the first run looked back to this moment
    feed_time   timestamptz,                    -- time of the newest change seen
    caught_up_at timestamptz,                   -- last time the feed had nothing new
    updated_at  timestamptz NOT NULL,
    error       text,
    error_at    timestamptz
);

-- Tenders whose current version still has to be downloaded.
CREATE TABLE fetch_queue (
    tender_id    text PRIMARY KEY,
    modified     timestamptz NOT NULL,          -- newest version announced by the feed
    next_try_at  timestamptz NOT NULL,
    leased_until timestamptz,
    lease        bigint NOT NULL DEFAULT 0,     -- grows with every lease, so a late worker is recognised
    attempts     int NOT NULL DEFAULT 0,
    misses       int NOT NULL DEFAULT 0,        -- answers older than the feed, or "no such tender"
    error        text
);
CREATE INDEX fetch_queue_ready ON fetch_queue (next_try_at);

CREATE TABLE tenders (
    id            text PRIMARY KEY,
    number        text NOT NULL,
    status        text NOT NULL,
    method        text NOT NULL,
    tender_start  timestamptz,
    tender_end    timestamptz,
    modified      timestamptz NOT NULL,
    first_seen_at timestamptz NOT NULL,
    doc           jsonb NOT NULL,
    keys          text[] NOT NULL,              -- dictionary forms of all words
    cpv           text[] NOT NULL,
    index_version int NOT NULL
);
CREATE INDEX tenders_keys ON tenders USING gin (keys);
CREATE INDEX tenders_open ON tenders (tender_end) WHERE status IN ('active.enquiries', 'active.tendering');
CREATE INDEX tenders_start ON tenders (tender_start);
CREATE INDEX tenders_index_version ON tenders (index_version);

CREATE TABLE changes (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tender_id text NOT NULL REFERENCES tenders ON DELETE CASCADE,
    modified  timestamptz NOT NULL,             -- version that brought the change
    ordinal   int NOT NULL,
    important boolean NOT NULL,
    data      jsonb NOT NULL,
    UNIQUE (tender_id, modified, ordinal)
);

CREATE TABLE channels (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name         text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    owner_id     bigint REFERENCES users ON DELETE SET NULL, -- set for a personal chat
    chat_id      bigint,                        -- empty until the chat is linked
    link_hash    bytea UNIQUE,                  -- SHA-256 of the one-time linking code
    link_until   timestamptz,
    lang         text NOT NULL DEFAULT 'uk' CHECK (lang IN ('uk', 'en')),
    mode         text NOT NULL DEFAULT 'instant' CHECK (mode IN ('instant', 'digest')),
    digest_at    int NOT NULL DEFAULT 540 CHECK (digest_at BETWEEN 0 AND 1439),  -- minutes after midnight
    quiet_from   int NOT NULL DEFAULT 1320 CHECK (quiet_from BETWEEN 0 AND 1439),
    quiet_to     int NOT NULL DEFAULT 480 CHECK (quiet_to BETWEEN 0 AND 1439),   -- equal to quiet_from: no quiet hours
    reminders    int[] NOT NULL DEFAULT '{4320,1440,180}',                       -- minutes before the deadline
    follow       text NOT NULL DEFAULT 'taken' CHECK (follow IN ('taken', 'all')),
    on_unknown   text NOT NULL DEFAULT 'hold' CHECK (on_unknown IN ('hold', 'resend')),
    enabled      boolean NOT NULL DEFAULT true,
    error        text,                          -- why Telegram refuses this chat
    next_send_at timestamptz NOT NULL DEFAULT '-infinity',
    fail_streak  int NOT NULL DEFAULT 0
);

CREATE TABLE rules (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    spec       jsonb NOT NULL,
    version    int NOT NULL DEFAULT 1,
    active     boolean NOT NULL DEFAULT true,
    created_by bigint REFERENCES users ON DELETE SET NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz                      -- hidden, but tenders in work still report to its channels
);

CREATE TABLE rule_channels (
    rule_id    bigint NOT NULL REFERENCES rules ON DELETE CASCADE,
    channel_id bigint NOT NULL REFERENCES channels ON DELETE CASCADE,
    PRIMARY KEY (rule_id, channel_id)
);

-- Why a tender is on the board.
CREATE TABLE matches (
    tender_id  text NOT NULL REFERENCES tenders ON DELETE CASCADE,
    rule_id    bigint NOT NULL REFERENCES rules ON DELETE CASCADE,
    result     jsonb NOT NULL,
    current    boolean NOT NULL,                -- false: the tender or the rule changed and they no longer fit
    matched_at timestamptz NOT NULL,
    PRIMARY KEY (tender_id, rule_id)
);
CREATE INDEX matches_rule ON matches (rule_id);

CREATE TABLE board (
    tender_id   text PRIMARY KEY REFERENCES tenders ON DELETE CASCADE,
    state       text NOT NULL DEFAULT 'new' CHECK (state IN ('new', 'taken', 'dismissed')),
    assignee_id bigint REFERENCES users ON DELETE SET NULL,
    version     int NOT NULL DEFAULT 1,         -- two people deciding at once must notice each other
    state_at    timestamptz NOT NULL,
    CHECK (state = 'taken' OR assignee_id IS NULL)
);
CREATE INDEX board_state ON board (state);

CREATE TABLE board_log (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tender_id text NOT NULL REFERENCES tenders ON DELETE CASCADE,
    user_id   bigint REFERENCES users ON DELETE SET NULL,
    channel_id bigint REFERENCES channels ON DELETE SET NULL, -- decided by a button in Telegram
    action    text NOT NULL CHECK (action IN ('new', 'taken', 'dismissed', 'assigned', 'note')),
    detail    text NOT NULL DEFAULT '',         -- the note, or the new assignee's name
    at        timestamptz NOT NULL
);
CREATE INDEX board_log_tender ON board_log (tender_id, id);

-- Everything that was or will be sent. (channel_id, event_key) is what makes one
-- event one message: a repeated attempt to announce it inserts nothing.
CREATE TABLE notifications (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    channel_id bigint NOT NULL REFERENCES channels ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('match', 'change', 'reminder', 'digest', 'test')),
    event_key  text NOT NULL,
    tender_id  text REFERENCES tenders ON DELETE CASCADE,
    payload    jsonb NOT NULL DEFAULT '{}',
    delivery   text NOT NULL CHECK (delivery IN ('single', 'digest')),
    due_at     timestamptz NOT NULL,
    created_at timestamptz NOT NULL,
    state      text NOT NULL DEFAULT 'pending'
               CHECK (state IN ('pending', 'bundled', 'sending', 'sent', 'unknown', 'failed', 'dropped')),
    digest_id  bigint REFERENCES notifications ON DELETE SET NULL,
    attempt    int NOT NULL DEFAULT 0,
    doubts     int NOT NULL DEFAULT 0,          -- attempts that ended without a clear answer
    sending_at timestamptz,
    settled_at timestamptz,
    message_id bigint,
    body       text,                            -- exactly what was handed to Telegram
    error      text,
    flagged_by bigint REFERENCES notifications ON DELETE SET NULL, -- later message that mentioned the doubt
    UNIQUE (channel_id, event_key)
);
CREATE INDEX notifications_waiting ON notifications (channel_id, due_at) WHERE state IN ('pending', 'sending');
CREATE INDEX notifications_doubtful ON notifications (channel_id) WHERE state = 'unknown';
CREATE INDEX notifications_tender ON notifications (tender_id);
CREATE INDEX notifications_digest ON notifications (digest_id);

CREATE TABLE telegram_state (
    id          int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    next_update bigint NOT NULL DEFAULT 0,
    update_at   timestamptz,                    -- when the last update came
    error       text,
    error_at    timestamptz
);
INSERT INTO telegram_state DEFAULT VALUES;
