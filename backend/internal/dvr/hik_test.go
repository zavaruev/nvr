package dvr

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hikFakeServer поднимает HTTP-сервер, отвечающий как NVR Hikvision по ISAPI.
func hikFakeServer(t *testing.T, handler http.HandlerFunc) (string, int, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("разобрать адрес: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("порт: %v", err)
	}
	return parsed.Hostname(), port, srv.Close
}

const hikDeviceInfoXML = `<?xml version="1.0" encoding="UTF-8" ?>
<DeviceInfo version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<deviceName>Network Video Recorder</deviceName>
<model>DS-7632NI-K2</model>
<serialNumber>DS-7632NI-K21620230321CCRRL43840385WCVU</serialNumber>
<macAddress>e0:ba:ad:f1:0d:bb</macAddress>
<firmwareVersion>V4.76.015</firmwareVersion>
<deviceType>NVR</deviceType>
<manufacturer>hikvision</manufacturer>
</DeviceInfo>`

const hikTimeXML = `<?xml version="1.0" encoding="UTF-8" ?>
<Time version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<timeMode>NTP</timeMode>
<localTime>2026-12-31T09:29:24+03:00</localTime>
<timeZone>CST-3:00:00</timeZone>
</Time>`

const hikChannelsXML = `<?xml version="1.0" encoding="UTF-8" ?>
<InputProxyChannelList version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema" size="2">
<InputProxyChannel version="1.0">
<id>1</id>
<name>IPCamera 01</name>
<sourceInputPortDescriptor>
<proxyProtocol>ONVIF</proxyProtocol>
<ipAddress>192.168.1.89</ipAddress>
<managePortNo>8080</managePortNo>
<srcInputPort>1</srcInputPort>
<userName>admin</userName>
<streamType>auto</streamType>
<model></model>
</sourceInputPortDescriptor>
</InputProxyChannel>
<InputProxyChannel version="1.0">
<id>2</id>
<name>IPCamera 02</name>
<sourceInputPortDescriptor>
<proxyProtocol>ONVIF</proxyProtocol>
<ipAddress>192.168.1.8</ipAddress>
<managePortNo>80</managePortNo>
<srcInputPort>1</srcInputPort>
<userName>root</userName>
<streamType>auto</streamType>
<model>SD9364-EHL</model>
</sourceInputPortDescriptor>
</InputProxyChannel>
</InputProxyChannelList>`

const hikStatusXML = `<?xml version="1.0" encoding="UTF-8" ?>
<InputProxyChannelStatusList version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<InputProxyChannelStatus version="1.0">
<id>1</id>
<online>false</online>
</InputProxyChannelStatus>
<InputProxyChannelStatus version="1.0">
<id>2</id>
<online>true</online>
</InputProxyChannelStatus>
</InputProxyChannelStatusList>`

const hikTracksXML = `<?xml version="1.0" encoding="UTF-8" ?>
<TrackList version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<Track version="1.0">
<id>201</id>
<Channel>201</Channel>
<Enable>true</Enable>
<Description>trackType=standard,contentType=video,codecType=H.264-BP,resolution=0x0,framerate=25.0 fps,bitrate=8192 kbps</Description>
</Track>
<Track version="1.0">
<id>202</id>
<Channel>202</Channel>
<Enable>true</Enable>
<Description>trackType=standard,contentType=video,codecType=H.264-BP,resolution=0x0,framerate=25.0 fps,bitrate=512 kbps</Description>
</Track>
</TrackList>`

const hikStorageXML = `<?xml version="1.0" encoding="UTF-8" ?>
<storage version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<hddList>
<hdd version="1.0">
<id>1</id>
<hddName>hdd1</hddName>
<hddType>SATA</hddType>
<status>ok</status>
<capacity>476940</capacity>
<freeSpace>459776</freeSpace>
<property>RW</property>
</hdd>
<hdd version="1.0">
<id>2</id>
<hddName>hdd2</hddName>
<hddType>SATA</hddType>
<status>notexist</status>
<capacity>0</capacity>
<freeSpace>0</freeSpace>
</hdd>
</hddList>
</storage>`

func TestHikClientReadsDevice(t *testing.T) {
	host, port, stop := hikFakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case hikPathDeviceInfo:
			io.WriteString(w, hikDeviceInfoXML)
		case hikPathTime:
			io.WriteString(w, hikTimeXML)
		case hikPathChannels:
			io.WriteString(w, hikChannelsXML)
		case hikPathStatus:
			io.WriteString(w, hikStatusXML)
		case hikPathTracks:
			io.WriteString(w, hikTracksXML)
		case hikPathStorage:
			io.WriteString(w, hikStorageXML)
		case hikPathSearch:
			// Запись «прямо сейчас» есть только у второго канала (трек 201):
			// по ней и определяется, идёт ли запись.
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "<trackID>201</trackID>") {
				io.WriteString(w, `<?xml version="1.0" encoding="UTF-8" ?>
<CMSearchResult version="1.0">
<responseStatus>true</responseStatus>
<responseStatusStrg>OK</responseStatusStrg>
<numOfMatches>1</numOfMatches>
<matchList><searchMatchItem>
<trackID>201</trackID>
<timeSpan>
<startTime>2026-12-31T06:29:00Z</startTime>
<endTime>2026-12-31T06:31:00Z</endTime>
</timeSpan>
<mediaSegmentDescriptor>
<playbackURI>rtsp://192.168.1.37/Streaming/tracks/201/?starttime=20261231T062900Z&amp;endtime=20261231T063100Z&amp;size=1024</playbackURI>
</mediaSegmentDescriptor>
</searchMatchItem></matchList>
</CMSearchResult>`)
				return
			}
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8" ?>
<CMSearchResult version="1.0">
<responseStatus>true</responseStatus>
<responseStatusStrg>NO MATCHES</responseStatusStrg>
<numOfMatches>0</numOfMatches>
</CMSearchResult>`)
		default:
			http.NotFound(w, r)
		}
	})
	defer stop()

	client, err := Open(Config{
		Vendor: VendorHikvision, Host: host, Port: port,
		Username: "admin", Password: "96811621q", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("подключение: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	info, err := client.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Model != "DS-7632NI-K2" || info.Firmware != "V4.76.015" {
		t.Fatalf("устройство = %+v", info)
	}
	if info.Vendor != VendorHikvision {
		t.Fatalf("вендор = %q", info.Vendor)
	}
	if info.Time.Format("2006-01-02 15:04:05") != "2026-12-31 09:29:24" {
		t.Fatalf("часы устройства = %v", info.Time)
	}

	channels, err := client.Channels(ctx)
	if err != nil {
		t.Fatalf("Channels: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("каналов = %d", len(channels))
	}
	// Каналы у Hikvision с единицы, у нас — с нуля.
	if channels[0].Number != 0 || channels[0].Name != "IPCamera 01" || channels[0].Online {
		t.Fatalf("первый канал = %+v", channels[0])
	}
	if channels[1].Number != 1 || !channels[1].Online {
		t.Fatalf("второй канал = %+v", channels[1])
	}
	// Битрейт — из трека основного потока (201), а не 202; признак записи —
	// по факту: за последние минуты есть запись только у второго канала.
	if !channels[1].Recording || channels[1].Bitrate != 8192 {
		t.Fatalf("трек канала 2 = %+v", channels[1])
	}
	if channels[0].Recording {
		t.Fatalf("у канала без записи отмечена запись: %+v", channels[0])
	}

	disks, err := client.Disks(ctx)
	if err != nil {
		t.Fatalf("Disks: %v", err)
	}
	// Разъём без диска (notexist) в список не попадает.
	if len(disks) != 1 {
		t.Fatalf("дисков = %d, ожидалось 1", len(disks))
	}
	if disks[0].SizeMB != 476940 || disks[0].FreeMB != 459776 || !disks[0].Ready {
		t.Fatalf("диск = %+v", disks[0])
	}
}

func TestHikClientFiles(t *testing.T) {
	var seenTrack string
	host, port, stop := hikFakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hikPathSearch {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		seenTrack = string(body)
		io.WriteString(w, `<?xml version="1.0" encoding="UTF-8" ?>
<CMSearchResult version="1.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<searchID>{11111111-2222-3333-4444-555555555555}</searchID>
<responseStatus>true</responseStatus>
<responseStatusStrg>OK</responseStatusStrg>
<numOfMatches>1</numOfMatches>
<matchList>
<searchMatchItem>
<trackID>201</trackID>
<timeSpan>
<startTime>2026-12-31T09:26:23Z</startTime>
<endTime>2026-12-31T09:29:36Z</endTime>
</timeSpan>
<mediaSegmentDescriptor>
<contentType>video</contentType>
<codecType>H.264-BP</codecType>
<playbackURI>rtsp://192.168.1.37/Streaming/tracks/201/?starttime=20261231T092623Z&amp;endtime=20261231T092936Z&amp;name=00000000011000000&amp;size=20870964</playbackURI>
</mediaSegmentDescriptor>
</searchMatchItem>
</matchList>
</CMSearchResult>`)
	})
	defer stop()

	client, err := Open(Config{
		Vendor: VendorHikvision, Host: host, Port: port,
		Username: "admin", Password: "96811621q", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("подключение: %v", err)
	}
	defer client.Close()

	files, err := client.Files(context.Background(), 1,
		time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local),
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.Local))
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("файлов = %d", len(files))
	}
	f := files[0]
	// Канал 1 (второй по счёту у Hikvision) → трек 201.
	if f.Channel != 1 {
		t.Fatalf("канал = %d", f.Channel)
	}
	// Время из ответа NVR — локальное (с суффиксом Z, который ничего не
	// значит): 09:26:23 по часам сервера, а не по UTC.
	if f.Start.Format("15:04:05") != "09:26:23" {
		t.Fatalf("начало = %v", f.Start)
	}
	if f.Size != 20870964 {
		t.Fatalf("размер = %d", f.Size)
	}
	if !strings.Contains(f.URI, "/Streaming/tracks/201/") {
		t.Fatalf("ссылка воспроизведения = %q", f.URI)
	}
	if !strings.Contains(seenTrack, "<trackID>201</trackID>") {
		t.Fatalf("в запросе нет трека 201: %s", seenTrack)
	}
}

func TestHikParseBitrate(t *testing.T) {
	cases := map[string]int{
		"trackType=standard,bitrate=8192 kbps,framerate=25": 8192,
		"bitrate=512 kbps": 512,
		"нет битрейта":     0,
		"":                 0,
	}
	for desc, want := range cases {
		if got := hikParseBitrate(desc); got != want {
			t.Fatalf("hikParseBitrate(%q) = %d, ожидалось %d", desc, got, want)
		}
	}
}

func TestFixRTSPPort(t *testing.T) {
	uri := "rtsp://192.168.1.37:80/Streaming/tracks/201/?starttime=1&endtime=2"
	got := FixRTSPPort(uri, 80)
	want := "rtsp://192.168.1.37:554/Streaming/tracks/201/?starttime=1&endtime=2"
	if got != want {
		t.Fatalf("адрес = %q, ожидалось %q", got, want)
	}
	// Ссылка без порта и с верным портом не меняется.
	if got := FixRTSPPort("rtsp://192.168.1.37/Streaming/tracks/201/", 80); got != "rtsp://192.168.1.37/Streaming/tracks/201/" {
		t.Fatalf("ссылка без порта изменена: %q", got)
	}
	if got := FixRTSPPort("rtsp://192.168.1.37:554/x", 80); got != "rtsp://192.168.1.37:554/x" {
		t.Fatalf("ссылка с портом 554 изменена: %q", got)
	}
}

func TestShiftPlaybackStart(t *testing.T) {
	uri := "rtsp://192.168.1.37:554/Streaming/tracks/201/?starttime=20261231T092623Z&endtime=20261231T101500Z"
	at := time.Date(2026, 12, 31, 9, 40, 0, 0, time.Local)
	got := ShiftPlaybackStart(uri, at)
	want := "rtsp://192.168.1.37:554/Streaming/tracks/201/?starttime=20261231T094000Z&endtime=20261231T101500Z"
	if got != want {
		t.Fatalf("адрес = %q, ожидалось %q", got, want)
	}
	// Адрес без времени начала не трогаем: чужие форматы лучше не ломать.
	if got := ShiftPlaybackStart("rtsp://192.168.1.37:554/live", at); got != "rtsp://192.168.1.37:554/live" {
		t.Fatalf("адрес без starttime изменён: %q", got)
	}
}
