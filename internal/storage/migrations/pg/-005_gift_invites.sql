-- Подарочные приглашения: партия, номер, состояние, получатель и момент
-- активации. Отдельная таблица сохраняет старые приглашения и их историю.
CREATE TABLE IF NOT EXISTS gift_invites (
    code              TEXT PRIMARY KEY,
    gift_batch        TEXT NOT NULL DEFAULT '',
    gift_number       INTEGER NOT NULL DEFAULT 0,
    gift_state        TEXT NOT NULL DEFAULT '',
    gift_recipient    BIGINT NOT NULL DEFAULT 0,
    gift_activated_at TEXT NOT NULL DEFAULT ''
)
