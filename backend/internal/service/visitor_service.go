package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// visitorGroups — допустимые интервалы подсчёта посетителей.
//
// Значение уходит в date_trunc, поэтому набор закрытый: подставлять в SQL то,
// что пришло из запроса, нельзя.
var visitorGroups = map[string]bool{"hour": true, "day": true}

// VisitorStats считает пересечения линии по интервалам.
//
// objectClass по умолчанию person: подсчёт посетителей — про людей, а машины
// на той же линии считаются отдельным запросом. Пустой class означает «все
// классы» — это осознанный выбор вызывающего, а не забытый параметр.
func (s *EventService) VisitorStats(ctx context.Context, allowed []uuid.UUID,
	since, until time.Time, group, zoneName, objectClass string) ([]domain.VisitorPoint, error) {
	if !visitorGroups[group] {
		return nil, fmt.Errorf("group must be one of: hour, day")
	}
	return s.repo.VisitorSeries(ctx, allowed, since, until, group, zoneName, objectClass)
}

// VisitorsByCamera — сводка пересечений линии по камерам за период.
func (s *EventService) VisitorsByCamera(ctx context.Context, allowed []uuid.UUID,
	since, until time.Time, objectClass string) ([]domain.VisitorCameraStat, error) {
	return s.repo.VisitorByCamera(ctx, allowed, since, until, objectClass)
}
