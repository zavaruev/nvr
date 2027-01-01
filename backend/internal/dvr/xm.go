package dvr

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Протокол DVRIP (Xiongmai, он же «Sofia»).
//
// Пакет — заголовок в 20 байт и кусок JSON (или двоичные данные потока):
//
//	0      magic 0xFF
//	1      версия 0x01
//	2..3   резерв
//	4..7   идентификатор сессии (uint32, little-endian)
//	8..11  номер сообщения (uint32, little-endian)
//	12     сколько всего пакетов в сообщении (0 — один)
//	13     номер этого пакета
//	14..15 тип сообщения (uint16, little-endian)
//	16..19 длина полезной части (uint32, little-endian)
//
// Номера сообщений — те же, что в открытых реализациях протокола: вход
// 1000/1001, сведения об устройстве 1020/1021, поиск файлов 1440/1441,
// запрос времени 1452/1453.

const (
	xmMagic      = 0xFF
	xmVersion    = 0x01
	xmHeaderSize = 20
	// xmMaxBody — предел полезной части одного пакета: большие ответы
	// устройство режет на части.
	xmMaxBody = 32768

	xmTypeLogin        = 1000
	xmTypeLoginReply   = 1001
	xmTypeLogout       = 1002
	xmTypeLogoutReply  = 1003
	xmTypeGetInfo      = 1020
	xmTypeGetInfoReply = 1021
	xmTypeFileQuery    = 1440
	xmTypeFileReply    = 1441
	xmTypeGetTime      = 1452
	xmTypeGetTimeReply = 1453

	// xmLayoutTime — как устройство пишет время в JSON: локальное время без
	// пояса. Пояс у регистратора свой, поэтому результат привязываем к
	// локальному поясу сервера: устройства парка живут в том же времени.
	xmLayoutTime = "2006-01-02 15:04:05"

	// xmStatusOK — «Ret» успешного ответа.
	xmStatusOK = 100
	// xmStatusLastPage / xmStatusPartial / xmStatusEmpty — коды поиска
	// файлов: всё нашли, нашли часть (есть ещё), ничего не нашли.
	xmStatusLastPage = 110
	xmStatusPartial  = 111
	xmStatusEmpty    = 119

	// xmMaxFilePages — сколько страниц файлового поиска тянем за один вызов.
	// Ограничение от бесконечного цикла, если устройство отдаёт «есть ещё».
	xmMaxFilePages = 40
)

// xmAlphabet — алфавит, которым XM «хеширует» пароль: MD5 раскладывается на
// пары байт, и каждая пара превращается в символ по индексу суммы.
const xmAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// xmmd5 — тот самый пароль для входа: MD5 от пароля, сжатый в 8 символов.
func xmmd5(password string) string {
	sum := md5.Sum([]byte(password))
	out := make([]byte, 0, 8)
	for i := 0; i+1 < len(sum) && len(out) < 8; i += 2 {
		idx := (int(sum[i]) + int(sum[i+1])) % len(xmAlphabet)
		out = append(out, xmAlphabet[idx])
	}
	return string(out)
}

// xmHex — число, которое устройство пишет то строкой «0x...», то числом.
//
// Так у XM везде, где значение приходит из прошивки «в шестнадцатеричном
// виде»: размеры файлов, объёмы разделов. Разбирать строго — значит терять
// поля, если прошивка ведёт себя иначе.
type xmHex int64

func (h *xmHex) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(bytes.TrimSpace(data)), `"`)
	if s == "" || s == "null" {
		*h = 0
		return nil
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseInt(s[2:], 16, 64)
		if err != nil {
			return fmt.Errorf("dvr: не разобрать число %q: %w", s, err)
		}
		*h = xmHex(v)
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("dvr: не разобрать число %q: %w", s, err)
	}
	*h = xmHex(v)
	return nil
}

// xmPacket — один пакет DVRIP.
type xmPacket struct {
	session uint32
	number  uint32
	total   uint8
	index   uint8
	typ     uint16
	payload []byte
}

func xmReadPacket(r io.Reader) (xmPacket, error) {
	var head [xmHeaderSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return xmPacket{}, err
	}
	if head[0] != xmMagic {
		return xmPacket{}, fmt.Errorf("dvr: неожиданное начало пакета 0x%02X", head[0])
	}
	pkt := xmPacket{
		session: binary.LittleEndian.Uint32(head[4:8]),
		number:  binary.LittleEndian.Uint32(head[8:12]),
		total:   head[12],
		index:   head[13],
		typ:     binary.LittleEndian.Uint16(head[14:16]),
	}
	length := binary.LittleEndian.Uint32(head[16:20])
	if length > xmMaxBody {
		return xmPacket{}, fmt.Errorf("dvr: пакет слишком длинный: %d байт", length)
	}
	pkt.payload = make([]byte, length)
	if _, err := io.ReadFull(r, pkt.payload); err != nil {
		return xmPacket{}, err
	}
	return pkt, nil
}

func xmWritePackets(w io.Writer, session, number uint32, typ uint16, body []byte) error {
	chunks := make([][]byte, 0, 1)
	for len(body) > xmMaxBody {
		chunks = append(chunks, body[:xmMaxBody])
		body = body[xmMaxBody:]
	}
	chunks = append(chunks, body)

	for i, chunk := range chunks {
		var head [xmHeaderSize]byte
		head[0] = xmMagic
		head[1] = xmVersion
		binary.LittleEndian.PutUint32(head[4:8], session)
		binary.LittleEndian.PutUint32(head[8:12], number)
		if len(chunks) > 1 {
			head[12] = uint8(len(chunks))
			head[13] = uint8(i)
		}
		binary.LittleEndian.PutUint16(head[14:16], typ)
		binary.LittleEndian.PutUint32(head[16:20], uint32(len(chunk)))
		if _, err := w.Write(head[:]); err != nil {
			return err
		}
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
	return nil
}

// xmClient — соединение с одним регистратором XM.
type xmClient struct {
	conn    net.Conn
	mu      sync.Mutex
	session uint32
	number  uint32
	timeout time.Duration
	// channels — сколько каналов насчитал сам регистратор при входе.
	channels int
}

func openXM(cfg Config) (*xmClient, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("dvr: связь с %s: %w", addr, err)
	}
	c := &xmClient{conn: conn, timeout: timeout}
	if err := c.login(cfg.Username, cfg.Password); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// login выполняет вход и запоминает идентификатор сессии.
func (c *xmClient) login(username, password string) error {
	req := map[string]any{
		"EncryptType": "MD5",
		"LoginType":   "DVRIP-Web",
		"PassWord":    xmmd5(password),
		"UserName":    username,
	}
	var reply struct {
		Ret           int    `json:"Ret"`
		SessionID     string `json:"SessionID"`
		ChannelNum    int    `json:"ChannelNum"`
		ExtraChannel  int    `json:"ExtraChannel"`
		DeviceType    string `json:"DeviceType "`
		DeviceTypeAlt string `json:"DeviceType"`
	}
	if err := c.call(context.Background(), xmTypeLogin, req, xmTypeLoginReply, &reply); err != nil {
		return err
	}
	if reply.Ret != xmStatusOK {
		switch reply.Ret {
		case 106, 203, 204:
			return fmt.Errorf("dvr: неверный логин или пароль (код %d)", reply.Ret)
		default:
			return fmt.Errorf("dvr: вход отклонён (код %d)", reply.Ret)
		}
	}
	session, err := xmParseSession(reply.SessionID)
	if err != nil {
		return err
	}
	c.session = session
	c.channels = reply.ChannelNum
	return nil
}

func xmParseSession(s string) (uint32, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseUint(s[2:], 16, 32)
		if err != nil {
			return 0, fmt.Errorf("dvr: не разобрать идентификатор сессии %q", s)
		}
		return uint32(v), nil
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("dvr: не разобрать идентификатор сессии %q", s)
	}
	return uint32(v), nil
}

func (c *xmClient) sessionHex() string {
	return fmt.Sprintf("0x%08X", c.session)
}

// call отправляет запрос и ждёт ответ нужного типа.
func (c *xmClient) call(ctx context.Context, typ uint16, request any, replyType uint16, reply any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("dvr: собрать запрос: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.number += 2
	number := c.number
	if err := xmWritePackets(c.conn, c.session, number, typ, body); err != nil {
		return fmt.Errorf("dvr: отправить запрос: %w", err)
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.timeout)
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("dvr: срок чтения: %w", err)
	}

	// Ответ может прийти несколькими пакетами: устройство режет большие
	// списки файлов на части по 32 КБ.
	parts := make(map[uint8][]byte)
	need := 0
	for {
		pkt, err := xmReadPacket(c.conn)
		if err != nil {
			return fmt.Errorf("dvr: чтение ответа: %w", err)
		}
		// Пакеты не нашего запроса пропускаем: DVRIP не обещает, что ответ
		// придёт первым, а устройство ещё и шлёт свои уведомления.
		if pkt.number&^1 != number&^1 || pkt.typ != replyType {
			continue
		}
		if pkt.total == 0 {
			return xmDecode(pkt.payload, reply)
		}
		if need == 0 {
			need = int(pkt.total)
		}
		parts[pkt.index] = pkt.payload
		if len(parts) < need {
			continue
		}
		var joined bytes.Buffer
		for i := 0; i < need; i++ {
			chunk, ok := parts[uint8(i)]
			if !ok {
				return fmt.Errorf("dvr: в ответе не хватает части %d", i)
			}
			joined.Write(chunk)
		}
		return xmDecode(joined.Bytes(), reply)
	}
}

func xmDecode(data []byte, out any) error {
	// В хвосте ответа устройство оставляет нули и обратные слэши — JSON
	// этого не переживёт.
	data = bytes.TrimRight(data, "\x00\\")
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("dvr: разобрать ответ: %w", err)
	}
	return nil
}

// Info читает сведения об устройстве и его часы.
func (c *xmClient) Info(ctx context.Context) (Info, error) {
	var sys struct {
		Ret        int `json:"Ret"`
		SystemInfo *struct {
			SerialNo        string `json:"SerialNo"`
			SoftWareVersion string `json:"SoftWareVersion"`
			HardWareVersion string `json:"HardWareVersion"`
			HardWare        string `json:"HardWare"`
			VideoInChannel  int    `json:"VideoInChannel"`
		} `json:"SystemInfo"`
	}
	req := map[string]any{"Name": "SystemInfo", "SessionID": c.sessionHex()}
	if err := c.call(ctx, xmTypeGetInfo, req, xmTypeGetInfoReply, &sys); err != nil {
		return Info{}, err
	}
	if sys.Ret != xmStatusOK {
		return Info{}, fmt.Errorf("dvr: сведения об устройстве недоступны (код %d)", sys.Ret)
	}

	info := Info{
		Vendor:   VendorXiongmai,
		Channels: c.channels,
	}
	if sys.SystemInfo != nil {
		info.Serial = sys.SystemInfo.SerialNo
		info.Firmware = sys.SystemInfo.SoftWareVersion
		info.Model = sys.SystemInfo.HardWare
		if info.Model == "" {
			info.Model = sys.SystemInfo.HardWareVersion
		}
		// Сколько каналов отдаёт сам регистратор, верить не всегда можно (у
		// XM поле VideoInChannel бывает нулём у аналоговых моделей), но как
		// запасное значение годится.
		if info.Channels == 0 && sys.SystemInfo.VideoInChannel > 0 {
			info.Channels = sys.SystemInfo.VideoInChannel
		}
	}

	// Часы: нужны, чтобы оператор видел расхождение с настоящим временем, а
	// таймлайн архива регистратора строился по времени устройства.
	if t, err := c.time(ctx); err == nil {
		info.Time = t
	}
	return info, nil
}

// time читает часы регистратора.
func (c *xmClient) time(ctx context.Context) (time.Time, error) {
	var reply struct {
		Ret  int    `json:"Ret"`
		Time string `json:"OPTimeQuery"`
	}
	req := map[string]any{"Name": "OPTimeQuery", "SessionID": c.sessionHex()}
	if err := c.call(ctx, xmTypeGetTime, req, xmTypeGetTimeReply, &reply); err != nil {
		return time.Time{}, err
	}
	if reply.Ret != xmStatusOK || strings.TrimSpace(reply.Time) == "" {
		return time.Time{}, fmt.Errorf("dvr: часы устройства недоступны (код %d)", reply.Ret)
	}
	return time.ParseInLocation(xmLayoutTime, reply.Time, time.Local)
}

// Channels читает состояние видеоканалов (WorkState).
func (c *xmClient) Channels(ctx context.Context) ([]Channel, error) {
	var reply struct {
		Ret       int `json:"Ret"`
		WorkState *struct {
			ChannelState []struct {
				Bitrate int  `json:"Bitrate"`
				Record  bool `json:"Record"`
			} `json:"ChannelState"`
		} `json:"WorkState"`
	}
	req := map[string]any{"Name": "WorkState", "SessionID": c.sessionHex()}
	if err := c.call(ctx, xmTypeGetInfo, req, xmTypeGetInfoReply, &reply); err != nil {
		return nil, err
	}
	if reply.Ret != xmStatusOK {
		return nil, fmt.Errorf("dvr: состояние каналов недоступно (код %d)", reply.Ret)
	}
	if reply.WorkState == nil {
		return nil, nil
	}
	out := make([]Channel, 0, len(reply.WorkState.ChannelState))
	for i, ch := range reply.WorkState.ChannelState {
		// Битрейт приходит в кбит/с; ноль означает, что потока нет — камера
		// не подключена или выключена.
		out = append(out, Channel{
			Number:    i,
			Online:    ch.Bitrate > 0,
			Recording: ch.Record,
			Bitrate:   ch.Bitrate,
		})
	}
	return out, nil
}

// Disks читает разделы дисков (StorageInfo).
func (c *xmClient) Disks(ctx context.Context) ([]Disk, error) {
	var reply struct {
		Ret     int `json:"Ret"`
		Storage []struct {
			Number int `json:"PlysicalNo"` // именно так, с опечаткой в прошивке
			Parts  []struct {
				Current bool  `json:"IsCurrent"`
				Status  int   `json:"Status"`
				Total   xmHex `json:"TotalSpace"`
				Free    xmHex `json:"RemainSpace"`
			} `json:"Partition"`
		} `json:"StorageInfo"`
	}
	req := map[string]any{"Name": "StorageInfo", "SessionID": c.sessionHex()}
	if err := c.call(ctx, xmTypeGetInfo, req, xmTypeGetInfoReply, &reply); err != nil {
		return nil, err
	}
	if reply.Ret != xmStatusOK {
		return nil, fmt.Errorf("dvr: сведения о дисках недоступны (код %d)", reply.Ret)
	}

	// Пустые разделы не отдаём: у регистратора без диска приходят четыре
	// раздела с нулями, и показывать их как «диск есть» нельзя.
	// TotalSpace и RemainSpace — в мегабайтах.
	out := make([]Disk, 0, len(reply.Storage))
	for _, disk := range reply.Storage {
		for _, part := range disk.Parts {
			size := int64(part.Total)
			if size <= 0 {
				continue
			}
			out = append(out, Disk{
				Number: disk.Number,
				SizeMB: size,
				FreeMB: int64(part.Free),
				Ready:  size > 0,
			})
		}
	}
	return out, nil
}

// Files ищет записи в архиве регистратора за указанное окно.
func (c *xmClient) Files(ctx context.Context, channel int, from, to time.Time) ([]File, error) {
	var out []File
	// Поиск отдаёт страницы: если устройство сказало «есть ещё», просим
	// следующую порцию, начиная с конца последней.
	for page := 0; page < xmMaxFilePages; page++ {
		files, more, err := c.filesPage(ctx, channel, from, to)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
		if !more || len(files) == 0 {
			break
		}
		next := files[len(files)-1].End
		if !next.After(from) {
			break
		}
		from = next
	}
	return out, nil
}

// filesPage — один запрос OPFileQuery. Второй результат — «есть ещё».
func (c *xmClient) filesPage(ctx context.Context, channel int, from, to time.Time) ([]File, bool, error) {
	req := map[string]any{
		"Name":      "OPFileQuery",
		"SessionID": c.sessionHex(),
		"OPFileQuery": map[string]any{
			"BeginTime": from.Format(xmLayoutTime),
			"EndTime":   to.Format(xmLayoutTime),
			"Channel":   channel,
			"Event":     "*",
			"Type":      "h264",
		},
	}
	var reply struct {
		Ret   int             `json:"Ret"`
		Files json.RawMessage `json:"OPFileQuery"`
	}
	if err := c.call(ctx, xmTypeFileQuery, req, xmTypeFileReply, &reply); err != nil {
		return nil, false, err
	}
	switch reply.Ret {
	case xmStatusEmpty:
		return nil, false, nil
	case xmStatusOK, xmStatusLastPage, xmStatusPartial:
	default:
		return nil, false, fmt.Errorf("dvr: поиск записей отклонён (код %d)", reply.Ret)
	}

	raw := bytes.TrimSpace(reply.Files)
	// Пустой результат устройство отдаёт и как отсутствие поля, и как
	// пустую строку вместо массива.
	if len(raw) == 0 || string(raw) == "null" || string(raw) == `""` {
		return nil, false, nil
	}
	var items []struct {
		FileName   string `json:"FileName"`
		DiskNo     int    `json:"DiskNo"`
		SerialNo   int    `json:"SerialNo"`
		FileLength xmHex  `json:"FileLength"`
		BeginTime  string `json:"BeginTime"`
		EndTime    string `json:"EndTime"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false, fmt.Errorf("dvr: разобрать список записей: %w", err)
	}

	files := make([]File, 0, len(items))
	for _, it := range items {
		start, err := time.ParseInLocation(xmLayoutTime, it.BeginTime, time.Local)
		if err != nil {
			continue
		}
		end, err := time.ParseInLocation(xmLayoutTime, it.EndTime, time.Local)
		if err != nil || !end.After(start) {
			end = start
		}
		files = append(files, File{
			Channel: channel,
			Name:    it.FileName,
			Start:   start,
			End:     end,
			// Размер устройство пишет в килобайтах.
			Size: int64(it.FileLength) * 1024,
			Disk: it.DiskNo,
			Part: it.SerialNo,
		})
	}
	return files, reply.Ret == xmStatusPartial, nil
}

// Close завершает сессию и закрывает соединение.
func (c *xmClient) Close() error {
	req := map[string]any{"Name": "", "SessionID": c.sessionHex()}
	// Выход — вежливость: если устройство не ответило, соединение всё равно
	// закрываем, ошибку наружу не отдаём.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.call(ctx, xmTypeLogout, req, xmTypeLogoutReply, &struct {
		Ret int `json:"Ret"`
	}{})
	return c.conn.Close()
}
