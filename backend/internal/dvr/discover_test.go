package dvr

import (
	"encoding/json"
	"testing"
)

func TestParseDiscoverReply(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"Ret":       100,
		"SessionID": "0x00000000",
		"NetWork.NetCommon": map[string]any{
			"DeviceType": 1,
			"SN":         "e4928d6fc16640d7stp1",
			"MAC":        "aa:bb:cc:dd:ee:ff",
			"HostIP":     "0x0101A8C0",
			"HostName":   "dvr-yard",
			"TCPPort":    34567,
			"UDPPort":    34569,
			"HttpPort":   80,
			"ChannelNum": 8,
		},
	})
	if err != nil {
		t.Fatalf("собрать ответ: %v", err)
	}

	packet := buildDiscoverReplyPacket(t, body)
	found, ok := parseDiscoverReply(packet, "192.168.1.198")
	if !ok {
		t.Fatalf("ответ не разобран")
	}
	if found.IP != "192.168.1.198" {
		t.Fatalf("адрес = %q", found.IP)
	}
	if found.Serial != "e4928d6fc16640d7stp1" || found.MAC != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("устройство = %+v", found)
	}
	if found.Channels != 8 || found.TCPPort != 34567 || found.HTTPPort != 80 {
		t.Fatalf("порты/каналы = %+v", found)
	}
	if found.Name != "dvr-yard" {
		t.Fatalf("имя = %q", found.Name)
	}
}

func TestParseDiscoverReplyRejectsForeignPacket(t *testing.T) {
	// Обычный ответ на запрос сведений — не служба обнаружения: такой
	// пакет нельзя принимать за регистратор.
	body, _ := json.Marshal(map[string]any{"Ret": 100, "SystemInfo": map[string]any{"SerialNo": "x"}})
	packet := buildTestPacket(xmTypeGetInfoReply, body)
	if _, ok := parseDiscoverReply(packet, "192.168.1.10"); ok {
		t.Fatalf("пакет другого типа принят за ответ службы обнаружения")
	}

	// Мусор и обрезанный пакет.
	if _, ok := parseDiscoverReply([]byte{0x00, 0x01}, "192.168.1.10"); ok {
		t.Fatalf("мусор принят за ответ")
	}
}

// buildTestPacket собирает пакет DVRIP заданного типа (заголовок + тело).
func buildTestPacket(typ uint16, body []byte) []byte {
	head := make([]byte, xmHeaderSize)
	head[0] = xmMagic
	head[1] = xmVersion
	head[14] = byte(typ & 0xFF)
	head[15] = byte(typ >> 8)
	n := len(body)
	head[16] = byte(n)
	head[17] = byte(n >> 8)
	head[18] = byte(n >> 16)
	head[19] = byte(n >> 24)
	return append(head, body...)
}

func buildDiscoverReplyPacket(t *testing.T, body []byte) []byte {
	t.Helper()
	return buildTestPacket(xmTypeDiscoverOK, body)
}
