package dvr

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestXMMD5(t *testing.T) {
	// Контрольные значения посчитаны по описанию протокола: MD5 от пароля,
	// пары байт складываются и превращаются в символы алфавита.
	cases := map[string]string{
		"96811621q": "Ezj7F60E",
		"admin":     "6QNMIQGe",
		"":          "tlJwpbo6",
		"test123":   "LsVI4asl",
	}
	for password, want := range cases {
		if got := xmmd5(password); got != want {
			t.Fatalf("xmmd5(%q) = %q, ожидалось %q", password, got, want)
		}
	}
}

// fakeDVR поднимает TCP-сервер, который отвечает как регистратор XM.
//
// Ответы подобраны по реальным выгрузкам с устройства (SystemInfo,
// StorageInfo, WorkState): поля и опечатки в них — как у прошивки.
func fakeDVR(t *testing.T, handler func(typ uint16, req map[string]any) any) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("слушать порт: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					pkt, err := xmReadPacket(conn)
					if err != nil {
						return
					}
					var req map[string]any
					_ = json.Unmarshal(pkt.payload, &req)
					reply := handler(pkt.typ, req)
					if reply == nil {
						continue
					}
					body, _ := json.Marshal(reply)
					// У ответа младший бит номера отличается от запроса —
					// так же, как у настоящего устройства.
					if err := xmWritePackets(conn, pkt.session, pkt.number+1, pkt.typ+1, body); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() { ln.Close() }
}

func TestXMClientReadsDevice(t *testing.T) {
	addr, stop := fakeDVR(t, func(typ uint16, req map[string]any) any {
		switch typ {
		case xmTypeLogin:
			return map[string]any{
				"Ret": 100, "SessionID": "0x0000000A", "ChannelNum": 4,
				"DeviceType ": "HVR",
			}
		case xmTypeGetInfo:
			switch req["Name"] {
			case "SystemInfo":
				return map[string]any{
					"Ret": 100, "Name": "SystemInfo", "SessionID": "0x0000000A",
					"SystemInfo": map[string]any{
						"SerialNo":        "e4928d6fc16640d7stp1",
						"SoftWareVersion": "V4.03.R11.00031239.12001.132500.0000000",
						"HardWare":        "AHB88X04R-LM",
						"VideoInChannel":  0,
					},
				}
			case "WorkState":
				return map[string]any{
					"Ret": 100, "Name": "WorkState", "SessionID": "0x0000000A",
					"WorkState": map[string]any{
						"AlarmState": map[string]any{"AlarmIn": 0},
						"ChannelState": []map[string]any{
							{"Bitrate": 18896, "Record": false},
							{"Bitrate": 0, "Record": false},
						},
					},
				}
			case "StorageInfo":
				return map[string]any{
					"Ret": 100, "Name": "StorageInfo", "SessionID": "0x0000000A",
					"StorageInfo": []map[string]any{
						{"PlysicalNo": 0, "PartNumber": 4, "Partition": []map[string]any{
							{"LogicSerialNo": 0, "IsCurrent": false, "Status": 0,
								"TotalSpace": "0x0", "RemainSpace": "0x0"},
						}},
					},
				}
			}
		case xmTypeGetTime:
			return map[string]any{
				"Ret": 100, "Name": "OPTimeQuery", "SessionID": "0x0000000A",
				"OPTimeQuery": "2026-12-30 15:44:59",
			}
		case xmTypeFileQuery:
			return map[string]any{
				"Ret": 119, "Name": "OPFileQuery", "SessionID": "0x0000000A",
			}
		}
		return nil
	})
	defer stop()

	host, port := splitHostPort(t, addr)
	client, err := Open(Config{Host: host, Port: port, Username: "admin1",
		Password: "96811621q", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("подключение: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	info, err := client.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Serial != "e4928d6fc16640d7stp1" {
		t.Fatalf("серийник = %q", info.Serial)
	}
	if info.Channels != 4 {
		t.Fatalf("каналов = %d, ожидалось 4 из ответа на вход", info.Channels)
	}
	if info.Model != "AHB88X04R-LM" {
		t.Fatalf("модель = %q", info.Model)
	}
	if info.Time.Format("2006-01-02 15:04:05") != "2026-12-30 15:44:59" {
		t.Fatalf("часы устройства = %v", info.Time)
	}

	channels, err := client.Channels(ctx)
	if err != nil {
		t.Fatalf("Channels: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("каналов в WorkState = %d", len(channels))
	}
	if !channels[0].Online || channels[0].Bitrate != 18896 {
		t.Fatalf("первый канал = %+v", channels[0])
	}
	if channels[1].Online {
		t.Fatalf("второй канал без потока: %+v", channels[1])
	}

	// Диск без разделов: пустые разделы не должны превращаться в «диск есть».
	disks, err := client.Disks(ctx)
	if err != nil {
		t.Fatalf("Disks: %v", err)
	}
	if len(disks) != 0 {
		t.Fatalf("дисков без места = %d, ожидалось 0", len(disks))
	}

	// Записей нет: Ret 119 — это не ошибка, а пустой список.
	files, err := client.Files(ctx, 0, time.Now().Add(-time.Hour), time.Now())
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("файлов = %d", len(files))
	}
}

func TestXMClientFilesWithDisk(t *testing.T) {
	addr, stop := fakeDVR(t, func(typ uint16, req map[string]any) any {
		switch typ {
		case xmTypeLogin:
			return map[string]any{"Ret": 100, "SessionID": "0x0000000A", "ChannelNum": 1}
		case xmTypeFileQuery:
			query, _ := req["OPFileQuery"].(map[string]any)
			if query["Channel"] != float64(1) {
				return map[string]any{"Ret": 119, "Name": "OPFileQuery"}
			}
			return map[string]any{
				"Ret": 110, "Name": "OPFileQuery", "SessionID": "0x0000000A",
				"OPFileQuery": []map[string]any{
					{"FileName": "rec_0001.h264", "DiskNo": 0, "SerialNo": 1,
						"FileLength": "0x100000", "BeginTime": "2026-12-30 12:00:00",
						"EndTime": "2026-12-30 13:00:00"},
				},
			}
		}
		return nil
	})
	defer stop()

	host, port := splitHostPort(t, addr)
	client, err := Open(Config{Host: host, Port: port, Username: "admin1",
		Password: "96811621q", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("подключение: %v", err)
	}
	defer client.Close()

	files, err := client.Files(context.Background(), 1,
		time.Date(2026, 12, 30, 0, 0, 0, 0, time.Local),
		time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("файлов = %d", len(files))
	}
	f := files[0]
	if f.Name != "rec_0001.h264" || f.Channel != 1 {
		t.Fatalf("файл = %+v", f)
	}
	if f.Size != 0x100000*1024 {
		t.Fatalf("размер = %d, ожидалось %d", f.Size, 0x100000*1024)
	}
	if f.Start.Format("15:04") != "12:00" || f.End.Format("15:04") != "13:00" {
		t.Fatalf("время файла = %v..%v", f.Start, f.End)
	}
}

func TestXMPacketRoundtrip(t *testing.T) {
	var buf []byte
	body := make([]byte, xmMaxBody+10)
	if err := xmWritePackets(writerFunc(func(p []byte) (int, error) {
		buf = append(buf, p...)
		return len(p), nil
	}), 0x0A, 4, xmTypeGetInfo, body); err != nil {
		t.Fatalf("запись: %v", err)
	}

	out := readerFunc(func(p []byte) (int, error) {
		if len(buf) == 0 {
			return 0, &net.OpError{}
		}
		n := copy(p, buf)
		buf = buf[n:]
		return n, nil
	})

	first, err := xmReadPacket(out)
	if err != nil {
		t.Fatalf("чтение первого пакета: %v", err)
	}
	if first.total != 2 || first.index != 0 || len(first.payload) != xmMaxBody {
		t.Fatalf("первый пакет: total=%d index=%d len=%d", first.total, first.index, len(first.payload))
	}
	second, err := xmReadPacket(out)
	if err != nil {
		t.Fatalf("чтение второго пакета: %v", err)
	}
	if second.total != 2 || second.index != 1 || len(second.payload) != 10 {
		t.Fatalf("второй пакет: total=%d index=%d len=%d", second.total, second.index, len(second.payload))
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("адрес %q: %v", addr, err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatalf("порт %q: %v", portStr, err)
	}
	return host, port
}
