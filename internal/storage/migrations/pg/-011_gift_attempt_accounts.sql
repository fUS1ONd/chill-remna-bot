-- Занятые попыткой аккаунты получателя (текущий и связанные): уникальность
-- account_id сериализует параллельные выдачи разным подаркам одному человеку.
CREATE TABLE IF NOT EXISTS gift_attempt_accounts (
    account_id BIGINT PRIMARY KEY,
    code       TEXT NOT NULL DEFAULT ''
);
