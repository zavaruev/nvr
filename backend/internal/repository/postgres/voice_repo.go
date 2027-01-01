package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nvr/backend/internal/domain"
)

// Голосовые отпечатки: эталоны голосов и сравнение с ними.
//
// Устроено по образцу справочника лиц: список с именем владельца (JOIN по
// users, чтобы переименование учётной записи было видно сразу), отдельная
// выдача векторов для сравнения и запись эталона из события речи.

// voiceSelect — список голосовых отпечатков с именем привязанного
// пользователя. Вектор сюда не входит: он нужен только сравнению, а
// списку — нет.
const voiceSelect = `
	SELECT v.id, v.name, v.user_id, COALESCE(u.username, ''),
	       v.model, v.enabled, v.created_at, v.updated_at
	FROM voice_prints v
	LEFT JOIN users u ON u.id = v.user_id`

func scanVoice(row rowScanner) (domain.VoicePrint, error) {
	var v domain.VoicePrint
	err := row.Scan(&v.ID, &v.Name, &v.UserID, &v.UserName,
		&v.Model, &v.Enabled, &v.CreatedAt, &v.UpdatedAt)
	return v, err
}

// ListVoices возвращает справочник голосов. withDisabled управляет показом
// отключённых записей — по умолчанию они скрыты.
func (r *RecognitionRepo) ListVoices(ctx context.Context, withDisabled bool) ([]domain.VoicePrint, error) {
	q := voiceSelect
	if !withDisabled {
		q += ` WHERE v.enabled = true`
	}
	q += ` ORDER BY v.name`

	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list voices: %w", err)
	}
	defer rows.Close()

	out := make([]domain.VoicePrint, 0)
	for rows.Next() {
		v, err := scanVoice(rows)
		if err != nil {
			return nil, fmt.Errorf("scan voice: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VoiceEmbeddings возвращает векторы всех включённых голосовых отпечатков:
// ключ — id записи. Нужен сервису распознавания для кэша.
func (r *RecognitionRepo) VoiceEmbeddings(ctx context.Context) (map[string][]float32, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id::text, embedding
		FROM voice_prints
		WHERE enabled = true AND embedding IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("load voice embeddings: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]float32)
	for rows.Next() {
		var id string
		var emb []float32
		if err := rows.Scan(&id, &emb); err != nil {
			return nil, fmt.Errorf("scan voice embedding: %w", err)
		}
		out[id] = emb
	}
	return out, rows.Err()
}

// VoiceEmbeddingForEvent возвращает вектор говорящего и имя модели у
// события речи — по ним записывается эталон («это сказал himik»).
// ErrNotFound — у события нет вектора (короткая фраза или отпечаток ещё
// не считали).
func (r *RecognitionRepo) VoiceEmbeddingForEvent(ctx context.Context, eventID uuid.UUID) ([]float32, string, error) {
	var emb []float32
	var model *string
	err := r.db.QueryRow(ctx, `
		SELECT speaker_embedding, metadata->>'speaker_model'
		FROM audio_events
		WHERE id = $1 AND speaker_embedding IS NOT NULL`, eventID).Scan(&emb, &model)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("get voice embedding: %w", err)
	}
	if len(emb) == 0 {
		return nil, "", ErrNotFound
	}
	name := ""
	if model != nil {
		name = *model
	}
	return emb, name, nil
}

// CreateVoicePrint записывает эталон голоса.
func (r *RecognitionRepo) CreateVoicePrint(ctx context.Context, vp *domain.VoicePrint) error {
	if vp.ID == uuid.Nil {
		vp.ID = uuid.New()
	}
	err := r.db.QueryRow(ctx, `
		INSERT INTO voice_prints (id, name, user_id, embedding, model, enabled)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at, updated_at`,
		vp.ID, vp.Name, vp.UserID, vp.Embedding, vp.Model, vp.Enabled,
	).Scan(&vp.CreatedAt, &vp.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create voice print: %w", err)
	}
	return nil
}

// UpdateVoicePrint переименовывает эталон и меняет его владельца.
// Возвращает запись целиком (с именем пользователя): справочник в
// интерфейсе обновляется по ответу, без повторного запроса списка.
func (r *RecognitionRepo) UpdateVoicePrint(ctx context.Context, id uuid.UUID,
	name string, userID *uuid.UUID) (domain.VoicePrint, error) {
	tag, err := r.db.Exec(ctx, `
		UPDATE voice_prints
		SET name = $2, user_id = $3, updated_at = now()
		WHERE id = $1`, id, name, userID)
	if err != nil {
		return domain.VoicePrint{}, fmt.Errorf("update voice print: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.VoicePrint{}, ErrNotFound
	}

	row := r.db.QueryRow(ctx, voiceSelect+` WHERE v.id = $1`, id)
	vp, err := scanVoice(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.VoicePrint{}, ErrNotFound
		}
		return domain.VoicePrint{}, fmt.Errorf("read voice print: %w", err)
	}
	return vp, nil
}

// DeleteVoicePrint удаляет эталон голоса.
func (r *RecognitionRepo) DeleteVoicePrint(ctx context.Context, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `DELETE FROM voice_prints WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete voice print: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
