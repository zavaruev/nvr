package service

import (
	"testing"

	"github.com/google/uuid"
)

// Сессия, которую остановили или заменили, не перезапускается:
// иначе выключенный оператором разговор поднимался бы сам.
func TestTalkIsNotRestartedWhenItWasStopped(t *testing.T) {
	session := &TalkSession{cameraID: uuid.New()}
	if _, restart := talkRestartDecision(nil, session, false); restart {
		t.Fatal("a stopped session must not be restarted")
	}
	other := &TalkSession{cameraID: session.cameraID}
	if _, restart := talkRestartDecision(other, session, true); restart {
		t.Fatal("a replaced session must not be restarted")
	}
}

// Живая сессия восстанавливается, но число попыток ограничено:
// камера, не принимающая звук, не должна плодить ffmpeg бесконечно.
func TestTalkRestartsAreBounded(t *testing.T) {
	session := &TalkSession{cameraID: uuid.New()}
	for i := 0; i < maxTalkRestarts; i++ {
		attempt, restart := talkRestartDecision(session, session, true)
		if !restart || attempt != i {
			t.Fatalf("attempt %d: restart=%v attempt=%d", i, restart, attempt)
		}
		session.mu.Lock()
		session.restarts++
		session.mu.Unlock()
	}
	if _, restart := talkRestartDecision(session, session, true); restart {
		t.Fatal("the restart budget must run out")
	}
}

// write после обрыва сообщает об ошибке, а не пишет в мёртвый stdin молча.
func TestWriteWithoutAPublisherFails(t *testing.T) {
	session := &TalkSession{cameraID: uuid.New()}
	if err := session.write([]byte{0, 1}); err == nil {
		t.Fatal("writing without a publisher must fail")
	}
}
