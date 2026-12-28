package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/live"
)

// TestTriggerClasses проверяет, какие классы объектов считаются «тем же
// объектом» при продлении записи.
//
// Ошибка здесь обрывает клип раньше времени: если для номера не считать
// классом car, машина уедет из кадра, а запись закончится.
func TestTriggerClasses(t *testing.T) {
	got := triggerClasses([]domain.EventTrigger{
		{Type: domain.TriggerObject, Detail: "Car"},
		{Type: domain.TriggerPlate, Detail: "А123ВС77"},
		{Type: domain.TriggerFace, Detail: "неизвестное лицо"},
	})

	for _, want := range []string{"car", "person"} {
		if !got[want] {
			t.Fatalf("класс %q не учтён: %v", want, got)
		}
	}
	if got["plate"] {
		t.Fatalf("номер не является классом объекта: %v", got)
	}
}

// TestObjectInFrame проверяет признак «объект ещё в кадре».
//
// Старые рамки не считаются: детектор мог остановиться, и остаток прошлого
// кадра продлевал бы запись бесконечно.
func TestObjectInFrame(t *testing.T) {
	store := live.NewTrackStore()
	cameraID := uuid.New()
	mgr := &RecordingManager{tracks: store}
	classes := map[string]bool{"car": true}

	if mgr.objectInFrame(cameraID, classes) {
		t.Fatal("без рамок объект не может быть в кадре")
	}

	store.Put(live.TracksSnapshot{
		CameraID: cameraID.String(),
		Time:     time.Now(),
		FrameW:   640,
		FrameH:   360,
		Boxes: []live.TrackBox{
			{Class: "person", TrackID: 1, Conf: 0.9},
		},
	})
	if mgr.objectInFrame(cameraID, classes) {
		t.Fatal("человек не должен продлевать запись по машине")
	}

	store.Put(live.TracksSnapshot{
		CameraID: cameraID.String(),
		Time:     time.Now(),
		FrameW:   640,
		FrameH:   360,
		Boxes: []live.TrackBox{
			{Class: "car", TrackID: 2, Conf: 0.9},
		},
	})
	if !mgr.objectInFrame(cameraID, classes) {
		t.Fatal("машина в кадре должна продлевать запись")
	}

	// Тот же кадр, но получен давно — признак недействителен.
	store.Put(live.TracksSnapshot{
		CameraID: cameraID.String(),
		Time:     time.Now().Add(-10 * time.Second),
		FrameW:   640,
		FrameH:   360,
		Boxes: []live.TrackBox{
			{Class: "car", TrackID: 2, Conf: 0.9},
		},
	})
	if mgr.objectInFrame(cameraID, classes) {
		t.Fatal("устаревшие рамки не должны продлевать запись")
	}
}

// TestPostUntilObjectLeavesFallback проверяет, что без хранилища рамок
// запись заканчивается по настроенному постбуферу.
func TestPostUntilObjectLeavesFallback(t *testing.T) {
	mgr := &RecordingManager{}
	start := time.Now()
	post := mgr.postUntilObjectLeaves(context.Background(), uuid.New(),
		time.Now(), 0, nil)
	if post != 0 {
		t.Fatalf("ожидался постбуфер 0, получено %d", post)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("нулевой постбуфер не должен ничего ждать")
	}
}

// TestSaveArchiveChunkRejectsBrokenFile проверяет, что битый/незакрытый MP4
// (без moov-атома, для которого ProbeVideo не видит кодек и длительность) не
// сохраняется в архив с подставной длительностью, а удаляется с диска.
func TestSaveArchiveChunkRejectsBrokenFile(t *testing.T) {
	dir := t.TempDir()
	brokenPath := filepath.Join(dir, "clip_20261215_145904.mp4")
	if err := os.WriteFile(brokenPath, []byte("not-a-valid-mp4"), 0o644); err != nil {
		t.Fatalf("write broken file: %v", err)
	}

	called := false
	mgr := &RecordingManager{
		recorder: NewRecorderService(dir, nil),
		onSaved: func(SavedClip) {
			called = true
		},
	}

	mgr.saveArchiveChunk(context.Background(), uuid.New(), brokenPath)
	if called {
		t.Fatal("повреждённый файл без кодека/длительности не должен сохраняться в архив")
	}
	if _, err := os.Stat(brokenPath); !os.IsNotExist(err) {
		t.Fatalf("повреждённый файл должен быть удалён с диска, stat err = %v", err)
	}
}

// staleSettingsStub — настройки записи с одной камерой в режиме «всегда».
type staleSettingsStub struct {
	camID uuid.UUID
}

func (s staleSettingsStub) ListEnabled(context.Context) ([]domain.DetectionSettings, error) {
	return nil, nil
}

func (s staleSettingsStub) ListRecording(context.Context) ([]domain.DetectionSettings, error) {
	return []domain.DetectionSettings{{CameraID: s.camID, RecordMode: "always"}}, nil
}

// noStreamStub — RTSP-адреса нет: ffmpeg в тесте не запускается.
type noStreamStub struct{}

func (noStreamStub) StreamURLForRecord(context.Context, uuid.UUID) (string, error) {
	return "", nil
}

// TestArchiveContinuousTakesStaleLeftover проверяет разбор зависшего остатка
// непрерывной записи.
//
// Ошибка, которую он ловит (стенд 28.12.2026, «забор», «на гараже», «кухня»):
// камера не пишется, а в каталоге архива лежит фрагмент прошлого запуска.
// Проверка «фрагмент не закрывается» принимала его за текущий, гасила только
// что запущенный ffmpeg, а сам файл так и не забирался — в архив не попадало
// ни одной записи, хотя режим «всегда» включён.
func TestArchiveContinuousTakesStaleLeftover(t *testing.T) {
	dir := t.TempDir()
	camID := uuid.New()
	camDir := filepath.Join(dir, "archive", camID.String())
	if err := os.MkdirAll(camDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stale := filepath.Join(camDir, "clip_20261226_224559.mp4")
	if err := os.WriteFile(stale, []byte("незакрытый mp4"), 0o644); err != nil {
		t.Fatalf("write stale: %v", err)
	}

	mgr := &RecordingManager{
		settings: staleSettingsStub{camID: camID},
		recorder: NewRecorderService(dir, nil),
		cameras:  noStreamStub{},
	}
	mgr.ArchiveContinuous(context.Background())

	// Файл забирается как остаток прошлого запуска: битый — удаляется,
	// целый — ушёл бы в архив. Раньше он оставался на месте и блокировал
	// запись камеры навсегда.
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("остаток прошлого запуска должен быть забран с диска, stat err = %v", err)
	}
}
