package service

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/rs/zerolog/log"
)

// VoiceRepository -- доступ к голосовой галерее картотеки.
type VoiceRepository interface {
	// VoiceSampleEmbeddings -- все векторы датасета, по человеку.
	VoiceSampleEmbeddings(ctx context.Context) (map[string][][]float32, error)
	ListFaces(ctx context.Context, withDisabled bool) ([]domain.KnownFace, error)
}

// VoiceService сопоставляет голос с картотекой.
//
// Галерея меняется редко, а сравнивать приходится на каждое событие речи,
// поэтому векторы держатся в кэше и перечитываются по TTL. Сравнение --
// максимум косинуса по всем сэмплам человека: отдельные записи передают
// тембр точнее, чем одно среднее.
type VoiceService struct {
	repo      VoiceRepository
	cacheTTL  time.Duration
	threshold float64

	mu      sync.RWMutex
	entries []voiceCardEntry
	at      time.Time
	// gen растёт при инвалидации: refresh, начатый до записи сэмпла, не должен
	// отметить кэш свежим после неё -- иначе новый голос невидим до TTL.
	gen uint64
}

// voiceCardEntry — голос картотеки в кэше вместе с вектором. Имя отличено
// от апстримного voiceEntry (эталоны голосов в RecognitionService) — это
// два разных справочника в одном пакете.
type voiceCardEntry struct {
	id        uuid.UUID
	name      string
	blocked   bool
	embedding []float32
	norm      float64
}

func NewVoiceService(repo VoiceRepository, threshold float64) *VoiceService {
	if threshold <= 0 {
		threshold = 0.4
	}
	return &VoiceService{repo: repo, cacheTTL: 30 * time.Second, threshold: threshold}
}

// Threshold -- порог, ниже которого совпадение считается случайным.
func (s *VoiceService) Threshold() float64 { return s.threshold }

// MatchVoice ищет говорящего в картотеке.
//
// Возвращает MatchUnknown, если голос не похож ни на кого: подписывать
// событие «наверное, это X» хуже, чем честно оставить его без имени.
func (s *VoiceService) MatchVoice(_ context.Context, embedding []float32) domain.MatchResult {
	if len(embedding) == 0 {
		return domain.MatchResult{Type: domain.MatchUnknown}
	}
	entries := s.load()
	targetNorm := vectorNorm(embedding)
	if targetNorm == 0 {
		return domain.MatchResult{Type: domain.MatchUnknown}
	}

	var best *voiceCardEntry
	bestSim := 0.0
	for i := range entries {
		e := &entries[i]
		if len(e.embedding) != len(embedding) {
			// Векторы разных моделей несравнимы -- пропускаем.
			continue
		}
		sim := cosineSimilarity(embedding, targetNorm, e.embedding, e.norm)
		if best == nil || sim > bestSim {
			best, bestSim = e, sim
		}
	}
	if best == nil || bestSim < s.threshold {
		return domain.MatchResult{Type: domain.MatchUnknown}
	}
	out := domain.MatchResult{
		Type: domain.MatchKnown,
		ID:   best.id,
		Name: best.name,
	}
	if best.blocked {
		out.Type = domain.MatchBlocked
	}
	log.Debug().Str("name", best.name).Float64("similarity", bestSim).
		Msg("распознавание голоса: найдено совпадение")
	return out
}

// MatchScores возвращает лучшую близость по каждому человеку.
//
// Нужно при приёмке сэмпла: запись, похожая на ДРУГОГО человека, не должна
// попадать в галерею -- иначе распознавание начнёт путать людей.
func (s *VoiceService) MatchScores(embedding []float32) map[string]float64 {
	out := make(map[string]float64)
	targetNorm := vectorNorm(embedding)
	if targetNorm == 0 {
		return out
	}
	for _, e := range s.load() {
		if len(e.embedding) != len(embedding) {
			continue
		}
		sim := cosineSimilarity(embedding, targetNorm, e.embedding, e.norm)
		// Ключ создаётся и при нуле: отсутствие имени читалось бы как
		// «человека нет в справочнике».
		if cur, ok := out[e.name]; !ok || sim > cur {
			out[e.name] = sim
		}
	}
	return out
}

// Invalidate сбрасывает кэш после записи или удаления сэмпла.
func (s *VoiceService) Invalidate() {
	s.mu.Lock()
	s.gen++
	s.at = time.Time{}
	s.mu.Unlock()
}

func (s *VoiceService) load() []voiceCardEntry {
	s.mu.RLock()
	expired := time.Since(s.at) > s.cacheTTL
	entries := s.entries
	s.mu.RUnlock()
	if !expired {
		return entries
	}
	return s.refresh()
}

func (s *VoiceService) refresh() []voiceCardEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Поколение запоминаем ДО чтения: инвалидация во время чтения делает
	// результат устаревшим, и отмечать кэш свежим нельзя.
	s.mu.RLock()
	gen := s.gen
	s.mu.RUnlock()

	faces, err := s.repo.ListFaces(ctx, false)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось обновить кэш голосов")
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.entries
	}
	samples, err := s.repo.VoiceSampleEmbeddings(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось загрузить голосовые сэмплы")
		samples = map[string][][]float32{}
	}

	entries := make([]voiceCardEntry, 0, len(faces))
	for _, f := range faces {
		for _, emb := range samples[f.ID.String()] {
			if len(emb) == 0 {
				continue
			}
			entries = append(entries, voiceCardEntry{
				id: f.ID, name: f.Name, blocked: f.IsBlocked,
				embedding: emb, norm: vectorNorm(emb),
			})
		}
	}

	s.mu.Lock()
	if s.gen != gen {
		s.mu.Unlock()
		return entries
	}
	s.entries = entries
	s.at = time.Now()
	s.mu.Unlock()
	return entries
}
