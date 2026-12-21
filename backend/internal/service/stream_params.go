package service

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Фактические параметры потоков камеры (разрешение, кодек, fps).
//
// Берём их из самого потока, а не из настроек камеры: настройки не всегда
// совпадают с тем, что камера реально вещает. У Majestic `fps: 0` означает
// «как у сенсора», у Hikvision/Vivotek частота кадра вообще не видна в
// нашем интерфейсе, а камера при этом может отдавать 46 к/с — оператор
// должен видеть именно то, что идёт в архив и на детекцию.
const (
	// streamParamsTTL — сколько считаем замер актуальным. Настройки камеры
	// меняют руками и редко, а каждый ffprobe — это лишнее RTSP-подключение.
	streamParamsTTL = 10 * time.Minute
	// streamParamsTimeout — сколько ждём ответа по одному потоку. Через
	// go2rtc первый DESCRIBE приходит за 0,2–3 с (проверено на стенде), а
	// камера, которую сейчас никто не смотрит, поднимается дольше — но
	// держать карточку камеры дольше десяти секунд смысла нет, лучше
	// показать «не удалось измерить».
	streamParamsTimeout = 10 * time.Second
	// fpsMeasureWindow — окно замера fps для камер, которые не объявляют
	// частоту кадра в SDP (avg_frame_rate = 0/0). Четыре секунды дают
	// точность лучше ±1 к/с и при этом не задерживают карточку.
	fpsMeasureWindow = 4 * time.Second
)

// StreamQuality — параметры одного потока.
type StreamQuality struct {
	OK     bool    `json:"ok"`
	Codec  string  `json:"codec,omitempty"`
	Width  int     `json:"width,omitempty"`
	Height int     `json:"height,omitempty"`
	FPS    float64 `json:"fps,omitempty"`
	// FPSMeasured — частоту кадра не объявили в SDP, её посчитали по
	// числу кадров за окно замера. Интерфейсу это нужно, чтобы не показывать
	// «0 к/с» там, где замер просто не удался.
	FPSMeasured bool `json:"fps_measured,omitempty"`
	// Detail — причина, по которой параметры не получены.
	Detail string `json:"detail,omitempty"`
}

// StreamParams — параметры обоих потоков камеры.
type StreamParams struct {
	Main StreamQuality `json:"main"`
	Sub  StreamQuality `json:"sub"`
}

// streamParamsEntry — запись кэша замеров.
type streamParamsEntry struct {
	value StreamQuality
	at    time.Time
}

// StreamParams возвращает фактические параметры основного и дополнительного
// потоков камеры.
//
// Потоки проверяются параллельно: последовательный ffprobe занимал бы до
// шести секунд на камеру, а карточку камеры открывают часто.
func (s *CameraService) StreamParams(ctx context.Context, id uuid.UUID) (*StreamParams, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	res := &StreamParams{}
	var wg sync.WaitGroup
	if url := s.paramsURL(cam, false); url != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res.Main = s.cachedQuality(id.String()+":main", url)
		}()
	}
	if url := s.paramsURL(cam, true); url != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res.Sub = s.cachedQuality(id.String()+":sub", url)
		}()
	}
	wg.Wait()
	return res, nil
}

// paramsURL — адрес потока для замера.
//
// Через go2rtc, когда он есть: так замер идёт по уже поднятому соединению с
// камерой, а не открывает второе. У камер с малым объёмом памяти (27 МБ у
// GK7205) лишняя RTSP-сессия заканчивается ответом «453 Live memory budget
// is full» — и замер сам же ломал бы поток, который измеряет.
func (s *CameraService) paramsURL(cam *domain.Camera, sub bool) string {
	source := cam.MainStream
	if source == "" {
		source = cam.RTSPUrl
	}
	if sub {
		source = cam.SubStream
	}
	if source == "" {
		return ""
	}
	if s.go2rtcRTSP != "" {
		name := cam.ID.String()
		if sub {
			name += "_sub"
		}
		return fmt.Sprintf("rtsp://%s/%s", s.go2rtcRTSP, name)
	}
	username, password := credentialsFromSettings(cam.Settings)
	return EmbedCredentials(source, username, password)
}

// cachedQuality отдаёт замер из кэша или делает новый.
//
// Кэш намеренно в памяти процесса, а не в базе: замер нужен только для
// показа, и после перезапуска бэкенда его дешевле повторить, чем держать
// в базе данные, которые устарели.
func (s *CameraService) cachedQuality(key, url string) StreamQuality {
	s.paramsCache.Lock()
	if e, ok := s.paramsCache.items[key]; ok && time.Since(e.at) < streamParamsTTL {
		s.paramsCache.Unlock()
		return e.value
	}
	s.paramsCache.Unlock()

	q := probeQuality(url)

	s.paramsCache.Lock()
	if s.paramsCache.items == nil {
		s.paramsCache.items = make(map[string]streamParamsEntry)
	}
	// Неудачный замер тоже кладём в кэш: иначе каждая перезагрузка
	// карточки офлайн-камеры снова и снова ждала бы десять секунд таймаута.
	s.paramsCache.items[key] = streamParamsEntry{value: q, at: time.Now()}
	s.paramsCache.Unlock()
	return q
}

// probeQuality измеряет один поток.
func probeQuality(url string) StreamQuality {
	ctx, cancel := context.WithTimeout(context.Background(), streamParamsTimeout)
	defer cancel()

	p, code, _ := probeRTSP(ctx, url)
	if code != "" {
		return StreamQuality{Detail: code}
	}

	q := StreamQuality{
		OK:     true,
		Codec:  strings.ToUpper(p.VideoCodec),
		Width:  p.Width,
		Height: p.Height,
		FPS:    parseFrameRate(p.FPS),
	}
	// Часть камер (Vivotek, Beward, часть Hikvision) в SDP частоту кадра не
	// объявляет — ffprobe показывает 0/0. Тогда считаем кадры за окно:
	// именно на этих камерах fps обычно и оказывается неожиданным.
	if q.FPS == 0 {
		if measured := measureFPS(ctx, url); measured > 0 {
			q.FPS = measured
			q.FPSMeasured = true
		}
	}
	return q
}

// parseFrameRate переводит avg_frame_rate ("20/1", "30000/1001") в число.
func parseFrameRate(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	num, den, ok := strings.Cut(raw, "/")
	n, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}
	if !ok {
		return roundFPS(n)
	}
	d, err := strconv.ParseFloat(den, 64)
	if err != nil || d == 0 {
		return 0
	}
	return roundFPS(n / d)
}

// roundFPS округляет до одного знака: 29,97 к/с — это факт о камере,
// а 29,97002997 — шум замера.
func roundFPS(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}

// measureFPS считает кадры за окно замера по меткам времени пакетов.
//
// Пакеты, а не кадры: разбор кадров требует декодирования потока, а это
// лишняя нагрузка. Для H.264 один пакет — один кадр.
func measureFPS(ctx context.Context, url string) float64 {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-rtsp_transport", "tcp",
		"-select_streams", "v:0",
		"-read_intervals", fmt.Sprintf("%%+%d", int(fpsMeasureWindow.Seconds())),
		"-show_entries", "packet=pts_time",
		"-of", "csv=p=0",
		url,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}

	first, last := 0.0, 0.0
	count := 0
	for _, line := range strings.Split(string(out), "\n") {
		// csv=p=0 добавляет запятую после единственного поля.
		line = strings.TrimSuffix(strings.TrimSpace(line), ",")
		if line == "" || line == "N/A" {
			continue
		}
		pts, err := strconv.ParseFloat(line, 64)
		if err != nil {
			continue
		}
		if count == 0 {
			first = pts
		}
		last = pts
		count++
	}
	if count < 2 || last <= first {
		return 0
	}
	return roundFPS(float64(count-1) / (last - first))
}
