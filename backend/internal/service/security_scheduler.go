package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
)

// SecurityScheduler переключает режим охраны по расписанию.
//
// Почему отдельный сервис, а не cron на хосте. Расписание — часть охраны:
// оно правится с того же экрана, что зоны и правила, и попадает в журнал
// переключений с автором «schedule». Внешний cron пришлось бы держать в
// согласии с базой вручную, и при переезде на другой объект он бы остался
// старым.
type SecurityScheduler struct {
	repo     *postgres.SecurityRepo
	security *SecurityService
	// now подменяется в тестах, чтобы не ждать настоящего времени.
	now func() time.Time
}

// NewSecurityScheduler создаёт планировщик расписания.
func NewSecurityScheduler(repo *postgres.SecurityRepo, security *SecurityService) *SecurityScheduler {
	return &SecurityScheduler{repo: repo, security: security, now: time.Now}
}

// Schedules отдаёт интервалы расписания.
func (s *SecurityScheduler) Schedules(ctx context.Context) ([]domain.SecuritySchedule, error) {
	return s.repo.Schedules(ctx)
}

// SaveSchedule создаёт или обновляет интервал.
func (s *SecurityScheduler) SaveSchedule(ctx context.Context, id uuid.UUID, req domain.SecurityScheduleRequest) (domain.SecuritySchedule, error) {
	start, err := normalizeHHMM(req.StartTime)
	if err != nil {
		return domain.SecuritySchedule{}, fmt.Errorf("время начала: %w", err)
	}
	end, err := normalizeHHMM(req.EndTime)
	if err != nil {
		return domain.SecuritySchedule{}, fmt.Errorf("время окончания: %w", err)
	}
	if req.ModeCode == "" {
		return domain.SecuritySchedule{}, fmt.Errorf("не указан режим")
	}
	// Режим проверяем сразу: иначе расписание с опечаткой молча не сработает
	// в самый неподходящий момент — ночью, когда его никто не смотрит.
	modes, err := s.security.Modes(ctx)
	if err != nil {
		return domain.SecuritySchedule{}, err
	}
	known := false
	for _, m := range modes {
		if m.Code == req.ModeCode {
			known = true
			break
		}
	}
	if !known {
		return domain.SecuritySchedule{}, fmt.Errorf("неизвестный режим %q", req.ModeCode)
	}
	return s.repo.UpsertSchedule(ctx, id, req, start, end)
}

// DeleteSchedule удаляет интервал.
func (s *SecurityScheduler) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	return s.repo.DeleteSchedule(ctx, id)
}

// Run запускает проверку расписания раз в минуту.
//
// Минута — компромисс: точнее не нужно (режим меняется в HH:MM), а чаще
// дёргать базу смысла нет. Первый проход делается сразу, чтобы после
// перезапуска сервера режим соответствовал текущему времени, а не тому,
// что остался в базе с вечера.
func (s *SecurityScheduler) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()

	s.apply(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.apply(ctx)
		}
	}
}

// apply применяет расписание к текущему моменту.
func (s *SecurityScheduler) apply(ctx context.Context) {
	schedules, err := s.repo.Schedules(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("охрана: не удалось прочитать расписание")
		return
	}
	now := s.now()
	schedule, ok := MatchSchedule(schedules, now)
	if !ok {
		// Ни один интервал не активен — режим не трогаем. Иначе ручное
		// включение охраны днём отменялось бы каждую минуту.
		return
	}
	current := s.security.StateCode(ctx)
	if current == schedule.ModeCode {
		return
	}
	reason := fmt.Sprintf("расписание: %s (%s–%s)", schedule.ModeCode,
		schedule.StartTime, schedule.EndTime)
	if err := s.security.SetMode(ctx, schedule.ModeCode, "schedule", reason); err != nil {
		log.Warn().Err(err).Str("mode", schedule.ModeCode).
			Msg("охрана: расписание не смогло переключить режим")
		return
	}
	log.Info().Str("mode", schedule.ModeCode).Str("was", current).
		Str("schedule_id", schedule.ID.String()).
		Msg("охрана: режим переключён по расписанию")
}

// MatchSchedule выбирает интервал, действующий в момент now.
//
// Пересечения решает приоритет: побеждает интервал с большим Priority,
// поэтому «полная охрана в новогоднюю ночь» перекрывает обычный ночной
// периметр без правки основного расписания.
func MatchSchedule(schedules []domain.SecuritySchedule, now time.Time) (domain.SecuritySchedule, bool) {
	var best domain.SecuritySchedule
	found := false
	for _, sch := range schedules {
		if !sch.Active || !scheduleActiveAt(sch, now) {
			continue
		}
		if !found || sch.Priority > best.Priority {
			best = sch
			found = true
		}
	}
	return best, found
}

// scheduleActiveAt проверяет, попадает ли момент now в интервал.
//
// Интервал через полночь (22:00 → 06:00) — штатный случай. День недели при
// этом считается по дню НАЧАЛА интервала: пятничные 22:00–06:00 означают
// «с пятницы вечера до субботы утра», и суббота в списке дней не нужна.
func scheduleActiveAt(sch domain.SecuritySchedule, now time.Time) bool {
	start, err1 := time.Parse("15:04", sch.StartTime)
	end, err2 := time.Parse("15:04", sch.EndTime)
	if err1 != nil || err2 != nil {
		return false
	}
	cur := time.Date(2000, 1, 1, now.Hour(), now.Minute(), 0, 0, time.UTC)
	startM := start.Hour()*60 + start.Minute()
	endM := end.Hour()*60 + end.Minute()
	nowM := cur.Hour()*60 + cur.Minute()

	// День, к которому относится действующий интервал: если время сейчас
	// меньше времени конца, значит интервал начался вчера.
	day := now
	if startM <= endM {
		if nowM < startM || nowM >= endM {
			return false
		}
	} else {
		if nowM >= startM {
			// Вечерняя часть — день начала сегодня.
		} else if nowM < endM {
			// Утренняя часть — интервал начался вчера.
			day = now.AddDate(0, 0, -1)
		} else {
			return false
		}
	}

	if !weekdayIncluded(sch.Weekdays, int(day.Weekday())) {
		return false
	}
	// Исключения проверяем по дню начала: праздник отменяет и вечер, и
	// следующее за ним утро.
	date := day.Format("2006-01-02")
	for _, ex := range sch.ExceptDates {
		if ex == date {
			return false
		}
	}
	return true
}

func weekdayIncluded(days []int, day int) bool {
	for _, d := range days {
		if d == day {
			return true
		}
	}
	return false
}

// normalizeHHMM приводит время к виду "HH:MM", принимая в том числе "7:5".
func normalizeHHMM(v string) (string, error) {
	t, err := time.Parse("15:04", v)
	if err != nil {
		return "", fmt.Errorf("ожидается ЧЧ:ММ, получено %q", v)
	}
	return t.Format("15:04"), nil
}
