ALTER TABLE news_articles
    ADD COLUMN category text NOT NULL DEFAULT 'Other',
    ADD COLUMN severity text NOT NULL DEFAULT 'Unknown'
        CHECK (severity IN ('Unknown','Low','Moderate','High','Critical'));
ALTER TABLE news_history
    ADD COLUMN category text NOT NULL DEFAULT 'Other',
    ADD COLUMN severity text NOT NULL DEFAULT 'Unknown'
        CHECK (severity IN ('Unknown','Low','Moderate','High','Critical'));
CREATE INDEX news_last_seen ON news_articles(last_seen DESC);
