-- Стартовое значение счётчика — максимальный номер уже сохранённых подарков
-- (0 в новой базе). Повторный запуск не сбрасывает счётчик.
INSERT INTO gift_counters (id, last_number)
SELECT 1, COALESCE(MAX(gift_number), 0)
FROM gift_invites
WHERE NOT EXISTS (SELECT 1 FROM gift_counters WHERE id = 1)
