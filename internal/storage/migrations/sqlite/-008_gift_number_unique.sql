-- Положительные номера подарков уникальны на уровне базы; 0 у старых
-- служебных строк не ограничивается.
CREATE UNIQUE INDEX IF NOT EXISTS gift_invites_number_uniq
ON gift_invites (gift_number) WHERE gift_number > 0
