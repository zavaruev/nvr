package domain

import (
	"time"

	"github.com/google/uuid"
)

// FaceSample — один принятый кадр в датасете человека.
//
// Качество хранится рядом с вектором: при разборе «почему это лицо
// распознаётся плохо» нужно видеть, на каком кадре оно было обучено,
// а не только сам вектор.
type FaceSample struct {
	ID     uuid.UUID `json:"id"`
	FaceID uuid.UUID `json:"face_id"`
	// Embedding никогда не отдаётся по HTTP: это биометрия, и ответам API
	// она не нужна. В базе хранится как обычно.
	Embedding  []float32 `json:"-"`
	PhotoPath  string    `json:"photo_path"`
	ThumbPath  string    `json:"thumb_path,omitempty"`
	DetScore   float64   `json:"det_score"`
	FaceSize   int       `json:"face_size"`
	BlurScore  float64   `json:"blur_score"`
	Brightness float64   `json:"brightness"`
	Source     string    `json:"source,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	// File — имя загруженного файла. Только для ответа: в базе такой колонки
	// нет, и прежний API возвращал именно имя файла у принятых кадров.
	File string `json:"file,omitempty"`
}

// FaceProbeAnalysis — лицо, найденное детектором по присланному кадру.
//
// Bbox задан четырьмя числами (x1,y1,x2,y2): именно такой формат
// ожидают потребители нашего API распознавания.
type FaceProbeAnalysis struct {
	Embedding  []float32 `json:"embedding"`
	Bbox       [4]int    `json:"bbox"`
	DetScore   float64   `json:"det_score"`
	FaceSize   int       `json:"face_size"`
	BlurScore  float64   `json:"blur_score"`
	Brightness float64   `json:"brightness"`
}

// FaceAnalyzeReply — ответ детектора на ai.face.analyze.
//
// available и faces — разные вещи: пустой список означает «лица нет»,
// а available=false — «модель не готова». Слияние этих двух состояний
// превращает сбой модели в тишину, которую нельзя отличить от пустой комнаты.
type FaceAnalyzeReply struct {
	Available bool                `json:"available"`
	Faces     []FaceProbeAnalysis `json:"faces"`
	Error     string              `json:"error,omitempty"`
}
