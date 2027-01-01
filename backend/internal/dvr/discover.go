package dvr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"syscall"
	"time"
)

// Поиск регистраторов Xiongmai в сети.
//
// У протокола есть отдельная служба обнаружения: на широковещательный адрес
// порта 34569 шлётся пустой пакет типа 1530, а устройства отвечают пакетом
// 1531 с теми же сведениями, что обычно отдаёт DHCP-клиент: серийник, MAC,
// имя, адрес, число каналов и порты служб. Пароль не нужен — поэтому поиск
// работает до того, как устройство заведено.
//
// Широковещательный адрес в некоторых сетях не проходит (коммутаторы режут
// broadcast, контейнеры смотрят не в ту подсеть), поэтому поиск умеет и
// адресный перебор: тот же пакет отправляется каждому адресу подсети.

// Заголовок пакета DVRIP, как в xm.go, но здесь нужен только для сборки
// широковещательного запроса: разбор ответа идёт по UDP-датаграмме.
const (
	xmDiscoverPort    = 34569
	xmTypeDiscover    = 1530
	xmTypeDiscoverOK  = 1531
	xmBroadcastTarget = "255.255.255.255"
)

// Found — регистратор, ответивший на поиск в сети.
type Found struct {
	IP string
	// MAC — адрес устройства по его словам; в сети бывает пустым.
	MAC    string
	Serial string
	// Name — имя, заданное на устройстве (HostName), часто пустое.
	Name     string
	Channels int
	// TCPPort — порт DVRIP (обычно 34567), HTTPPort — веб-интерфейса.
	TCPPort  int
	UDPPort  int
	HTTPPort int
}

// DiscoverOptions — что и как искать.
type DiscoverOptions struct {
	// Timeout — сколько ждать ответов. Устройства отвечают за десятки
	// миллисекунд; секунда-две нужны на случай, если ответит не всё.
	Timeout time.Duration
	// Targets — адреса для адресного поиска (например, все адреса подсети).
	// Широковещательный запрос уходит всегда.
	Targets []string
	// NoBroadcast — не слать широковещательный запрос (для проверок, где он
	// мешает, и для сетей, где заведомо есть только адресный список).
	NoBroadcast bool
}

// Discover ищет регистраторы Xiongmai в сети.
//
// Ошибки отдельных адресов не считаются ошибкой поиска: в сети может не быть
// маршрута до части подсети, и это не повод не показать тех, кто ответил.
func Discover(ctx context.Context, opts DiscoverOptions) ([]Found, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	// Служба обнаружения отвечает на порт 34569, а не на адрес отправителя
	// (так устроен протокол XM: устройство считает, что разговаривает со
	// слушающей службой). Поэтому сокет открываем именно на этом порту, а не
	// на произвольном, — и слушаем его, а не просто ждём ответа.
	//
	// SO_BROADCAST нужен, чтобы ушёл широковещательный запрос (без него
	// ядро ответит «permission denied» на адрес 255.255.255.255).
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); e != nil {
				serr = e
			}
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(ctx, "udp4", fmt.Sprintf(":%d", xmDiscoverPort))
	if err != nil {
		return nil, fmt.Errorf("dvr: открыть UDP-порт %d для поиска: %w", xmDiscoverPort, err)
	}
	conn := pc.(*net.UDPConn)
	defer conn.Close()

	packet := buildDiscoverPacket()
	if err := sendDiscover(conn, packet, opts); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	seen := make(map[string]struct{})
	out := make([]Found, 0, 4)

	buf := make([]byte, 2048)
	for {
		if ctx.Err() != nil {
			break
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			break
		}
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			// Истёк срок ожидания — это обычное завершение поиска.
			break
		}
		found, ok := parseDiscoverReply(buf[:n], from.IP.String())
		if !ok {
			continue
		}
		key := found.IP + "|" + found.Serial
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, found)
	}
	return out, nil
}

// buildDiscoverPacket собирает широковещательный запрос: заголовок DVRIP без
// полезной части.
func buildDiscoverPacket() []byte {
	var head [xmHeaderSize]byte
	head[0] = xmMagic
	head[1] = xmVersion
	// сессия и номер — нули: служба обнаружения работает до входа
	// пакеты-фрагменты — не нужны: тело пустое
	head[14] = byte(xmTypeDiscover & 0xFF)
	head[15] = byte(xmTypeDiscover >> 8)
	return head[:]
}

func sendDiscover(conn *net.UDPConn, packet []byte, opts DiscoverOptions) error {
	var lastErr error
	sent := 0

	if !opts.NoBroadcast {
		// Широковещательный запрос — по всем интерфейсам: у сервера их может
		// быть несколько, и регистраторы живут не обязательно в основной сети.
		for _, addr := range broadcastAddrs() {
			dst := &net.UDPAddr{IP: net.ParseIP(addr), Port: xmDiscoverPort}
			if _, err := conn.WriteToUDP(packet, dst); err != nil {
				lastErr = err
				continue
			}
			sent++
		}
	}

	for _, target := range opts.Targets {
		ip := net.ParseIP(target)
		if ip == nil {
			continue
		}
		dst := &net.UDPAddr{IP: ip, Port: xmDiscoverPort}
		if _, err := conn.WriteToUDP(packet, dst); err != nil {
			lastErr = err
			continue
		}
		sent++
	}

	if sent == 0 && lastErr != nil {
		return fmt.Errorf("dvr: поиск в сети: %w", lastErr)
	}
	return nil
}

// broadcastAddrs собирает широковещательные адреса интерфейсов.
//
// Одного 255.255.255.255 мало: если у сервера несколько сетей (или он в
// контейнере), пакет уйдёт только по маршруту по умолчанию, а регистратор
// может стоять в другой. Поэтому добавляем и посчитанный broadcast каждой
// сети.
func broadcastAddrs() []string {
	out := []string{xmBroadcastTarget}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil || len(ipnet.Mask) != 4 {
				continue
			}
			ip := ipnet.IP.To4()
			mask := ipnet.Mask
			bcast := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				bcast[i] = ip[i] | ^mask[i]
			}
			// Свой адрес сети не нужен, и петля тоже.
			if bcast.Equal(ip) || bcast.IsUnspecified() {
				continue
			}
			out = append(out, bcast.String())
		}
	}
	return out
}

// parseDiscoverReply разбирает ответ службы обнаружения.
func parseDiscoverReply(data []byte, fromIP string) (Found, bool) {
	if len(data) < xmHeaderSize {
		return Found{}, false
	}
	if data[0] != xmMagic {
		return Found{}, false
	}
	typ := uint16(data[14]) | uint16(data[15])<<8
	if typ != xmTypeDiscoverOK {
		return Found{}, false
	}
	length := int(uint32(data[16]) | uint32(data[17])<<8 | uint32(data[18])<<16 | uint32(data[19])<<24)
	if length <= 0 || xmHeaderSize+length > len(data) {
		return Found{}, false
	}
	body := bytes.TrimRight(data[xmHeaderSize:xmHeaderSize+length], "\x00\\")

	var reply struct {
		Ret int `json:"Ret"`
		Net *struct {
			Serial   string `json:"SN"`
			MAC      string `json:"MAC"`
			HostName string `json:"HostName"`
			Channels int    `json:"ChannelNum"`
			TCPPort  int    `json:"TCPPort"`
			UDPPort  int    `json:"UDPPort"`
			HttpPort int    `json:"HttpPort"`
		} `json:"NetWork.NetCommon"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || reply.Net == nil {
		return Found{}, false
	}
	found := Found{
		IP:       fromIP,
		MAC:      reply.Net.MAC,
		Serial:   reply.Net.Serial,
		Name:     reply.Net.HostName,
		Channels: reply.Net.Channels,
		TCPPort:  reply.Net.TCPPort,
		UDPPort:  reply.Net.UDPPort,
		HTTPPort: reply.Net.HttpPort,
	}
	if found.UDPPort == 0 {
		found.UDPPort = xmDiscoverPort
	}
	if found.TCPPort == 0 {
		found.TCPPort = 34567
	}
	return found, true
}
