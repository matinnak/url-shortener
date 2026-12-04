CREATE TABLE links (
    id              BIGSERIAL PRIMARY KEY,
    code            VARCHAR(32)  NOT NULL,
    original_url    TEXT         NOT NULL CHECK (LENGTH(original_url) <= 2048),
    is_custom       BOOLEAN      NOT NULL DEFAULT FALSE,
    click_count     BIGINT       NOT NULL DEFAULT 0,
    last_clicked_at TIMESTAMPTZ,
    expires_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT links_code_key UNIQUE (code)
);

-- Used by the background job that purges expired links
CREATE INDEX links_expires_at_idx ON links (expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE clicks (
    id         BIGSERIAL PRIMARY KEY,
    link_id    BIGINT      NOT NULL REFERENCES links (id) ON DELETE CASCADE,
    clicked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    referrer   TEXT,
    user_agent TEXT
);

-- Per-link analytics are always filtered by link and time range
CREATE INDEX clicks_link_id_clicked_at_idx ON clicks (link_id, clicked_at);
