-- Store cash in whole cents and invoices in whole units. BIGINT keeps both
-- exact and matches the contract's upper limit on cents.

CREATE SEQUENCE settlement_seq START 42;

CREATE TABLE opening_positions (
    owner text   NOT NULL,
    asset text   NOT NULL,
    units bigint NOT NULL CHECK (units >= 0),
    PRIMARY KEY (owner, asset)
);

CREATE TABLE instructions (
    id              text        PRIMARY KEY,
    institution     text        NOT NULL,
    idempotency_key text        NOT NULL,
    requester       text        NOT NULL,
    buyer           text        NOT NULL,
    seller          text        NOT NULL,
    invoice         text        NOT NULL,
    cash_cents      bigint      NOT NULL CHECK (cash_cents > 0),
    expires_at      timestamptz NOT NULL,
    terms_hash      bytea       NOT NULL UNIQUE CHECK (length(terms_hash) = 32),
    state           text        NOT NULL DEFAULT 'draft' CHECK (state IN
        ('draft','authorized','submitted','included','settled','checking','cancelled','failed')),
    reason          text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (institution, idempotency_key),
    CHECK (requester <> buyer AND requester <> seller AND buyer <> seller)
);

-- Approvals sign the terms. Rejections sign the cancellation.
CREATE TABLE decisions (
    instruction_id text        NOT NULL REFERENCES instructions,
    role           text        NOT NULL CHECK (role IN ('buyer','seller','approver','canceller')),
    actor          text        NOT NULL,
    decision       text        NOT NULL CHECK (decision IN ('approve','reject')),
    signature      bytea       NOT NULL CHECK (length(signature) = 65),
    decided_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (instruction_id, role),
    CHECK (role <> 'canceller' OR decision = 'reject')
);
CREATE UNIQUE INDEX one_rejection ON decisions (instruction_id) WHERE decision = 'reject';

CREATE TABLE outbox (
    instruction_id text    PRIMARY KEY REFERENCES instructions,
    action         text    NOT NULL DEFAULT 'settle' CHECK (action IN ('settle','cancel')),
    released       boolean NOT NULL DEFAULT false
);

-- Save the signed bytes before broadcast. A retry reuses the hash and nonce,
-- so the transaction can land only once.
CREATE TABLE attempts (
    instruction_id text        NOT NULL REFERENCES instructions,
    action         text        NOT NULL CHECK (action IN ('settle','cancel')),
    nonce          bigint      NOT NULL UNIQUE CHECK (nonce >= 0),
    tx_hash        bytea       NOT NULL UNIQUE CHECK (length(tx_hash) = 32),
    raw            bytea       NOT NULL,
    status         text        NOT NULL DEFAULT 'prepared' CHECK (status IN
        ('prepared','sent','included','final','reverted')),
    ok             boolean,
    block_hash     bytea,
    height         bigint,
    checked_at     timestamptz NOT NULL DEFAULT now(),
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (instruction_id, action)
);
CREATE INDEX attempts_open ON attempts (nonce) WHERE status IN ('prepared','sent','included');

CREATE TABLE history (
    seq            bigserial   PRIMARY KEY,
    instruction_id text        NOT NULL REFERENCES instructions,
    state          text        NOT NULL,
    note           text        NOT NULL,
    at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX history_instruction ON history (instruction_id, seq);

CREATE TABLE blocks (
    network       text        NOT NULL,
    hash          bytea       NOT NULL CHECK (length(hash) = 32),
    height        bigint      NOT NULL CHECK (height >= 0),
    parent        bytea       NOT NULL,
    time          timestamptz NOT NULL,
    status        text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','accepted','superseded')),
    superseded_at timestamptz,
    PRIMARY KEY (network, hash)
);
CREATE UNIQUE INDEX one_live_block_per_height ON blocks (network, height) WHERE status <> 'superseded';

-- Keep logs even when their blocks leave the canonical chain. A logged
-- amount can reach 2^256 - 1, so we need NUMERIC here.
CREATE TABLE events (
    network       text           NOT NULL,
    block_hash    bytea          NOT NULL,
    tx_hash       bytea          NOT NULL,
    log_index     bigint         NOT NULL,
    kind          text           NOT NULL CHECK (kind IN ('settled','cancelled')),
    settlement_id text           NOT NULL,
    terms_hash    bytea          NOT NULL,
    buyer         bytea,
    seller        bytea,
    invoice_id    numeric(78, 0),
    cash_cents    numeric(78, 0),
    PRIMARY KEY (network, block_hash, tx_hash, log_index),
    FOREIGN KEY (network, block_hash) REFERENCES blocks
);
CREATE INDEX events_settlement ON events (settlement_id);

CREATE TABLE journal_entries (
    settlement_id text        PRIMARY KEY REFERENCES instructions,
    network       text        NOT NULL,
    block_hash    bytea       NOT NULL,
    tx_hash       bytea       NOT NULL,
    log_index     bigint      NOT NULL,
    height        bigint      NOT NULL,
    posted_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (network, block_hash, tx_hash, log_index),
    FOREIGN KEY (network, block_hash, tx_hash, log_index) REFERENCES events
);

CREATE TABLE journal_lines (
    settlement_id text     NOT NULL REFERENCES journal_entries,
    line_no       smallint NOT NULL CHECK (line_no BETWEEN 1 AND 4),
    owner         text     NOT NULL,
    asset         text     NOT NULL,
    units         bigint   NOT NULL CHECK (units <> 0),
    PRIMARY KEY (settlement_id, line_no),
    UNIQUE (settlement_id, owner, asset)
);

-- An open row stops dispatch and posting until someone resolves it.
CREATE TABLE exceptions (
    id             bigserial   PRIMARY KEY,
    kind           text        NOT NULL,
    detail         text        NOT NULL,
    instruction_id text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    resolved_at    timestamptz
);

CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;

CREATE TRIGGER entries_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON journal_entries
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER lines_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON journal_lines
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER history_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON history
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER decisions_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON decisions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- Terms are frozen from the moment the instruction exists.
CREATE FUNCTION freeze_terms() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.id, OLD.institution, OLD.idempotency_key, OLD.requester, OLD.buyer, OLD.seller, OLD.invoice,
        OLD.cash_cents, OLD.expires_at, OLD.terms_hash)
       IS DISTINCT FROM
       (NEW.id, NEW.institution, NEW.idempotency_key, NEW.requester, NEW.buyer, NEW.seller, NEW.invoice,
        NEW.cash_cents, NEW.expires_at, NEW.terms_hash) THEN
        RAISE EXCEPTION 'terms of % are immutable', OLD.id;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER instructions_frozen BEFORE UPDATE ON instructions
    FOR EACH ROW EXECUTE FUNCTION freeze_terms();

CREATE FUNCTION check_decision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i instructions;
BEGIN
    SELECT * INTO i FROM instructions WHERE id = NEW.instruction_id;
    IF (NEW.role = 'buyer' AND NEW.actor <> i.buyer)
       OR (NEW.role = 'seller' AND NEW.actor <> i.seller)
       OR (NEW.role = 'approver' AND NEW.actor IN (i.requester, i.buyer, i.seller)) THEN
        RAISE EXCEPTION 'actor % cannot decide as % on %', NEW.actor, NEW.role, i.id;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER decisions_separated BEFORE INSERT ON decisions
    FOR EACH ROW EXECUTE FUNCTION check_decision();

-- At commit, check that the four lines balance separately for each of the
-- two assets and that an accepted block backs the entry.
CREATE FUNCTION check_journal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE n int; assets int; unbalanced int;
BEGIN
    SELECT count(*), count(DISTINCT asset) INTO n, assets
      FROM journal_lines WHERE settlement_id = NEW.settlement_id;
    SELECT count(*) INTO unbalanced FROM
        (SELECT 1 FROM journal_lines WHERE settlement_id = NEW.settlement_id
          GROUP BY asset HAVING sum(units) <> 0) x;
    IF n <> 4 OR assets <> 2 OR unbalanced <> 0 THEN
        RAISE EXCEPTION 'journal % has % lines, % assets, % unbalanced', NEW.settlement_id, n, assets, unbalanced;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM journal_entries e JOIN blocks b
                       ON b.network = e.network AND b.hash = e.block_hash AND b.height = e.height
                    WHERE e.settlement_id = NEW.settlement_id AND b.status = 'accepted') THEN
        RAISE EXCEPTION 'journal % has no accepted block', NEW.settlement_id;
    END IF;
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entry_balanced AFTER INSERT ON journal_entries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_journal();
CREATE CONSTRAINT TRIGGER lines_balanced AFTER INSERT ON journal_lines
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_journal();
