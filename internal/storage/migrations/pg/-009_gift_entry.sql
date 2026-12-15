-- Аккаунт пришёл в веб по ссылке подарка: до активации у него нет полного
-- Доступа, но открыт ограниченный путь входа и подтверждения почты.
ALTER TABLE users ADD COLUMN IF NOT EXISTS gift_entry INTEGER NOT NULL DEFAULT 0;
