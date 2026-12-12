package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/rs/zerolog/log"
)

// SecurityService — режимы охраны и ответ на вопрос «эта камера под охраной?».
//
// Зачем кэш. Ответ нужен на каждое событие детекции, а событий бывает
// несколько в секунду. Режим меняется вручную или по расписанию — то есть
// редко, — поэтому состояние и зоны держим в памяти, а базу читаем при
// изменении и раз в полминуты (на случай правки из другого процесса).
type SecurityService struct {
	repo *postgres.SecurityRepo
	// publish сообщает наружу (MQTT/HA) о смене режима. Может быть nil:
	// на установке без брокера охрана работает как обычно.
	publish func(code, name, level string)

	mu        sync.RWMutex
	state     domain.SecurityState
	modes     map[string]domain.SecurityMode
	zones     []domain.SecurityZone
	loadedAt  time.Time
	reloadFor time.Duration
}

// NewSecurityService создаёт сервис охраны.
func NewSecurityService(repo *postgres.SecurityRepo) *SecurityService {
	return &SecurityService{
		repo:      repo,
		modes:     make(map[string]domain.SecurityMode),
		reloadFor: 30 * time.Second,
	}
}

// WithPublisher подключает публикацию смены режима (MQTT в сторону HA).
//
// Сервер только сообщает о режиме: что включить в ответ — свет, сирену,
// уведомление в телефон — решают автоматизации Home Assistant. Обратных
// команд сервер не шлёт, поэтому здесь только публикация.
func (s *SecurityService) WithPublisher(fn func(code, name, level string)) *SecurityService {
	s.publish = fn
	return s
}

// reload перечитывает состояние из базы, если кэш устарел.
func (s *SecurityService) reload(ctx context.Context) {
	s.mu.RLock()
	fresh := time.Since(s.loadedAt) < s.reloadFor
	s.mu.RUnlock()
	if fresh {
		return
	}

	state, err := s.repo.State(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("охрана: не удалось прочитать состояние")
		return
	}
	modes, err := s.repo.Modes(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("охрана: не удалось прочитать режимы")
		return
	}
	zones, err := s.repo.Zones(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("охрана: не удалось прочитать зоны")
		return
	}

	index := make(map[string]domain.SecurityMode, len(modes))
	for _, m := range modes {
		index[m.Code] = m
	}

	s.mu.Lock()
	s.state = state
	s.modes = index
	s.zones = zones
	s.loadedAt = time.Now()
	s.mu.Unlock()
}

// invalidate сбрасывает кэш: после правки режима или зоны.
func (s *SecurityService) invalidate() {
	s.mu.Lock()
	s.loadedAt = time.Time{}
	s.mu.Unlock()
}

// Overview отдаёт всё для страницы «Охрана».
func (s *SecurityService) Overview(ctx context.Context) (domain.SecurityOverview, error) {
	s.invalidate()
	s.reload(ctx)

	s.mu.RLock()
	state := s.state
	zones := append([]domain.SecurityZone(nil), s.zones...)
	modes := make([]domain.SecurityMode, 0, len(s.modes))
	for _, m := range s.modes {
		modes = append(modes, m)
	}
	s.mu.RUnlock()

	// Порядок режимов — как в репозитории: системные сначала.
	ordered := make([]domain.SecurityMode, 0, len(modes))
	for _, code := range []string{
		domain.SecurityModeDisarmed, domain.SecurityModePerimeter, domain.SecurityModeFull,
	} {
		for _, m := range modes {
			if m.Code == code {
				ordered = append(ordered, m)
				break
			}
		}
	}
	for _, m := range modes {
		if !m.System {
			ordered = append(ordered, m)
		}
	}

	return domain.SecurityOverview{
		State:          state,
		Modes:          ordered,
		Zones:          zones,
		ArmedCameraIDs: s.armedCamerasLocked(state.ModeCode, zones, ordered),
	}, nil
}

// armedCamerasLocked собирает камеры под охраной. Вызывается с уже снятыми
// блокировками — данные переданы аргументами.
func (s *SecurityService) armedCamerasLocked(code string, zones []domain.SecurityZone, modes []domain.SecurityMode) []uuid.UUID {
	var mode *domain.SecurityMode
	for i := range modes {
		if modes[i].Code == code {
			mode = &modes[i]
			break
		}
	}
	if mode == nil || code == domain.SecurityModeDisarmed {
		return []uuid.UUID{}
	}

	perimeterOnly := code == domain.SecurityModePerimeter
	allowed := make(map[uuid.UUID]bool, 64)
	for _, z := range zones {
		if !z.Active {
			continue
		}
		if perimeterOnly && !z.Perimeter {
			continue
		}
		if !containsZone(mode.ZoneIDs, z.ID) {
			continue
		}
		for _, id := range z.CameraIDs {
			allowed[id] = true
		}
	}

	out := make([]uuid.UUID, 0, len(allowed))
	for id := range allowed {
		out = append(out, id)
	}
	return out
}

func containsZone(ids []uuid.UUID, id uuid.UUID) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// StateCode возвращает текущий код режима.
func (s *SecurityService) StateCode(ctx context.Context) string {
	s.reload(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.ModeCode
}

// Mode возвращает текущий режим.
func (s *SecurityService) Mode(ctx context.Context) (domain.SecurityMode, bool) {
	s.reload(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.modes[s.state.ModeCode]
	return m, ok
}

// Level возвращает уровень реакции текущего режима.
func (s *SecurityService) Level(ctx context.Context) string {
	m, ok := s.Mode(ctx)
	if !ok {
		return domain.SecurityLevelSilent
	}
	return m.Level
}

// IsCameraArmed отвечает, под охраной ли камера сейчас.
//
// Именно этот вопрос задаёт подписчик событий, прежде чем решать, писать
// ли тревогу: снято с охраны — событие идёт в архив как обычно, без
// уведомлений и озвучки.
func (s *SecurityService) IsCameraArmed(ctx context.Context, cameraID uuid.UUID) bool {
	s.reload(ctx)

	s.mu.RLock()
	state := s.state
	zones := s.zones
	modes := make([]domain.SecurityMode, 0, len(s.modes))
	for _, m := range s.modes {
		modes = append(modes, m)
	}
	s.mu.RUnlock()

	for _, id := range s.armedCamerasLocked(state.ModeCode, zones, modes) {
		if id == cameraID {
			return true
		}
	}
	return false
}

// SetMode переключает режим.
func (s *SecurityService) SetMode(ctx context.Context, code, by, reason string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("не указан режим")
	}

	mode, err := s.repo.ModeByCode(ctx, code)
	if err != nil {
		return fmt.Errorf("неизвестный режим %q", code)
	}
	if err := s.repo.SetState(ctx, code, by, reason); err != nil {
		return err
	}
	s.invalidate()
	s.reload(ctx)

	if s.publish != nil {
		s.publish(mode.Code, mode.Name, mode.Level)
	}

	log.Info().Str("mode", mode.Code).Str("level", mode.Level).
		Str("by", by).Str("reason", reason).Msg("охрана: режим переключён")
	return nil
}

// Modes возвращает список режимов.
func (s *SecurityService) Modes(ctx context.Context) ([]domain.SecurityMode, error) {
	return s.repo.Modes(ctx)
}

// SaveMode создаёт или правит режим.
func (s *SecurityService) SaveMode(ctx context.Context, code string, req domain.SecurityModeRequest) (domain.SecurityMode, error) {
	if strings.TrimSpace(req.Name) == "" {
		return domain.SecurityMode{}, fmt.Errorf("у режима должно быть название")
	}
	if !validLevel(req.Level) {
		return domain.SecurityMode{}, fmt.Errorf("неизвестный уровень реакции %q", req.Level)
	}
	for _, src := range req.Sources {
		if src != "detection" && src != "acs" && src != "external" {
			return domain.SecurityMode{}, fmt.Errorf("неизвестный источник событий %q", src)
		}
	}
	mode, err := s.repo.UpsertMode(ctx, code, req)
	if err == nil {
		s.invalidate()
	}
	return mode, err
}

// DeleteMode удаляет пользовательский режим.
func (s *SecurityService) DeleteMode(ctx context.Context, code string) error {
	if err := s.repo.DeleteMode(ctx, code); err != nil {
		return err
	}
	s.invalidate()
	return nil
}

// Zones возвращает зоны.
func (s *SecurityService) Zones(ctx context.Context) ([]domain.SecurityZone, error) {
	return s.repo.Zones(ctx)
}

// SaveZone создаёт или правит зону.
func (s *SecurityService) SaveZone(ctx context.Context, id uuid.UUID, req domain.SecurityZoneRequest) (domain.SecurityZone, error) {
	z, err := s.repo.UpsertZone(ctx, id, req)
	if err == nil {
		s.invalidate()
	}
	return z, err
}

// DeleteZone удаляет зону.
func (s *SecurityService) DeleteZone(ctx context.Context, id uuid.UUID) error {
	if err := s.repo.DeleteZone(ctx, id); err != nil {
		return err
	}
	s.invalidate()
	return nil
}

// Log возвращает журнал переключений.
func (s *SecurityService) Log(ctx context.Context, limit int) ([]domain.SecurityModeLog, error) {
	return s.repo.Log(ctx, limit)
}

func validLevel(level string) bool {
	switch level {
	case "", domain.SecurityLevelSilent, domain.SecurityLevelNotify, domain.SecurityLevelAlarm:
		return true
	}
	return false
}

// SecurityCode делает код пользовательского режима из названия.
//
// Код попадает в MQTT-топики, правила и автоматизации — поэтому только
// латиница, цифры и дефис: кириллица в топике превращается в «кракозябры»
// в чужих системах, которые её не ждут.
func SecurityCode(name string) string {
	// Транслитерация, а не отбрасывание: «Ночь» должно стать «noch», а не
	// пустой строкой, из которой потом получится «mode-7312».
	translit := map[rune]string{
		'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e",
		'ё': "e", 'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k",
		'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r",
		'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "h", 'ц': "c",
		'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "",
		'э': "e", 'ю': "yu", 'я': "ya",
	}

	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '_' || r == '-':
			b.WriteRune('-')
		default:
			if tr, ok := translit[r]; ok {
				b.WriteString(tr)
			}
		}
	}

	code := strings.Trim(b.String(), "-")
	for strings.Contains(code, "--") {
		code = strings.ReplaceAll(code, "--", "-")
	}
	if code == "" {
		code = fmt.Sprintf("mode-%d", time.Now().Unix()%10000)
	}
	// Системные коды заняты: пользовательский режим не должен ими притвориться.
	switch code {
	case domain.SecurityModeDisarmed, domain.SecurityModePerimeter, domain.SecurityModeFull:
		code += "-custom"
	}
	return code
}
