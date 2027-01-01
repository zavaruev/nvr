package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// speechRule — сценарий «услышали стоп-слово на этой камере».
func speechRule(camera uuid.UUID, patterns ...string) domain.SecurityRule {
	return domain.SecurityRule{
		ID:             uuid.New(),
		Name:           "караул",
		Source:         "speech",
		SpeechPatterns: patterns,
		CameraIDs:      []uuid.UUID{camera},
	}
}

func TestSpeechRuleMatchesPhrase(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	rule := speechRule(camera, "караул", "помог*")

	match := ruleEvent{
		CameraID:    camera,
		CameraName:  "домофон",
		ObjectClass: domain.ObjectClassSpeech,
		SpeechText:  "Караул! Помогите, пожалуйста!",
		Confidence:  0.9,
	}
	if fails := e.ruleMatchesEvent(rule, match); len(fails) != 0 {
		t.Fatalf("фраза должна подходить сценарию, отказы: %+v", fails)
	}
}

func TestSpeechRuleRejectsOtherPhrase(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	rule := speechRule(camera, "караул")

	// Обычный разговор у двери: слово другое.
	ev := ruleEvent{
		CameraID:    camera,
		CameraName:  "домофон",
		ObjectClass: domain.ObjectClassSpeech,
		SpeechText:  "здравствуйте, это доставка",
	}
	fails := e.ruleMatchesEvent(rule, ev)
	if len(fails) != 1 || fails[0].key != "speech" {
		t.Fatalf("ожидался отказ по словам, получено: %+v", fails)
	}
	// Отказ обязан называть фразу: по нему видно, что слышал сервер.
	if !strings.Contains(fails[0].detail, "доставка") {
		t.Errorf("в причине нет фразы: %q", fails[0].detail)
	}

	// И он попадает в журнал пропусков: «своя камера, но не те слова».
	e.noteReject(rule, ev, fails)
	got := e.Rejects(rule.ID, 10)
	if len(got) != 1 || got[0].MatchedName != "" {
		t.Fatalf("пропуск по словам не записан: %+v", got)
	}
	if !strings.Contains(got[0].Detail, "доставка") {
		t.Errorf("в журнале пропусков нет фразы: %q", got[0].Detail)
	}
}

func TestSpeechRuleNeedsSpeechSource(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	rule := speechRule(camera, "караул")

	// Событие детекции (человек в кадре) к сценарию по речи отношения не имеет.
	ev := ruleEvent{
		CameraID:    camera,
		ObjectClass: "person",
	}
	fails := e.ruleMatchesEvent(rule, ev)
	if len(fails) == 0 {
		t.Fatal("событие детекции не должно подходить сценарию по речи")
	}
	found := false
	for _, f := range fails {
		if f.key == "source" {
			found = true
		}
	}
	if !found {
		t.Fatalf("в отказах нет причины по источнику: %+v", fails)
	}
}

func TestSpeechRuleWithoutPatternsMatchesAnySpeech(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	rule := speechRule(camera) // шаблонов нет — любая фраза

	ev := ruleEvent{
		CameraID:    camera,
		ObjectClass: domain.ObjectClassSpeech,
		SpeechText:  "что угодно",
	}
	if fails := e.ruleMatchesEvent(rule, ev); len(fails) != 0 {
		t.Fatalf("сценарий без шаблонов должен срабатывать на любую фразу: %+v", fails)
	}
}

// TestSpeechRuleRequiresFaceInFrame: голосовая команда на дверь может
// требовать «и владельца в кадре» (require_face_sec). Без лица — отказ,
// лицо того же владельца на той же камере — пропуск, лицо другого
// пользователя или слишком старое — отказ.
func TestSpeechRuleRequiresFaceInFrame(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	user := uuid.New()
	other := uuid.New()
	rule := speechRule(camera, "калитку")
	rule.UserIDs = []uuid.UUID{user}
	rule.RequireFaceSec = 10

	base := time.Unix(1000, 0)
	speech := ruleEvent{
		CameraID: camera, CameraName: "домофон",
		ObjectClass: domain.ObjectClassSpeech, SpeechText: "открой калитку",
		MatchedName: "himik", MatchedUserID: &user, Time: base,
	}

	fails := e.ruleMatchesEvent(rule, speech)
	if len(fails) != 1 || fails[0].key != "face_confirm" {
		t.Fatalf("без лица ожидался отказ по подтверждению, получено: %+v", fails)
	}
	if !strings.Contains(fails[0].detail, "10") {
		t.Errorf("в причине нет окна в секундах: %q", fails[0].detail)
	}

	// Лицо другого пользователя владельца голоса не подтверждает.
	e.rememberFace(ruleEvent{
		CameraID: camera, ObjectClass: "face", MatchType: string(domain.MatchKnown),
		MatchedUserID: &other, Time: base.Add(-3 * time.Second),
	})
	if fails := e.ruleMatchesEvent(rule, speech); len(fails) == 0 {
		t.Fatal("лицо другого пользователя не должно подтверждать владельца голоса")
	}

	// Лицо владельца за 5 секунд до фразы — проходит.
	e.rememberFace(ruleEvent{
		CameraID: camera, ObjectClass: "face", MatchType: string(domain.MatchKnown),
		MatchedUserID: &user, Time: base.Add(-5 * time.Second),
	})
	if fails := e.ruleMatchesEvent(rule, speech); len(fails) != 0 {
		t.Fatalf("лицо владельца в кадре должно подтверждать: %+v", fails)
	}

	// То же лицо, но слишком давно (окно 10 с) — снова отказ.
	late := speech
	late.Time = base.Add(20 * time.Second)
	if fails := e.ruleMatchesEvent(rule, late); len(fails) == 0 || fails[0].key != "face_confirm" {
		t.Fatalf("устаревшее лицо не должно подтверждать: %+v", fails)
	}

	// Неопознанное лицо (unknown) память не заполняет вовсе.
	e2 := NewSecurityRuleEngine(nil, nil)
	e2.rememberFace(ruleEvent{
		CameraID: camera, ObjectClass: "face", MatchType: string(domain.MatchUnknown),
		Time: base.Add(-2 * time.Second),
	})
	if fails := e2.ruleMatchesEvent(rule, speech); len(fails) == 0 {
		t.Fatal("неопознанное лицо не должно подтверждать владельца голоса")
	}
}

// Короткое слово голосом не опознать: вектор говорящего считается по фразе
// длиннее секунды. Сценарий «слово + пользователь» на таком слове не
// срабатывает, и причина отказа обязана называть длину фразы — иначе
// оператор ищет проблему в справочнике голосов.
func TestSpeechShortPhraseRejectExplainsVoice(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	user := uuid.New()
	rule := speechRule(camera, "кролик")
	rule.UserIDs = []uuid.UUID{user}
	rule.MatchTypes = []string{string(domain.MatchKnown)}

	// Одно слово, 0.6 с: голос не посчитан, совпадение unknown.
	short := ruleEvent{
		CameraID: camera, CameraName: "кухня",
		ObjectClass: domain.ObjectClassSpeech, SpeechText: "КРОЛИК",
		SpeechSeconds: 0.6, MatchType: string(domain.MatchUnknown),
	}
	fails := e.ruleMatchesEvent(rule, short)
	if len(fails) == 0 {
		t.Fatal("короткая фраза с unknown не должна проходить сценарий с пользователем")
	}
	hint := false
	for _, f := range fails {
		if strings.Contains(f.detail, "короче секунды") {
			hint = true
		}
	}
	if !hint {
		t.Fatalf("в причинах отказа нет пояснения про короткую фразу: %+v", fails)
	}

	// В журнал пропусков приписка попадает один раз, а не к каждой причине.
	e.noteReject(rule, short, fails)
	got := e.Rejects(rule.ID, 10)
	if len(got) != 1 || strings.Count(got[0].Detail, "короче секунды") != 1 {
		t.Fatalf("в журнале пропусков пояснение должно быть одно: %q",
			got[0].Detail)
	}

	// Длинная фраза с тем же словом: то же условие по пользователю, но
	// пояснения про длину уже нет — голос есть, дело в самом владельце.
	long := short
	long.SpeechText = "Мама вчера тоже кролика готовила"
	long.SpeechSeconds = 2.8
	for _, f := range e.ruleMatchesEvent(rule, long) {
		if strings.Contains(f.detail, "короче секунды") {
			t.Fatalf("для длинной фразы пояснение про длину ни к чему: %q", f.detail)
		}
	}

	// Голос кати в справочнике, фраза со словоформой «кролика» — проходит.
	long.MatchedName = "катя"
	long.MatchedUserID = &user
	long.MatchType = string(domain.MatchKnown)
	if fails := e.ruleMatchesEvent(rule, long); len(fails) != 0 {
		t.Fatalf("словоформа должна подходить сценарию: %+v", fails)
	}
}
