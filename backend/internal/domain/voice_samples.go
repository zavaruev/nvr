package domain

import (
	"time"

	"github.com/google/uuid"
)

// VoiceSample -- один принятый фрагмент голоса в датасете человека.
//
// Embedding никогда не отдаётся по HTTP: это биометрия, и ответам API она не
// нужна. Качество хранится рядом с вектором: при разборе «почему этого
// человека путают с другим» нужно видеть, на какой записи он обучен.
type VoiceSample struct {
	ID     uuid.UUID `json:"id"`
	FaceID uuid.UUID `json:"face_id"`
	// Embedding -- вектор CAMPPlus (512). json:"-" по той же причине, что у лиц.
	Embedding   []float32 `json:"-"`
	DurationSec float64   `json:"duration_sec"`
	Peak        int       `json:"peak"`
	RMS         float64   `json:"rms"`
	Score       float64   `json:"score"`
	Source      string    `json:"source,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// VoiceEmbedReply -- ответ детектора на ai.voice.embed.
//
// Available=false означает «модель не готова», а пустой вектор при
// Available=true -- «звук не удалось разобрать». Сливать эти состояния
// нельзя: первое -- сбой сервиса, второе -- плохая запись.
type VoiceEmbedReply struct {
	Available bool      `json:"available"`
	Vector    []float32 `json:"vector,omitempty"`
	Dim       int       `json:"dim,omitempty"`
	// Качество измеряет детектор на самом звуке: бэкенд получает готовые
	// числа и не должен угадывать их по длине файла.
	DurationSec float64 `json:"duration_sec,omitempty"`
	Peak        int     `json:"peak,omitempty"`
	RMS         float64 `json:"rms,omitempty"`
	ClipFrac    float64 `json:"clip_frac,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// VoiceMatch -- результат сравнения голоса со справочником.
//
// Отдельный тип, а не MatchResult: голос возвращает и близость -- по ней
// оператор видит, насколько уверенно система решила, кто говорит.
type VoiceMatch struct {
	Name       string
	Honorific  string
	Confidence float64
}
