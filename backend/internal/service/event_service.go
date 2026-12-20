package service

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
)

type EventService struct {
	repo *postgres.EventRepo
}

func NewEventService(repo *postgres.EventRepo) *EventService {
	return &EventService{repo: repo}
}

func (s *EventService) List(ctx context.Context, cameraID *uuid.UUID, cameraIDs []uuid.UUID, objectClass string,
	from, to *time.Time, search, kind string, page, pageSize int) ([]domain.DetectionEvent, int64, error) {
	return s.repo.List(ctx, cameraID, cameraIDs, objectClass, from, to, search, kind, page, pageSize)
}

func (s *EventService) Get(ctx context.Context, id uuid.UUID) (*domain.DetectionEvent, error) {
	return s.repo.GetByID(ctx, id)
}

// CrossingStats — счётчик пересечений линии за период, отдельно по направлениям.
func (s *EventService) CrossingStats(ctx context.Context, cameraID uuid.UUID,
	since time.Time) (forward, backward int, err error) {
	return s.repo.CrossingStats(ctx, cameraID, since)
}

// SetProtected включает или снимает защиту события от удаления.
// false — события с таким id нет.
func (s *EventService) SetProtected(ctx context.Context, id uuid.UUID, protected bool) (bool, error) {
	return s.repo.SetProtected(ctx, id, protected)
}

// Delete удаляет событие из журнала. false — события уже нет.
func (s *EventService) Delete(ctx context.Context, id uuid.UUID) (bool, error) {
	return s.repo.Delete(ctx, id)
}
