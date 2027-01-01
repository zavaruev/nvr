package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// RecognitionRepo — справочники известных лиц и автомобильных номеров.
//
// Эти списки нужны, чтобы отличать «своих» от посторонних: событие
// сопоставляется со справочником, и результат попадает в detection_events.
type RecognitionRepo struct {
	db *pgxpool.Pool
}

func NewRecognitionRepo(db *pgxpool.Pool) *RecognitionRepo {
	return &RecognitionRepo{db: db}
}

// ErrNotFound возвращается, когда запись справочника не найдена.
var ErrNotFound = errors.New("запись не найдена")

// --- Лица ---

// faceSelect — чтение записи справочника лиц вместе с именем привязанного
// пользователя.
//
// Тот же приём, что у номеров (plateSelect): имя берём JOIN-ом, чтобы
// переименование учётной записи было видно сразу, а не оставалось старым.
// Пользователь необязателен, поэтому LEFT JOIN.
const faceSelect = `
	SELECT f.id, f.name, f.note, COALESCE(f.photo_path,''), f.is_blocked, f.enabled,
	       COALESCE(f.honorific,''), COALESCE(f.telegram_chat_ids,''),
	       COALESCE(f.tts_voice,''),
	       f.created_at, f.updated_at, f.embedding IS NOT NULL,
	       f.user_id, COALESCE(u.username,'')
	FROM known_faces f
	LEFT JOIN users u ON u.id = f.user_id`

// scanFace разбирает строку, прочитанную запросом faceSelect.
func scanFace(row rowScanner) (domain.KnownFace, error) {
	var f domain.KnownFace
	err := row.Scan(&f.ID, &f.Name, &f.Note, &f.PhotoPath, &f.IsBlocked, &f.Enabled,
		&f.Honorific, &f.TelegramChatIDs, &f.TTSVoice,
		&f.CreatedAt, &f.UpdatedAt, &f.HasEmbedding, &f.UserID, &f.UserName)
	return f, err
}

// ListFaces возвращает справочник лиц. withDisabled управляет показом
// отключённых записей — по умолчанию они скрыты.
func (r *RecognitionRepo) ListFaces(ctx context.Context, withDisabled bool) ([]domain.KnownFace, error) {
	q := faceSelect
	if !withDisabled {
		q += ` WHERE f.enabled = true`
	}
	q += ` ORDER BY f.name`

	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list faces: %w", err)
	}
	defer rows.Close()

	out := make([]domain.KnownFace, 0)
	for rows.Next() {
		f, err := scanFace(rows)
		if err != nil {
			return nil, fmt.Errorf("scan face: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFaceByName ищет человека по имени без учёта регистра.
//
// Нужен совместимому /enroll: внешние сервисы присылают имя, а не UUID,
// и повторный enroll того же человека не должен заводить вторую карточку.
func (r *RecognitionRepo) GetFaceByName(ctx context.Context, name string) (*domain.KnownFace, error) {
	f, err := scanFace(r.db.QueryRow(ctx, faceSelect+`
		WHERE lower(f.name) = lower($1)
		ORDER BY f.created_at LIMIT 1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get face by name: %w", err)
	}
	return &f, nil
}

// GetFace возвращает одну запись справочника лиц.
func (r *RecognitionRepo) GetFace(ctx context.Context, id uuid.UUID) (*domain.KnownFace, error) {
	f, err := scanFace(r.db.QueryRow(ctx, faceSelect+` WHERE f.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get face: %w", err)
	}
	return &f, nil
}

// CreateFace добавляет лицо в справочник.
func (r *RecognitionRepo) CreateFace(ctx context.Context, f *domain.KnownFace, embedding []float32) error {
	return r.db.QueryRow(ctx, `
		INSERT INTO known_faces
		    (name, note, photo_path, embedding, is_blocked, enabled,
		     honorific, telegram_chat_ids, tts_voice, user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, created_at, updated_at`,
		f.Name, f.Note, nullIfEmpty(f.PhotoPath), embeddingToFloats(embedding),
		f.IsBlocked, true, f.Honorific, f.TelegramChatIDs, f.TTSVoice, f.UserID,
	).Scan(&f.ID, &f.CreatedAt, &f.UpdatedAt)
}

// UpdateFace обновляет поля записи справочника. nil означает «не менять».
func (r *RecognitionRepo) UpdateFace(ctx context.Context, id uuid.UUID, req domain.UpdateKnownFaceRequest) error {
	sets := []string{}
	args := []any{}
	i := 1

	add := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, val)
		i++
	}

	if req.Name != nil {
		add("name", *req.Name)
	}
	if req.Note != nil {
		add("note", *req.Note)
	}
	if req.IsBlocked != nil {
		add("is_blocked", *req.IsBlocked)
	}
	if req.Honorific != nil {
		add("honorific", *req.Honorific)
	}
	if req.TelegramChatIDs != nil {
		add("telegram_chat_ids", *req.TelegramChatIDs)
	}
	if req.TTSVoice != nil {
		add("tts_voice", *req.TTSVoice)
	}
	if req.Enabled != nil {
		add("enabled", *req.Enabled)
	}
	if req.Embedding != nil {
		add("embedding", embeddingToFloats(req.Embedding))
	}
	// Пустая строка — отвязать лицо от пользователя (в базу пишем NULL),
	// «не прислали поле» уже отсеяно указателем. Точно так же у номеров.
	if req.UserID != nil {
		raw := strings.TrimSpace(*req.UserID)
		if raw == "" {
			add("user_id", nil)
		} else {
			uid, err := uuid.Parse(raw)
			if err != nil {
				return fmt.Errorf("неверный идентификатор пользователя")
			}
			add("user_id", uid)
		}
	}

	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = now()")
	args = append(args, id)

	q := fmt.Sprintf("UPDATE known_faces SET %s WHERE id = $%d",
		strings.Join(sets, ", "), i)
	tag, err := r.db.Exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("update face: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MergeFaces переносит события дублей на основную запись и удаляет дубли.
//
// Один человек, названный дважды, — это две записи в справочнике и события,
// разложенные по ним. После объединения у всех событий дублей появляется
// matched_id основной записи: в архиве и в поиске имя остаётся одним, а
// «где видели» находит кадры по вектору основной записи.
func (r *RecognitionRepo) MergeFaces(ctx context.Context, target uuid.UUID,
	name string, sources []uuid.UUID) (int64, error) {
	if len(sources) == 0 {
		return 0, nil
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("merge faces: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE detection_events
		SET matched_id = $1, matched_name = $2, match_type = 'known'
		WHERE matched_id = ANY($3)`, target, name, sources)
	if err != nil {
		return 0, fmt.Errorf("merge faces events: %w", err)
	}

	// Сэмплы дублей переносим на основную карточку ДО удаления: у face_samples
	// внешний ключ ON DELETE CASCADE, и без этого весь датасет объединяемых
	// людей молча исчезал бы вместе со строками справочника.
	if _, err := tx.Exec(ctx,
		`UPDATE face_samples SET face_id = $1 WHERE face_id = ANY($2)`,
		target, sources); err != nil {
		return 0, fmt.Errorf("merge faces samples: %w", err)
	}
	// Привязка к пользователю переезжает на основную запись, если у неё
	// своей нет: привязать могли дубль, а после объединения сценарий
	// «пришла Катя» должен продолжать срабатывать.
	if _, err := tx.Exec(ctx, `
		UPDATE known_faces t
		SET user_id = s.user_id, updated_at = now()
		FROM known_faces s
		WHERE t.id = $1 AND s.id = ANY($2)
		  AND t.user_id IS NULL AND s.user_id IS NOT NULL`,
		target, sources); err != nil {
		return 0, fmt.Errorf("merge faces user: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM known_faces WHERE id = ANY($1)`, sources); err != nil {
		return 0, fmt.Errorf("merge faces delete: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("merge faces commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

// MergePlates переносит события дублей на основную запись и удаляет дубли.
//
// Дубли номеров появляются иначе, чем у лиц: один и тот же автомобиль
// заносят дважды с разным написанием (латиница и кириллица, лишний пробел),
// либо два разных номера оказываются одним и тем же по ошибке распознавания.
// Объединение делает то же, что и для лиц: события переезжают на основную
// запись с её подписью, лишние строки удаляются.
func (r *RecognitionRepo) MergePlates(ctx context.Context, target uuid.UUID,
	name string, sources []uuid.UUID) (int64, error) {
	if len(sources) == 0 {
		return 0, nil
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("merge plates: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE detection_events
		SET matched_id = $1, matched_name = $2
		WHERE matched_id = ANY($3)`, target, name, sources)
	if err != nil {
		return 0, fmt.Errorf("merge plates events: %w", err)
	}

	// То же, что у лиц: привязка дубля к пользователю не должна
	// потеряться при объединении.
	if _, err := tx.Exec(ctx, `
		UPDATE known_plates t
		SET user_id = s.user_id, updated_at = now()
		FROM known_plates s
		WHERE t.id = $1 AND s.id = ANY($2)
		  AND t.user_id IS NULL AND s.user_id IS NOT NULL`,
		target, sources); err != nil {
		return 0, fmt.Errorf("merge plates user: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM known_plates WHERE id = ANY($1)`, sources); err != nil {
		return 0, fmt.Errorf("merge plates delete: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("merge plates commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

// UpdateFacePhoto сохраняет путь к эталонному снимку лица.
func (r *RecognitionRepo) UpdateFacePhoto(ctx context.Context, id uuid.UUID, photoPath string) error {
	tag, err := r.db.Exec(ctx,
		`UPDATE known_faces SET photo_path = $1, updated_at = now() WHERE id = $2`,
		photoPath, id)
	if err != nil {
		return fmt.Errorf("update face photo: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFace удаляет лицо из справочника.
func (r *RecognitionRepo) DeleteFace(ctx context.Context, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `DELETE FROM known_faces WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete face: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// FaceEmbeddings возвращает эмбеддинги активных лиц и их имена.
// Используется детектором для сравнения при распознавании.
func (r *RecognitionRepo) FaceEmbeddings(ctx context.Context) (map[string][]float32, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id::text, name, embedding
		FROM known_faces
		WHERE enabled = true AND embedding IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("load face embeddings: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]float32)
	for rows.Next() {
		var id, name string
		var emb []float32
		if err := rows.Scan(&id, &name, &emb); err != nil {
			return nil, fmt.Errorf("scan embedding: %w", err)
		}
		out[id] = emb
	}
	return out, rows.Err()
}

// --- Номера ---

// plateSelect — чтение записи справочника номеров вместе с именем
// привязанного пользователя.
//
// Имя берём JOIN-ом, а не храним рядом со ссылкой: учётную запись могут
// переименовать, а показывать в интерфейсе нужно новое имя. Пользователь
// необязателен, поэтому LEFT JOIN.
const plateSelect = `
	SELECT k.id, k.plate, k.plate_norm, k.owner, k.note,
	       COALESCE(k.photo_path,''), k.is_blocked, k.enabled,
	       k.created_at, k.updated_at, k.user_id, COALESCE(u.username,'')
	FROM known_plates k
	LEFT JOIN users u ON u.id = k.user_id`

// scanPlate разбирает строку, прочитанную запросом plateSelect.
// rowScanner (умение Scan) объявлен в user_repo.go — общий для пакета.
func scanPlate(row rowScanner) (domain.KnownPlate, error) {
	var p domain.KnownPlate
	err := row.Scan(&p.ID, &p.Plate, &p.PlateNorm, &p.Owner, &p.Note,
		&p.PhotoPath, &p.IsBlocked, &p.Enabled, &p.CreatedAt, &p.UpdatedAt,
		&p.UserID, &p.UserName)
	return p, err
}

// ListPlates возвращает справочник номеров.
func (r *RecognitionRepo) ListPlates(ctx context.Context, withDisabled bool) ([]domain.KnownPlate, error) {
	q := plateSelect
	if !withDisabled {
		q += ` WHERE k.enabled = true`
	}
	q += ` ORDER BY k.plate`

	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list plates: %w", err)
	}
	defer rows.Close()

	out := make([]domain.KnownPlate, 0)
	for rows.Next() {
		p, err := scanPlate(rows)
		if err != nil {
			return nil, fmt.Errorf("scan plate: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPlate возвращает одну запись справочника номеров.
func (r *RecognitionRepo) GetPlate(ctx context.Context, id uuid.UUID) (*domain.KnownPlate, error) {
	p, err := scanPlate(r.db.QueryRow(ctx, plateSelect+` WHERE k.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get plate: %w", err)
	}
	return &p, nil
}

// UserExists сообщает, есть ли на сервере такая учётная запись.
//
// Проверяем до записи, а не ловим нарушение внешнего ключа: сообщение
// PostgreSQL оператору ничего не объясняет, а «пользователь не найден» —
// объясняет.
func (r *RecognitionRepo) UserExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).
		Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check user: %w", err)
	}
	return exists, nil
}

// CreatePlate добавляет номер в справочник.
// Номер нормализуется автоматически — сравнивать будем по нормализованному виду.
func (r *RecognitionRepo) CreatePlate(ctx context.Context, p *domain.KnownPlate) error {
	p.PlateNorm = NormalizePlate(p.Plate)
	// В базе запись создаётся включённой; в ответе это должно быть видно,
	// иначе интерфейс покажет только что добавленный номер выключенным.
	p.Enabled = true
	return r.db.QueryRow(ctx, `
		INSERT INTO known_plates (plate, plate_norm, owner, note, photo_path,
		                          is_blocked, enabled, user_id)
		VALUES ($1, $2, $3, $4, $5, $6, true, $7)
		RETURNING id, created_at, updated_at`,
		p.Plate, p.PlateNorm, p.Owner, p.Note, nullIfEmpty(p.PhotoPath), p.IsBlocked,
		p.UserID,
	).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
}

// UpdatePlate обновляет запись справочника номеров.
func (r *RecognitionRepo) UpdatePlate(ctx context.Context, id uuid.UUID, req domain.UpdateKnownPlateRequest) error {
	sets := []string{}
	args := []any{}
	i := 1

	add := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, val)
		i++
	}

	// Номер меняем вместе с нормализованной формой, иначе поиск развалится.
	if req.Plate != nil {
		add("plate", *req.Plate)
		add("plate_norm", NormalizePlate(*req.Plate))
	}
	if req.Owner != nil {
		add("owner", *req.Owner)
	}
	if req.Note != nil {
		add("note", *req.Note)
	}
	if req.IsBlocked != nil {
		add("is_blocked", *req.IsBlocked)
	}
	if req.Enabled != nil {
		add("enabled", *req.Enabled)
	}
	// Пустая строка — отвязать номер от пользователя, значит в базу пишем
	// NULL: пустого uuid не бывает, а «не прислали поле» уже отсеяно
	// указателем.
	if req.UserID != nil {
		raw := strings.TrimSpace(*req.UserID)
		if raw == "" {
			add("user_id", nil)
		} else {
			uid, err := uuid.Parse(raw)
			if err != nil {
				return fmt.Errorf("неверный идентификатор пользователя")
			}
			add("user_id", uid)
		}
	}

	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = now()")
	args = append(args, id)

	q := fmt.Sprintf("UPDATE known_plates SET %s WHERE id = $%d",
		strings.Join(sets, ", "), i)
	tag, err := r.db.Exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("update plate: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdatePlatePhoto сохраняет путь к снимку автомобиля.
func (r *RecognitionRepo) UpdatePlatePhoto(ctx context.Context, id uuid.UUID, photoPath string) error {
	tag, err := r.db.Exec(ctx,
		`UPDATE known_plates SET photo_path = $1, updated_at = now() WHERE id = $2`,
		photoPath, id)
	if err != nil {
		return fmt.Errorf("update plate photo: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePlate удаляет номер из справочника.
func (r *RecognitionRepo) DeletePlate(ctx context.Context, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `DELETE FROM known_plates WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete plate: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// FindPlate ищет номер в справочнике по нормализованному виду.
// Возвращает nil, если совпадений нет — это не ошибка.
func (r *RecognitionRepo) FindPlate(ctx context.Context, plate string) (*domain.KnownPlate, error) {
	p, err := scanPlate(r.db.QueryRow(ctx,
		plateSelect+` WHERE k.plate_norm = $1 AND k.enabled = true`,
		NormalizePlate(plate)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find plate: %w", err)
	}
	return &p, nil
}

// Counts возвращает размеры справочников — для сводки в интерфейсе.
func (r *RecognitionRepo) Counts(ctx context.Context) (faces int, plates int, err error) {
	err = r.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM known_faces WHERE enabled = true),
		       (SELECT count(*) FROM known_plates WHERE enabled = true)`,
	).Scan(&faces, &plates)
	return faces, plates, err
}

// --- Настройки распознавания ---

// GetRecognitionSettings читает настройки распознавания из server_settings.
// Отсутствующие ключи дают значения по умолчанию (распознавание выключено).
func (r *RecognitionRepo) GetRecognitionSettings(ctx context.Context) (*domain.RecognitionSettings, error) {
	out := &domain.RecognitionSettings{
		Faces: domain.FaceRecognitionSettings{Threshold: 0.45, SnapshotUnknown: true, AlertBlocked: true},
		// Атрибуты машины принимаем по умолчанию: движок сам решает, что
		// публиковать (гейт марки — его PLATE_MM2_THRESHOLD), а сервер
		// хранит то, что пришло. Выключается на странице распознавания,
		// если оператор не хочет ошибочных марок в журнале.
		Plates: domain.PlateRecognitionSettings{Threshold: 0.75, Region: "ru", SnapshotUnknown: true, AlertBlocked: true,
			VehicleAttributes: true},
		// Голос: включён по умолчанию — если эталонов нет, сравнение всё равно
		// не найдёт совпадения. Порог 0.5 — середина между «один голос» и
		// «разные голоса» по замеру на синтезе (см. VoiceRecognitionSettings).
		Voices: domain.VoiceRecognitionSettings{Enabled: true, Threshold: 0.6},
	}

	rows, err := r.db.Query(ctx, `
		SELECT key, value FROM server_settings
		WHERE key IN ('face_recognition', 'plate_recognition', 'voice_recognition')`)
	if err != nil {
		return nil, fmt.Errorf("get recognition settings: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, fmt.Errorf("scan recognition settings: %w", err)
		}
		switch key {
		case "face_recognition":
			if err := decodeJSON(raw, &out.Faces); err != nil {
				return nil, err
			}
		case "plate_recognition":
			if err := decodeJSON(raw, &out.Plates); err != nil {
				return nil, err
			}
		case "voice_recognition":
			if err := decodeJSON(raw, &out.Voices); err != nil {
				return nil, err
			}
		}
	}
	return out, rows.Err()
}

// UpdateRecognitionSettings сохраняет настройки распознавания.
func (r *RecognitionRepo) UpdateRecognitionSettings(ctx context.Context, req domain.UpdateRecognitionSettingsRequest) (*domain.RecognitionSettings, error) {
	cur, err := r.GetRecognitionSettings(ctx)
	if err != nil {
		return nil, err
	}

	// Дополняем текущие значения переданными полями: в запросе клиент
	// обычно присылает только изменённую часть.
	if req.Faces != nil {
		cur.Faces = *req.Faces
	}
	if req.Plates != nil {
		cur.Plates = *req.Plates
	}
	if req.Voices != nil {
		cur.Voices = *req.Voices
	}

	for key, val := range map[string]any{
		"face_recognition":  cur.Faces,
		"plate_recognition": cur.Plates,
		"voice_recognition": cur.Voices,
	} {
		if _, err := r.db.Exec(ctx, `
			INSERT INTO server_settings (key, value, updated_at)
			VALUES ($1, $2, now())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
			key, val); err != nil {
			return nil, fmt.Errorf("save %s: %w", key, err)
		}
	}
	return cur, nil
}

// NormalizePlate приводит номер к виду, пригодному для сравнения:
// только буквы и цифры, верхний регистр.
//
// OCR и человек вводят номера по-разному («А 123 ВС-77», «а123вс77»),
// поэтому сравнение идёт по этой форме.
func NormalizePlate(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		switch {
		case r >= 'А' && r <= 'Я', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// embeddingToFloats превращает эмбеддинг в значение для колонки REAL[].
// nil означает «биометрия не задана» — в БД попадёт NULL.
func embeddingToFloats(emb []float32) any {
	if len(emb) == 0 {
		return nil
	}
	out := make([]float64, len(emb))
	for i, v := range emb {
		out[i] = float64(v)
	}
	return out
}

// nullIfEmpty возвращает nil для пустой строки: в БД попадёт NULL,
// а не пустая строка. Так проще отличать «файла нет» от «файл есть».
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// decodeJSON разбирает JSONB-значение настройки в структуру.
// Пустое значение считается «настройка не задана» и не является ошибкой.
func decodeJSON(raw []byte, out any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}
