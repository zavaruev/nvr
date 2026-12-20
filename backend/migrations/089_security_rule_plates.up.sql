-- Сценарии по распознанным автономерам в правилах охраны.
--
-- Правило охраны уже умеет «условие → действие». Нужно добавить к нему
-- условие по номеру (номера/маски) и возможность работать в снятой охране:
-- открытие ворот по своему номеру — это сценарий, а не реакция на тревогу.
--
-- plate_patterns — список номеров или шаблонов со «*» (А123ВС77, А123*).
-- Пусто — условие по номеру не задано, правило реагирует как раньше.
-- plate_cooldown_sec — пауза по номеру: один проезд даёт несколько чтений,
-- и открывать ворота на каждое чтение нельзя.
-- any_mode — выполнять правило в любом режиме охраны, включая снятый.
ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS plate_patterns text[] NOT NULL DEFAULT '{}';

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS plate_cooldown_sec integer NOT NULL DEFAULT 0;

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS any_mode boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN security_rules.plate_patterns IS
    'Номера или шаблоны со «*» для условия по номеру; пусто — условие не задано';
COMMENT ON COLUMN security_rules.plate_cooldown_sec IS
    'Пауза по номеру (сек): одно распознавание не должно давать несколько действий';
COMMENT ON COLUMN security_rules.any_mode IS
    'Правило работает в любом режиме охраны, включая «снято с охраны»';
