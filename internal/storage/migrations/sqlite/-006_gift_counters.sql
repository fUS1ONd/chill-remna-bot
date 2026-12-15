-- Сквозной счётчик номеров подарочных приглашений: растёт в транзакции
-- выпуска партии и не сбрасывается между партиями.
CREATE TABLE IF NOT EXISTS gift_counters (
    id          INTEGER PRIMARY KEY,
    last_number BIGINT NOT NULL DEFAULT 0
)
