package cameraevents

import (
	"fmt"
	"testing"
	"time"
)

func TestParseONVIFNotificationsMotion(t *testing.T) {
	// Время берётся из сообщения, но только если оно правдоподобно (см.
	// cameraTimeOrNow). Поэтому дата подставляется вчерашняя, а не вписана
	// жёстко: иначе тест начал бы падать, когда «вчера» стало давно.
	at := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	raw := []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<SOAP-ENV:Envelope xmlns:SOAP-ENV="http://www.w3.org/2003/05/soap-envelope"
 xmlns:tev="http://www.onvif.org/ver10/events/wsdl"
 xmlns:wsnt="http://docs.oasis-open.org/wsn/b-2"
 xmlns:tt="http://www.onvif.org/ver10/schema">
 <SOAP-ENV:Body>
  <tev:PullMessagesResponse>
   <wsnt:NotificationMessage>
    <wsnt:Topic>tns1:VideoSource/MotionAlarm</wsnt:Topic>
    <wsnt:Message>
     <tt:Message UtcTime="%s">
      <tt:Source><tt:SimpleItem Name="Source" Value="VideoSource_1"/></tt:Source>
      <tt:Data><tt:SimpleItem Name="State" Value="true"/></tt:Data>
     </tt:Message>
    </wsnt:Message>
   </wsnt:NotificationMessage>
  </tev:PullMessagesResponse>
 </SOAP-ENV:Body>
</SOAP-ENV:Envelope>`, at.Format(time.RFC3339)))

	notifications, err := parseONVIFNotifications(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(notifications) != 1 {
		t.Fatalf("получено %d уведомлений, ожидалось 1", len(notifications))
	}
	ev, ok := notifications[0].toEvent()
	if !ok {
		t.Fatal("событие движения не распознано")
	}
	if ev.ObjectClass != "motion" {
		t.Fatalf("класс = %q, ожидался motion", ev.ObjectClass)
	}
	want := float64(at.Unix())
	if ev.Timestamp != want {
		t.Fatalf("время = %v, ожидалось %v", ev.Timestamp, want)
	}
}

// Часы камеры могут прислать и невозможную дату: 16.12.2026 пришло чтение
// номера с датой 2223 года, и событие уехало в конец шкалы архива. Такое
// время заменяем моментом приёма, пока оно не попало в базу.
func TestCameraTimeOrNow(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	if got := cameraTimeOrNow(time.Time{}, now); !got.Equal(now) {
		t.Errorf("пустое время = %v, ожидалось %v", got, now)
	}
	if got := cameraTimeOrNow(now.Add(-2*time.Hour), now); !got.Equal(now.Add(-2 * time.Hour)) {
		t.Errorf("недавнее время камеры подменено: %v", got)
	}
	if got := cameraTimeOrNow(now.Add(-8*24*time.Hour), now); !got.Equal(now) {
		t.Errorf("слишком старое время не заменено: %v", got)
	}
	if got := cameraTimeOrNow(now.Add(3*time.Hour), now); !got.Equal(now) {
		t.Errorf("время из будущего не заменено: %v", got)
	}
	// Ровно тот случай со стенда: 7991277596 секунд эпохи — 27.03.2223.
	if got := cameraTimeOrNow(time.Unix(7991277596, 0), now); !got.Equal(now) {
		t.Errorf("дата 2223 года не заменена: %v", got)
	}
	// Камера без NTP после сброса часов показывает 1970 год.
	if got := cameraTimeOrNow(time.Unix(60, 0), now); !got.Equal(now) {
		t.Errorf("дата 1970 года не заменена: %v", got)
	}
}

func TestParseONVIFNotificationsIgnoresInactive(t *testing.T) {
	raw := []byte(`<Envelope><Body><PullMessagesResponse>
<NotificationMessage><Topic>tns1:RuleEngine/CellMotionDetector/Motion</Topic>
<Message><Message UtcTime="2026-11-02T14:00:00Z"><Data>
<SimpleItem Name="IsMotion" Value="false"/></Data></Message></Message>
</NotificationMessage></PullMessagesResponse></Body></Envelope>`)

	notifications, err := parseONVIFNotifications(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(notifications) != 1 {
		t.Fatalf("получено %d уведомлений, ожидалось 1", len(notifications))
	}
	if _, ok := notifications[0].toEvent(); ok {
		t.Fatal("окончание движения не должно становиться событием")
	}
}

func TestParseOpenIPCAnalyticsMotion(t *testing.T) {
	events, err := parseOpenIPCAnalytics(`{"src":"motion","active":true,"w":0,"h":0,"n":0,"total":0,"r":[]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(events) != 1 || events[0].ObjectClass != "motion" {
		t.Fatalf("ожидалось одно событие motion, получено %+v", events)
	}
}

func TestParseOpenIPCAnalyticsPerson(t *testing.T) {
	events, err := parseOpenIPCAnalytics(`{"src":"object","active":true,"w":1000,"h":500,"r":[[100,50,200,100,1,0.87]]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("получено %d событий, ожидалось 1", len(events))
	}
	ev := events[0]
	if ev.ObjectClass != "person" {
		t.Fatalf("класс = %q, ожидался person", ev.ObjectClass)
	}
	if ev.Confidence != 0.87 {
		t.Fatalf("уверенность = %v, ожидалось 0.87", ev.Confidence)
	}
	if ev.BBox["x"] != 0.1 || ev.BBox["w"] != 0.2 {
		t.Fatalf("рамка нормализована неверно: %+v", ev.BBox)
	}
}

func TestParseOpenIPCAnalyticsInactive(t *testing.T) {
	events, err := parseOpenIPCAnalytics(`{"src":"motion","active":false,"r":[]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("окончание движения не должно давать событие, получено %+v", events)
	}
}

func TestParseOpenIPCAnalyticsMotionWithObjectClass(t *testing.T) {
	// Новая прошивка может объединить источники: src=motion, но в рамке
	// уже есть класс. Такое сообщение должно дать человека, а не motion.
	events, err := parseOpenIPCAnalytics(`{"src":"motion","active":true,"w":1000,"h":500,"r":[[100,50,200,100,1,0.9]]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(events) != 1 || events[0].ObjectClass != "person" {
		t.Fatalf("ожидался person, получено %+v", events)
	}
}
