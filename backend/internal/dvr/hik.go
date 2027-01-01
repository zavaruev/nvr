package dvr

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nvr/backend/internal/httpdigest"
)

// Hikvision NVR/DVR по ISAPI.
//
// У Hikvision свой HTTP-API (ISAPI) с Digest-авторизацией: сведения об
// устройстве, список IP-каналов и их состояние, диски и поиск записей по
// трекам. Поток канала берётся по обычному RTSP:
// /Streaming/Channels/<канал>01 (основной) и ...02 (дополнительный), где
// <канал> — номер канала с единицы (канал 2 → 201/202).
//
// Отличия от XM, которые видны в карточке регистратора:
//   - каналы нумеруются с единицы (id 1..N), у нас — с нуля;
//   - признак записи — это «трек включён» (расписание записи), а не факт
//     записи в эту секунду: у NVR расписание включено всегда, даже если
//     камера сейчас не на связи;
//   - у записи архива нет имени файла, зато есть готовый адрес
//     воспроизведения (rtsp://.../Streaming/tracks/201?starttime=...).

const (
	hikPathDeviceInfo = "/ISAPI/System/deviceInfo"
	hikPathTime       = "/ISAPI/System/time"
	hikPathChannels   = "/ISAPI/ContentMgmt/InputProxy/channels"
	hikPathStatus     = "/ISAPI/ContentMgmt/InputProxy/channels/status"
	hikPathStorage    = "/ISAPI/ContentMgmt/Storage"
	hikPathTracks     = "/ISAPI/ContentMgmt/record/tracks"
	hikPathSearch     = "/ISAPI/ContentMgmt/search"

	// hikSearchPage — сколько записей просим за один поиск. У Hikvision
	// ответ ограничен этим числом, остальное добирается следующими
	// запросами со смещением.
	hikSearchPage = 100
	// hikMaxSearchPages — предел страниц поиска, чтобы не зациклиться, если
	// устройство отдаёт «есть ещё» бесконечно.
	hikMaxSearchPages = 40

	// hikLayoutTime — как устройство понимает время: своё локальное, без
	// пояса. Если послать время с поясом, часть прошивок отбрасывает его и
	// трактует значение как локальное — тогда окно поиска уезжает на
	// разницу поясов.
	hikLayoutTime = "2006-01-02T15:04:05"
)

// hikClient — доступ к NVR/DVR Hikvision по ISAPI.
type hikClient struct {
	base   string
	client *http.Client
	user   string
	pass   string
}

func openHik(cfg Config) (*hikClient, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	port := cfg.Port
	if port == 0 {
		port = 80
	}
	return &hikClient{
		base:   "http://" + net.JoinHostPort(cfg.Host, strconv.Itoa(port)),
		client: &http.Client{Timeout: timeout},
		user:   cfg.Username,
		pass:   cfg.Password,
	}, nil
}

// get выполняет GET к ISAPI с Digest-авторизацией.
func (c *hikClient) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, fmt.Errorf("hik: запрос %s: %w", path, err)
	}
	return c.do(req, path)
}

// postXML отправляет XML на ISAPI (поиск записей) с Digest-авторизацией.
func (c *hikClient) postXML(ctx context.Context, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path,
		strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("hik: запрос %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/xml")
	return c.do(req, path)
}

func (c *hikClient) do(req *http.Request, path string) ([]byte, error) {
	resp, err := httpdigest.DoAuth(c.client, req, c.user, c.pass)
	if err != nil {
		return nil, fmt.Errorf("hik: %s: %w", path, err)
	}
	defer resp.Body.Close()
	// Ответы ISAPI небольшие (единицы килобайт), но список треков бывает
	// длинным — четыре мегабайта с запасом.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("hik: чтение %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hik: %s: ответ %d", path, resp.StatusCode)
	}
	// Ошибку устройства ISAPI отдаёт в XML со статусом 200: проверяем, что
	// это не ResponseStatus.
	if len(body) > 0 && strings.Contains(string(headBytes(body, 200)), "<ResponseStatus") {
		return nil, fmt.Errorf("hik: %s: устройство вернуло отказ", path)
	}
	return body, nil
}

// headBytes возвращает первые n байт среза — для дешёвой проверки начала
// ответа без копирования всего тела.
func headBytes(b []byte, n int) []byte {
	if len(b) < n {
		return b
	}
	return b[:n]
}

// Info читает сведения об устройстве и его часы.
func (c *hikClient) Info(ctx context.Context) (Info, error) {
	body, err := c.get(ctx, hikPathDeviceInfo)
	if err != nil {
		return Info{}, err
	}
	var doc struct {
		DeviceName string `xml:"deviceName"`
		Model      string `xml:"model"`
		Serial     string `xml:"serialNumber"`
		Firmware   string `xml:"firmwareVersion"`
	}
	if err := xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), body...), &doc); err != nil {
		return Info{}, fmt.Errorf("hik: разобрать сведения об устройстве: %w", err)
	}
	info := Info{
		Vendor:   VendorHikvision,
		Model:    doc.Model,
		Firmware: doc.Firmware,
		Serial:   doc.Serial,
	}
	if t, err := c.time(ctx); err == nil {
		info.Time = t
	}
	return info, nil
}

// time читает часы регистратора (ISAPI отдаёт локальное время со смещением).
func (c *hikClient) time(ctx context.Context) (time.Time, error) {
	body, err := c.get(ctx, hikPathTime)
	if err != nil {
		return time.Time{}, err
	}
	var doc struct {
		LocalTime string `xml:"localTime"`
	}
	if err := xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), body...), &doc); err != nil {
		return time.Time{}, fmt.Errorf("hik: разобрать время: %w", err)
	}
	if strings.TrimSpace(doc.LocalTime) == "" {
		return time.Time{}, fmt.Errorf("hik: время устройства пустое")
	}
	t, err := time.Parse(time.RFC3339, doc.LocalTime)
	if err != nil {
		return time.Time{}, fmt.Errorf("hik: разобрать время %q: %w", doc.LocalTime, err)
	}
	return t, nil
}

// Channels читает список IP-каналов и их состояние.
//
// У NVR Hikvision каналы — это «прокси-каналы» (InputProxy): к NVR
// подключены IP-камеры, и номер канала у него с единицы. Признак записи
// берётся из списка треков: «трек включён» означает, что запись по
// расписанию для канала настроена.
func (c *hikClient) Channels(ctx context.Context) ([]Channel, error) {
	listBody, err := c.get(ctx, hikPathChannels)
	if err != nil {
		return nil, err
	}
	var list struct {
		Channels []struct {
			ID   int    `xml:"id"`
			Name string `xml:"name"`
			IP   string `xml:"sourceInputPortDescriptor>ipAddress"`
		} `xml:"InputProxyChannel"`
	}
	if err := xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), listBody...), &list); err != nil {
		return nil, fmt.Errorf("hik: разобрать каналы: %w", err)
	}

	// Состояние каждого канала: онлайн или нет. Ошибку не считаем отказом
	// опроса — без него каналы всё равно известны, просто без статуса.
	online := map[int]bool{}
	if stBody, err := c.get(ctx, hikPathStatus); err == nil {
		var st struct {
			Status []struct {
				ID     int  `xml:"id"`
				Online bool `xml:"online"`
			} `xml:"InputProxyChannelStatus"`
		}
		if xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), stBody...), &st) == nil {
			for _, s := range st.Status {
				online[s.ID] = s.Online
			}
		}
	}

	// Треки: включена ли запись и какой у нее битрейт. Устройства без
	// поддержки этого пути просто не дадут списка — не беда.
	type track struct {
		bitrate   int
		recording bool
	}
	tracks := map[int]track{}
	if trBody, err := c.get(ctx, hikPathTracks); err == nil {
		var tr struct {
			Items []struct {
				Channel     int    `xml:"Channel"`
				Enable      bool   `xml:"Enable"`
				Description string `xml:"Description"`
			} `xml:"Track"`
		}
		if xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), trBody...), &tr) == nil {
			for _, it := range tr.Items {
				// Channel в треке — 101, 201, ...: номер канала, умноженный на
				// 100, плюс номер потока.
				ch := it.Channel / 100
				if ch <= 0 {
					continue
				}
				t := track{bitrate: hikParseBitrate(it.Description), recording: it.Enable}
				// Для канала храним сведения основного потока (…01).
				if it.Channel%100 == 1 || tracks[ch].bitrate == 0 {
					tracks[ch] = t
				}
			}
		}
	}

	out := make([]Channel, 0, len(list.Channels))
	for _, item := range list.Channels {
		if item.ID <= 0 {
			continue
		}
		tr := tracks[item.ID]
		ch := Channel{
			// Номер канала у нас везде с нуля, как у XM: в карточке он
			// показывается как «Канал N+1».
			Number:  item.ID - 1,
			Name:    strings.TrimSpace(item.Name),
			Online:  online[item.ID],
			Bitrate: tr.bitrate,
		}
		out = append(out, ch)
	}

	// Идёт ли запись прямо сейчас. Поле Enable в описании трека у NVR всегда
	// false, даже когда архив пишется (проверено на DS-7632NI: у всех
	// треков false, а записи в архиве есть), поэтому смотрим факт: есть ли
	// запись за последние минуты. Спрашиваем только каналы на связи —
	// остальные всё равно не пишутся, и лишние запросы к устройству не
	// нужны.
	now := time.Now()
	recentFrom := now.Add(-3 * time.Minute)
	for i := range out {
		if !out[i].Online {
			continue
		}
		files, _, err := c.searchPage(ctx, (out[i].Number+1)*100+1, recentFrom, now.Add(time.Minute), 0)
		if err != nil {
			continue
		}
		if len(files) > 0 {
			out[i].Recording = true
		}
	}
	return out, nil
}

// hikBitrateRe — «bitrate=8192 kbps» в описании трека.
var hikBitrateRe = regexp.MustCompile(`bitrate=(\d+)\s*kbps`)

// hikParseBitrate вытаскивает битрейт из описания трека.
func hikParseBitrate(desc string) int {
	m := hikBitrateRe.FindStringSubmatch(desc)
	if len(m) < 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// Disks читает диски регистратора.
func (c *hikClient) Disks(ctx context.Context) ([]Disk, error) {
	body, err := c.get(ctx, hikPathStorage)
	if err != nil {
		return nil, err
	}
	var doc struct {
		HDDList []struct {
			ID        int    `xml:"id"`
			Status    string `xml:"status"`
			Capacity  int64  `xml:"capacity"`
			FreeSpace int64  `xml:"freeSpace"`
		} `xml:"hddList>hdd"`
	}
	if err := xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), body...), &doc); err != nil {
		return nil, fmt.Errorf("hik: разобрать диски: %w", err)
	}

	// Разъём без диска устройство тоже перечисляет — status notexist и
	// нулевой объём. Показывать его как «диск есть» нельзя.
	out := make([]Disk, 0, len(doc.HDDList))
	for _, h := range doc.HDDList {
		if h.Capacity <= 0 || strings.EqualFold(h.Status, "notexist") {
			continue
		}
		out = append(out, Disk{
			Number: h.ID - 1,
			SizeMB: h.Capacity,
			FreeMB: h.FreeSpace,
			Ready:  strings.EqualFold(h.Status, "ok"),
		})
	}
	return out, nil
}

// Files ищет записи канала за указанное окно.
//
// У Hikvision записи ищутся по треку: <канал>*100+1 — основной поток
// (канал 2 → 201). В ответе нет имени файла, зато есть готовый адрес
// воспроизведения по RTSP — его и сохраняем.
func (c *hikClient) Files(ctx context.Context, channel int, from, to time.Time) ([]File, error) {
	trackID := (channel+1)*100 + 1
	var out []File

	offset := 0
	for page := 0; page < hikMaxSearchPages; page++ {
		items, total, err := c.searchPage(ctx, trackID, from, to, offset)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		offset += len(items)
		// Устройство отдало всё, что было: либо пусто, либо меньше страницы.
		if len(items) == 0 || len(items) < hikSearchPage || offset >= total {
			break
		}
	}
	return out, nil
}

func (c *hikClient) searchPage(ctx context.Context, trackID int, from, to time.Time, offset int) ([]File, int, error) {
	body := []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<CMSearchDescription xmlns="http://www.hikvision.com/ver20/XMLSchema" version="1.0">
  <searchID>%s</searchID>
  <trackList><trackID>%d</trackID></trackList>
  <timeSpanList><timeSpan>
    <startTime>%s</startTime>
    <endTime>%s</endTime>
  </timeSpan></timeSpanList>
  <maxResults>%d</maxResults>
  <searchResultPostion>%d</searchResultPostion>
  <metadataList><metadataDescriptor>//recordType.meta.std-cgi.com</metadataDescriptor></metadataList>
</CMSearchDescription>`,
		hikSearchID(), trackID,
		from.In(time.Local).Format(hikLayoutTime), to.In(time.Local).Format(hikLayoutTime),
		hikSearchPage, offset))

	reply, err := c.postXML(ctx, hikPathSearch, body)
	if err != nil {
		return nil, 0, err
	}
	var res struct {
		Strg         string `xml:"responseStatusStrg"`
		NumOfMatches int    `xml:"numOfMatches"`
		Matches      []struct {
			TrackID     string `xml:"trackID"`
			StartTime   string `xml:"timeSpan>startTime"`
			EndTime     string `xml:"timeSpan>endTime"`
			PlaybackURI string `xml:"mediaSegmentDescriptor>playbackURI"`
		} `xml:"matchList>searchMatchItem"`
	}
	if err := xml.Unmarshal(append([]byte("<?xml version=\"1.0\"?>"), reply...), &res); err != nil {
		return nil, 0, fmt.Errorf("hik: разобрать результат поиска: %w", err)
	}

	out := make([]File, 0, len(res.Matches))
	for _, m := range res.Matches {
		start, err1 := hikParseTime(m.StartTime)
		end, err2 := hikParseTime(m.EndTime)
		if err1 != nil || err2 != nil || !end.After(start) {
			continue
		}
		out = append(out, File{
			Channel: trackID/100 - 1,
			// Имени файла устройство не даёт — собираем узнаваемое из
			// трека и начала записи.
			Name:  fmt.Sprintf("track%d_%s", trackID, start.Format("20060102T150405")),
			Start: start,
			End:   end,
			Size:  hikURISize(m.PlaybackURI),
			URI:   m.PlaybackURI,
		})
	}
	return out, res.NumOfMatches, nil
}

// hikURISize вытаскивает размер записи из адреса воспроизведения
// (…&size=20870964).
func hikURISize(uri string) int64 {
	idx := strings.Index(uri, "size=")
	if idx < 0 {
		return 0
	}
	rest := uri[idx+len("size="):]
	if amp := strings.IndexAny(rest, "&\""); amp >= 0 {
		rest = rest[:amp]
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// hikSearchID — идентификатор поиска для CMSearchDescription: устройство
// ждёт его в фигурных скобках, как UUID.
func hikSearchID() string {
	return "{11111111-2222-3333-4444-555555555555}"
}

// Close ничего не закрывает: HTTP-клиент держит соединения сам.
func (c *hikClient) Close() error { return nil }

// hikParseTime разбирает время записи из ответа NVR.
//
// Устройство пишет время в своём локальном поясе, но с суффиксом «Z»: на
// NVR в Москве запись 09:26 приходит как «09:26:23Z». Читать это как UTC —
// значит сдвинуть архив на разницу поясов (на три часа), и оператор искал бы
// запись не на той строке шкалы. Поэтому пояс отбрасываем и берём время в
// локальном поясе сервера — так же, как его понимает само устройство.
func hikParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("hik: пустое время")
	}
	if len(s) >= len(hikLayoutTime) {
		if t, err := time.ParseInLocation(hikLayoutTime, s[:len(hikLayoutTime)], time.Local); err == nil {
			return t, nil
		}
	}
	return time.Parse(time.RFC3339, s)
}
