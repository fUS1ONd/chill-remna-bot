-- Попытка активации подарка до обращения к панели: активная попытка
-- исключает вторую выдачу по подарку и по аккаунту, а неясный исход ждёт
-- сверки. Аккаунты получателя (текущий и связанные) хранятся отдельно,
-- чтобы их уникальность сериализовала параллельные попытки в обеих СУБД.
CREATE TABLE IF NOT EXISTS gift_attempts (
    code           TEXT PRIMARY KEY,
    tg_id          BIGINT NOT NULL DEFAULT 0,
    state          TEXT NOT NULL DEFAULT '',
    planned_expire TEXT NOT NULL DEFAULT '',
    activated_at   TEXT NOT NULL DEFAULT '',
    started_at     TEXT NOT NULL DEFAULT '',
    updated_at     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS gift_attempt_accounts (
    account_id BIGINT PRIMARY KEY,
    code       TEXT NOT NULL DEFAULT ''
);
