package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nvr/backend/internal/domain"
)

// AddVoiceSample добавляет голосовой фрагмент в датасет человека.
//
// Идентификатор присваивается здесь же: строка и вектор пишутся одной
// вставкой, и генерировать id в обработчике значило бы иметь два места,
// где он может разойтись.
func (r *RecognitionRepo) AddVoiceSample(ctx context.Context, faceID uuid.UUID, s *domain.VoiceSample) error {
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	s.FaceID = faceID
	err := r.db.QueryRow(ctx, `
		INSERT INTO voice_samples
		    (id, face_id, embedding, duration_sec, peak, rms, score, source)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		RETURNING created_at`,
		s.ID, faceID, embeddingToFloats(s.Embedding), s.DurationSec,
		s.Peak, s.RMS, s.Score, s.Source,
	).Scan(&s.CreatedAt)
	if err != nil {
		return fmt.Errorf("add voice sample: %w", err)
	}
	return nil
}

// ListVoiceSamples возвращает сэмплы человека, от свежих к старым.
// Вектор по умолчанию не читается: карточке нужны качество и время,
// а 512 чисел на запись в списке не нужны.
func (r *RecognitionRepo) ListVoiceSamples(ctx context.Context, faceID uuid.UUID, withEmbedding bool) ([]domain.VoiceSample, error) {
	q := `SELECT id, face_id, duration_sec, peak, rms, score, COALESCE(source,''), created_at`
	if withEmbedding {
		q += `, embedding`
	}
	q += ` FROM voice_samples WHERE face_id = $1 ORDER BY created_at DESC, id DESC`

	rows, err := r.db.Query(ctx, q, faceID)
	if err != nil {
		return nil, fmt.Errorf("list voice samples: %w", err)
	}
	defer rows.Close()

	out := make([]domain.VoiceSample, 0)
	for rows.Next() {
		var s domain.VoiceSample
		if withEmbedding {
			err = rows.Scan(&s.ID, &s.FaceID, &s.DurationSec, &s.Peak, &s.RMS,
				&s.Score, &s.Source, &s.CreatedAt, &s.Embedding)
		} else {
			err = rows.Scan(&s.ID, &s.FaceID, &s.DurationSec, &s.Peak, &s.RMS,
				&s.Score, &s.Source, &s.CreatedAt)
		}
		if err != nil {
			return nil, fmt.Errorf("scan voice sample: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeleteVoiceSample удаляет один сэмпл.
func (r *RecognitionRepo) DeleteVoiceSample(ctx context.Context, faceID, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx,
		`DELETE FROM voice_samples WHERE id = $1 AND face_id = $2`, id, faceID)
	if err != nil {
		return fmt.Errorf("delete voice sample: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAllVoiceSamples очищает голосовой датасет человека (replace=true).
func (r *RecognitionRepo) DeleteAllVoiceSamples(ctx context.Context, faceID uuid.UUID) ([]domain.VoiceSample, error) {
	rows, err := r.db.Query(ctx, `
		DELETE FROM voice_samples WHERE face_id = $1
		RETURNING id, face_id`, faceID)
	if err != nil {
		return nil, fmt.Errorf("clear voice samples: %w", err)
	}
	defer rows.Close()
	out := make([]domain.VoiceSample, 0)
	for rows.Next() {
		var s domain.VoiceSample
		if err := rows.Scan(&s.ID, &s.FaceID); err != nil {
			return nil, fmt.Errorf("scan removed voice sample: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// VoiceSampleEmbeddings возвращает все векторы голосового датасета,
// сгруппированные по людям. Ключ -- id человека строкой, как у лиц.
func (r *RecognitionRepo) VoiceSampleEmbeddings(ctx context.Context) (map[string][][]float32, error) {
	rows, err := r.db.Query(ctx, `
		SELECT s.face_id::text, s.embedding
		FROM voice_samples s JOIN known_faces f ON f.id = s.face_id
		WHERE f.enabled = true`)
	if err != nil {
		return nil, fmt.Errorf("load voice sample embeddings: %w", err)
	}
	defer rows.Close()

	out := make(map[string][][]float32)
	for rows.Next() {
		var id string
		var emb []float32
		if err := rows.Scan(&id, &emb); err != nil {
			return nil, fmt.Errorf("scan voice sample embedding: %w", err)
		}
		out[id] = append(out[id], emb)
	}
	return out, rows.Err()
}

// VoiceSampleCounts возвращает число голосовых сэмплов по людям.
//
// Нужно карточкам профилей: «голос зарегистрирован» должно считаться по
// галерее, а не храниться отдельным флагом, который однажды разойдётся с ней.
func (r *RecognitionRepo) VoiceSampleCounts(ctx context.Context) (map[string]int, error) {
	rows, err := r.db.Query(ctx, `
		SELECT face_id::text, count(*) FROM voice_samples GROUP BY face_id`)
	if err != nil {
		return nil, fmt.Errorf("count voice samples: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan voice sample count: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

// GetVoiceSample возвращает один сэмпл вместе с вектором.
func (r *RecognitionRepo) GetVoiceSample(ctx context.Context, faceID, id uuid.UUID) (*domain.VoiceSample, error) {
	var s domain.VoiceSample
	err := r.db.QueryRow(ctx, `
		SELECT id, face_id, embedding, duration_sec, peak, rms, score,
		       COALESCE(source,''), created_at
		FROM voice_samples WHERE id = $1 AND face_id = $2`, id, faceID,
	).Scan(&s.ID, &s.FaceID, &s.Embedding, &s.DurationSec, &s.Peak, &s.RMS,
		&s.Score, &s.Source, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get voice sample: %w", err)
	}
	return &s, nil
}
