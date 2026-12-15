-- Стартовое значение счётчика — максимальный номер уже сохранённых подарков
-- (0 в новой базе). Повторный прогон при существующей строке ничего не меняет.
INSERT INTO gift_counters (id, last_number)
VALUES (1, (SELECT COALESCE(MAX(gift_number), 0) FROM gift_invites))
ON CONFLICT (id) DO NOTHING
