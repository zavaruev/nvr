package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nvr/backend/internal/domain"
)

// AddFaceSample добавляет кадр в датасет человека.
//
// Идентификатор присваивается здесь, а не в обработчике: сохранить путь
// снимка можно только зная id, а генерировать его в двух местах — значит
// однажды записать файл под одним именем, а строку под другим.
func (r *RecognitionRepo) AddFaceSample(ctx context.Context, faceID uuid.UUID, s *domain.FaceSample) error {
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	s.FaceID = faceID
	err := r.db.QueryRow(ctx, `
		INSERT INTO face_samples
		    (id, face_id, embedding, photo_path, thumb_path,
		     det_score, face_size, blur_score, brightness, source)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING created_at`,
		// Пустые thumb_path/source — норма: кадр мог не дать годного выреза,
		// а источник неизвестен. В колонки NOT NULL DEFAULT '' нельзя писать
		// явный NULL — default для него не применяется, вставка падала.
		s.ID, faceID, embeddingToFloats(s.Embedding), s.PhotoPath, s.ThumbPath,
		s.DetScore, s.FaceSize, s.BlurScore, s.Brightness, s.Source,
	).Scan(&s.CreatedAt)
	if err != nil {
		return fmt.Errorf("add face sample: %w", err)
	}
	return nil
}

// ListFaceSamples возвращает сэмплы человека, от свежих к старым.
// Вектор по умолчанию не читается: карточке нужны миниатюры и качество,
// а гонять 512 чисел на каждый кадр в списке бессмысленно.
func (r *RecognitionRepo) ListFaceSamples(ctx context.Context, faceID uuid.UUID, withEmbedding bool) ([]domain.FaceSample, error) {
	q := `
		SELECT id, face_id, photo_path, COALESCE(thumb_path,''),
		       det_score, face_size, blur_score, brightness,
		       COALESCE(source,''), created_at`
	if withEmbedding {
		q += `, embedding`
	}
	q += ` FROM face_samples WHERE face_id = $1 ORDER BY created_at DESC, id DESC`

	rows, err := r.db.Query(ctx, q, faceID)
	if err != nil {
		return nil, fmt.Errorf("list face samples: %w", err)
	}
	defer rows.Close()

	out := make([]domain.FaceSample, 0)
	for rows.Next() {
		var s domain.FaceSample
		if withEmbedding {
			err = rows.Scan(&s.ID, &s.FaceID, &s.PhotoPath, &s.ThumbPath,
				&s.DetScore, &s.FaceSize, &s.BlurScore, &s.Brightness,
				&s.Source, &s.CreatedAt, &s.Embedding)
		} else {
			err = rows.Scan(&s.ID, &s.FaceID, &s.PhotoPath, &s.ThumbPath,
				&s.DetScore, &s.FaceSize, &s.BlurScore, &s.Brightness,
				&s.Source, &s.CreatedAt)
		}
		if err != nil {
			return nil, fmt.Errorf("scan face sample: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetFaceSample возвращает один сэмпл вместе с вектором — он нужен
// при удалении: из него пересчитывается репрезентативный вектор лица.
func (r *RecognitionRepo) GetFaceSample(ctx context.Context, faceID, id uuid.UUID) (*domain.FaceSample, error) {
	var s domain.FaceSample
	err := r.db.QueryRow(ctx, `
		SELECT id, face_id, embedding, photo_path, COALESCE(thumb_path,''),
		       det_score, face_size, blur_score, brightness,
		       COALESCE(source,''), created_at
		FROM face_samples WHERE id = $1 AND face_id = $2`, id, faceID,
	).Scan(&s.ID, &s.FaceID, &s.Embedding, &s.PhotoPath, &s.ThumbPath,
		&s.DetScore, &s.FaceSize, &s.BlurScore, &s.Brightness, &s.Source, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get face sample: %w", err)
	}
	return &s, nil
}

// DeleteFaceSample удаляет один кадр датасета.
func (r *RecognitionRepo) DeleteFaceSample(ctx context.Context, faceID, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `DELETE FROM face_samples WHERE id = $1 AND face_id = $2`, id, faceID)
	if err != nil {
		return fmt.Errorf("delete face sample: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAllFaceSamples очищает датасет при replace=true.
func (r *RecognitionRepo) DeleteAllFaceSamples(ctx context.Context, faceID uuid.UUID) ([]domain.FaceSample, error) {
	rows, err := r.db.Query(ctx, `
		DELETE FROM face_samples WHERE face_id = $1
		RETURNING id, face_id, photo_path, COALESCE(thumb_path,'')`, faceID)
	if err != nil {
		return nil, fmt.Errorf("clear face samples: %w", err)
	}
	defer rows.Close()
	out := make([]domain.FaceSample, 0)
	for rows.Next() {
		var s domain.FaceSample
		if err := rows.Scan(&s.ID, &s.FaceID, &s.PhotoPath, &s.ThumbPath); err != nil {
			return nil, fmt.Errorf("scan removed sample: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FaceSampleEmbeddings возвращает все векторы датасета, сгруппированные
// по лицам. Ключ — id лица в виде строки, как и в FaceEmbeddings.
func (r *RecognitionRepo) FaceSampleEmbeddings(ctx context.Context) (map[string][][]float32, error) {
	rows, err := r.db.Query(ctx, `
		SELECT s.face_id::text, s.embedding
		FROM face_samples s JOIN known_faces f ON f.id = s.face_id
		WHERE f.enabled = true`)
	if err != nil {
		return nil, fmt.Errorf("load face sample embeddings: %w", err)
	}
	defer rows.Close()

	out := make(map[string][][]float32)
	for rows.Next() {
		var id string
		var emb []float32
		if err := rows.Scan(&id, &emb); err != nil {
			return nil, fmt.Errorf("scan sample embedding: %w", err)
		}
		out[id] = append(out[id], emb)
	}
	return out, rows.Err()
}

// EventFaceForSample берёт вектор и снимок уже записанного события.
//
// Так датасет пополняется кадрами, которые NVR сам увидел и сохранил:
// повторно снимать камеру ради того же лица не нужно и опасно для
// однопоточного majestic.
func (r *RecognitionRepo) EventFaceForSample(ctx context.Context, eventID uuid.UUID) ([]float32, string, error) {
	var emb []float32
	var snapshot string
	err := r.db.QueryRow(ctx, `
		SELECT f.embedding, COALESCE(e.snapshot_path,'')
		FROM event_faces f JOIN detection_events e ON e.id = f.event_id
		WHERE f.event_id = $1`, eventID,
	).Scan(&emb, &snapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("event face for sample: %w", err)
	}
	return emb, snapshot, nil
}

// SetRepresentativeEmbedding обновляет старый вектор known_faces.
//
// Он больше не участвует в основном сравнении, но нужен старым путям
// (appearances) и служит запасным, когда сэмплов ещё нет. Поэтому при
// записи сэмпла он пересчитывается, а не остаётся вектором от первой загрузки.
func (r *RecognitionRepo) SetRepresentativeEmbedding(ctx context.Context, faceID uuid.UUID, emb []float32) error {
	_, err := r.db.Exec(ctx, `UPDATE known_faces SET embedding = $2, updated_at = now() WHERE id = $1`,
		faceID, embeddingToFloats(emb))
	if err != nil {
		return fmt.Errorf("set representative embedding: %w", err)
	}
	return nil
}
