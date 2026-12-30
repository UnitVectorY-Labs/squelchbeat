CREATE TABLE news_queue (
    turn_id bigint PRIMARY KEY REFERENCES call_turns(id) ON DELETE CASCADE
);
CREATE TABLE news_articles (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    posted timestamptz NOT NULL DEFAULT now(),
    updated timestamptz NOT NULL DEFAULT now(),
    last_seen timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL CHECK (status IN ('Active','Closed','Inactive')),
    headline text NOT NULL,
    summary text NOT NULL
);
CREATE INDEX news_recent ON news_articles(updated DESC, id DESC);
CREATE TABLE news_history (
    article_id bigint NOT NULL REFERENCES news_articles ON DELETE CASCADE,
    updated timestamptz NOT NULL,
    status text NOT NULL,
    headline text NOT NULL,
    summary text NOT NULL,
    PRIMARY KEY(article_id, updated)
);
CREATE TABLE news_sources (
    article_id bigint NOT NULL REFERENCES news_articles ON DELETE CASCADE,
    turn_id bigint NOT NULL REFERENCES call_turns ON DELETE CASCADE,
    PRIMARY KEY(article_id,turn_id)
);
CREATE INDEX news_turn ON news_sources(turn_id);
