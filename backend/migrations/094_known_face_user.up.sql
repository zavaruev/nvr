-- Привязка лица из справочника к пользователю сервера.
--
-- Раньше связь человека с учётной записью была только у номеров
-- (known_plates.user_id): у лиц такой связи не было, и сценарий не мог
-- спросить «пришла Катя» по лицу, не перечисляя имена в условиях. Ссылка
-- на users даёт эту связь — по ней работают и условие «Пользователи», и
-- подстановка {user} в фразе и тексте уведомления.
--
-- ON DELETE SET NULL: удаление пользователя не должно уносить лицо из
-- справочника — узнавать этого человека в архиве всё равно нужно.
ALTER TABLE known_faces
    ADD COLUMN IF NOT EXISTS user_id uuid REFERENCES users(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_known_faces_user
    ON known_faces (user_id) WHERE user_id IS NOT NULL;

COMMENT ON COLUMN known_faces.user_id IS
    'Пользователь сервера, которому принадлежит лицо; пусто — не привязано';
