package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
)

// --- заглушки: логику вызовов проверяем без базы и без Asterisk ---

type stubJournal struct {
	calls  []domain.SipCall
	ids    map[string]uuid.UUID
	marked []uuid.UUID
}

func newStubJournal() *stubJournal {
	return &stubJournal{ids: map[string]uuid.UUID{}}
}

func (j *stubJournal) Insert(_ context.Context, call domain.SipCall) (bool, error) {
	key := call.CallID + "|" + call.ToNumber
	if _, exists := j.ids[key]; exists {
		return false, nil
	}
	j.ids[key] = uuid.New()
	j.calls = append(j.calls, call)
	return true, nil
}

func (j *stubJournal) MarkNotified(_ context.Context, id uuid.UUID, _ string) error {
	j.marked = append(j.marked, id)
	return nil
}

func (j *stubJournal) FindID(_ context.Context, callID, toNumber string) (uuid.UUID, error) {
	return j.ids[callID+"|"+toNumber], nil
}

type stubDirectory map[string]SipDirectoryEntry

func (d stubDirectory) Resolve(_ context.Context, number string) (SipDirectoryEntry, bool) {
	entry, ok := d[number]
	return entry, ok
}

type stubNotifier struct {
	notices []MissedCallNotice
}

func (n *stubNotifier) NotifyMissedCall(_ context.Context, notice MissedCallNotice) {
	n.notices = append(n.notices, notice)
}

// testWatcher собирает наблюдателя со справочником из двух устройств:
// панель 101 звонит, трубки 114 и 115 принимают.
func testWatcher() (*IntercomCallWatcher, *stubJournal, *stubNotifier) {
	panelID := uuid.New()
	journal := newStubJournal()
	notifier := &stubNotifier{}

	directory := stubDirectory{
		"101": {
			Number: "101", Name: "Калитка", AccountID: &panelID,
			NotifyTelegram: true, NotifyMax: true, NotifyMissed: true,
			RecordMissed: true,
		},
		"114": {Number: "114", Name: "Трубка в офисе"},
		"115": {Number: "115", Name: "Трубка на складе"},
		"200": {Number: "200", Name: "Группа «Все трубки»"},
	}

	watcher := NewIntercomCallWatcher(journal, directory, notifier)
	watcher.now = func() time.Time { return time.Date(2026, 10, 10, 15, 0, 0, 0, time.UTC) }
	return watcher, journal, notifier
}

// dialBegin и dialEnd — короткие помощники, чтобы тесты читались по делу.
func dialBegin(state *IntercomCallWatcher, ctx context.Context, linked, caller, destChannel, dialed string) {
	state.Handle(ctx, CallEvent{
		Kind: "dial_begin", LinkedID: linked, Channel: "SIP/" + caller + "-0001",
		CallerIDNum: caller, CallerIDName: "panel " + caller,
		DestChannel: destChannel, DialString: dialed, Time: time.Now(),
	})
}

func dialEnd(state *IntercomCallWatcher, ctx context.Context, linked, caller, destChannel, status string) {
	state.Handle(ctx, CallEvent{
		Kind: "dial_end", LinkedID: linked, Channel: "SIP/" + caller + "-0001",
		CallerIDNum: caller, DestChannel: destChannel, DialStatus: status, Time: time.Now(),
	})
}

// Никто не снял трубку: в группе две трубки, о каждой сообщаем отдельно —
// так просил оператор.
func TestWatcherReportsEachMissedBranch(t *testing.T) {
	watcher, journal, notifier := testWatcher()
	ctx := context.Background()

	dialBegin(watcher, ctx, "call-1", "101", "SIP/114-0002", "114")
	dialBegin(watcher, ctx, "call-1", "101", "SIP/115-0003", "115")
	dialEnd(watcher, ctx, "call-1", "101", "SIP/114-0002", "NOANSWER")
	dialEnd(watcher, ctx, "call-1", "101", "SIP/115-0003", "NOANSWER")

	if len(journal.calls) != 2 {
		t.Fatalf("в журнале %d записей, ожидалось 2", len(journal.calls))
	}
	for _, call := range journal.calls {
		if call.Result != domain.CallMissed {
			t.Errorf("результат %q, ожидался missed", call.Result)
		}
		if call.FromName != "Калитка" {
			t.Errorf("имя звонящего %q, ожидалось «Калитка»", call.FromName)
		}
	}
	if len(notifier.notices) != 2 {
		t.Fatalf("уведомлений %d, ожидалось 2 (по одному на трубку)", len(notifier.notices))
	}
	if !notifier.notices[0].Record {
		t.Error("у панели включена запись пропущенных, но в уведомлении её нет")
	}
}

// Повторное событие о том же вызове не должно давать второе сообщение.
func TestWatcherDoesNotRepeatNotice(t *testing.T) {
	watcher, journal, notifier := testWatcher()
	ctx := context.Background()

	dialBegin(watcher, ctx, "call-2", "101", "SIP/114-0004", "114")
	dialEnd(watcher, ctx, "call-2", "101", "SIP/114-0004", "NOANSWER")
	dialEnd(watcher, ctx, "call-2", "101", "SIP/114-0004", "NOANSWER")

	if len(journal.calls) != 1 {
		t.Fatalf("в журнале %d записей, ожидалась 1", len(journal.calls))
	}
	if len(notifier.notices) != 1 {
		t.Fatalf("уведомлений %d, ожидалось 1", len(notifier.notices))
	}
}

// Разговор состоялся: запись в журнал есть, уведомления нет.
func TestWatcherSavesAnsweredCallWithoutNotice(t *testing.T) {
	watcher, journal, notifier := testWatcher()
	ctx := context.Background()

	start := watcher.now()
	watcher.now = func() time.Time { return start }
	dialBegin(watcher, ctx, "call-3", "101", "SIP/114-0005", "114")
	dialEnd(watcher, ctx, "call-3", "101", "SIP/114-0005", "ANSWER")

	// Разговор длился 12 секунд, потом трубку положили.
	watcher.now = func() time.Time { return start.Add(12 * time.Second) }
	watcher.Handle(ctx, CallEvent{
		Kind: "hangup", LinkedID: "call-3", Channel: "SIP/114-0005", Time: start.Add(12 * time.Second),
	})

	if len(journal.calls) != 1 {
		t.Fatalf("в журнале %d записей, ожидалась 1", len(journal.calls))
	}
	call := journal.calls[0]
	if call.Result != domain.CallAnswered {
		t.Errorf("результат %q, ожидался answered", call.Result)
	}
	if call.TalkSeconds != 12 {
		t.Errorf("длительность %d с, ожидалось 12", call.TalkSeconds)
	}
	if len(notifier.notices) != 0 {
		t.Errorf("о состоявшемся разговоре отправлено %d уведомлений", len(notifier.notices))
	}
}

// Голосовой звонок камера↔камера: шлюз создаёт две независимые ARI-ноги
// (разные LinkedID), на каждой CallerIDNum пуст, а контрпартийный callerId
// лежит в DestCallerIDNum. В журнале должно быть ровно два зеркальных
// ответа — 102→101 и 101→102, ни одной записи X→X.
func TestWatcherSavesARIOriginateLegsAsTwoCalls(t *testing.T) {
	journal := newStubJournal()
	directory := stubDirectory{
		"101": {Number: "101", Name: "Кухня"},
		"102": {Number: "102", Name: "Балкон"},
	}
	watcher := NewIntercomCallWatcher(journal, directory, &stubNotifier{})
	watcher.now = func() time.Time { return time.Date(2026, 10, 10, 16, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	// Нога на PJSIP/101: у шлюза нога с caller_id=102, поэтому
	// DestCallerIDNum=102, а CallerIDNum приходит пустым.
	leg1begin := mustParseEvent(t, "DialBegin", "PJSIP/101-0000001a", "102", "101", "1791640345.201")
	leg1end := mustParseEvent(t, "DialEnd", "PJSIP/101-0000001a", "", "101", "1791640345.201")
	leg1hangup := mustParseEvent(t, "Hangup", "PJSIP/101-0000001a", "", "", "1791640345.201")

	// Нога на PJSIP/102: caller_id=101.
	leg2begin := mustParseEvent(t, "DialBegin", "PJSIP/102-0000001a", "101", "102", "1791640345.202")
	leg2end := mustParseEvent(t, "DialEnd", "PJSIP/102-0000001a", "", "102", "1791640345.202")
	leg2hangup := mustParseEvent(t, "Hangup", "PJSIP/102-0000001a", "", "", "1791640345.202")

	watcher.Handle(ctx, leg1begin)
	watcher.Handle(ctx, leg2begin)
	watcher.Handle(ctx, leg1end)
	watcher.Handle(ctx, leg2end)
	watcher.Handle(ctx, leg1hangup)
	watcher.Handle(ctx, leg2hangup)

	if len(journal.calls) != 2 {
		t.Fatalf("в журнале %d записей, ожидалось 2: %+v", len(journal.calls), journal.calls)
	}
	seen := map[string]bool{}
	for _, call := range journal.calls {
		seen[call.FromNumber+"->"+call.ToNumber] = true
		if call.Result != domain.CallAnswered {
			t.Errorf("результат %q, ожидался answered", call.Result)
		}
	}
	if !seen["102->101"] || !seen["101->102"] {
		t.Errorf("в журнале нет зеркальной пары 102→101 / 101→102: %+v", journal.calls)
	}
}

// Две ARI-ноги с разными LinkedID при объединении в мост: оба Hangup
// приходят с одинаковым LinkedID (старейшей ноги). Задача фикса — найти
// ветку по каналу в другом callState и записать обе ноги. Без фикса —
// вторая нога теряется (1 запись вместо 2).
func TestWatcherSavesTwoLegsWithSameHangupLinkedID(t *testing.T) {
	journal := newStubJournal()
	directory := stubDirectory{
		"100": {Number: "100", Name: "Кухня"},
		"102": {Number: "102", Name: "Балкон"},
	}
	watcher := NewIntercomCallWatcher(journal, directory, &stubNotifier{})
	start := time.Date(2026, 10, 10, 17, 0, 0, 0, time.UTC)
	now := start
	watcher.now = func() time.Time { return now }
	ctx := context.Background()

	// Нога A: PJSIP/102, caller=100, LinkedID при DialBegin ".8"
	legAbegin := mustParseEvent(t, "DialBegin", "PJSIP/102-0000001a", "100", "102", ".8")
	legAend := mustParseEvent(t, "DialEnd", "PJSIP/102-0000001a", "", "102", ".8")
	// После вступления в мост оба Hangup приходят с общим LinkedID ".8"
	legAhangup := mustParseEvent(t, "Hangup", "PJSIP/102-0000001a", "", "", ".8")

	// Нога B: PJSIP/100, caller=102, LinkedID при DialBegin ".9"
	legBbegin := mustParseEvent(t, "DialBegin", "PJSIP/100-0000001a", "102", "100", ".9")
	legBend := mustParseEvent(t, "DialEnd", "PJSIP/100-0000001a", "", "100", ".9")
	legBhangup := mustParseEvent(t, "Hangup", "PJSIP/100-0000001a", "", "", ".8")

	watcher.Handle(ctx, legAbegin)
	watcher.Handle(ctx, legBbegin)
	watcher.Handle(ctx, legAend)
	watcher.Handle(ctx, legBend)

	// Разговор длился 5 секунд, потом обе ноги положили.
	now = start.Add(5 * time.Second)
	watcher.Handle(ctx, legAhangup)
	watcher.Handle(ctx, legBhangup)

	if len(journal.calls) != 2 {
		t.Fatalf("в журнале %d записей, ожидалось 2: %+v", len(journal.calls), journal.calls)
	}
	byPair := map[string]domain.SipCall{}
	for _, call := range journal.calls {
		byPair[call.FromNumber+"->"+call.ToNumber] = call
		if call.Result != domain.CallAnswered {
			t.Errorf("результат %q, ожидался answered", call.Result)
		}
		if call.TalkSeconds != 5 {
			t.Errorf("длительность %d с у %s→%s, ожидалось 5", call.TalkSeconds, call.FromNumber, call.ToNumber)
		}
	}
	// Зеркальная пара: у каждой ноги call_id — её исходный LinkedID.
	if call, ok := byPair["100->102"]; !ok {
		t.Errorf("в журнале нет записи 100→102: %+v", journal.calls)
	} else if call.CallID != ".8" {
		t.Errorf("call_id записи 100→102 = %q, ожидался .8", call.CallID)
	}
	if call, ok := byPair["102->100"]; !ok {
		t.Errorf("в журнале нет записи 102→100: %+v", journal.calls)
	} else if call.CallID != ".9" {
		t.Errorf("call_id записи 102→100 = %q, ожидался .9 (исходный LinkedID второй ноги)", call.CallID)
	}
}

// Служебная нога externalMedia (dummy UnicastRTP, которую шлюз добавляет
// в мост, чтобы разговор не уходил в native_rtp) не должна попадать в
// журнал: настоящий получатель у неё — формат кодека, а не абонент.
// Живая такая нога записалась как 100→c(slin16) answered: DialString
// после текущего разбора даёт именно "c(slin16)".
func TestWatcherIgnoresExternalMediaLeg(t *testing.T) {
	journal := newStubJournal()
	notifier := &stubNotifier{}
	directory := stubDirectory{
		"100": {Number: "100", Name: "Кухня"},
		"102": {Number: "102", Name: "Балкон"},
	}
	watcher := NewIntercomCallWatcher(journal, directory, notifier)
	start := time.Date(2026, 10, 10, 18, 0, 0, 0, time.UTC)
	now := start
	watcher.now = func() time.Time { return now }
	ctx := context.Background()

	parse := func(block []string) CallEvent {
		event, ok := parseCallEvent(block, start)
		if !ok {
			t.Fatalf("событие не разобрано: %v", block)
		}
		return event
	}
	begin := parse([]string{
		"Event: DialBegin",
		"Channel: PJSIP/100-0000001a",
		"CallerIDNum: 100",
		"CallerIDName: Кухня",
		"DestChannel: UnicastRTP/127.0.0.1:50558;c(slin16)-0000000c",
		"DestCallerIDNum: 100",
		"DialString: c(slin16)",
		"DestLinkedid: 1791640345.212",
	})
	end := parse([]string{
		"Event: DialEnd",
		"Channel: PJSIP/100-0000001a",
		"DestChannel: UnicastRTP/127.0.0.1:50558;c(slin16)-0000000c",
		"DestCallerIDNum: 100",
		"DialStatus: ANSWER",
		"DestLinkedid: 1791640345.212",
	})
	hangup := parse([]string{
		"Event: Hangup",
		"Channel: UnicastRTP/127.0.0.1:50558;c(slin16)-0000000c",
		"DestLinkedid: 1791640345.212",
	})

	watcher.Handle(ctx, begin)
	watcher.Handle(ctx, end)

	// Разговор длился 7 секунд, как в живой записи dummy-ноги.
	now = start.Add(7 * time.Second)
	watcher.Handle(ctx, hangup)

	if len(journal.calls) != 0 {
		t.Fatalf("служебная externalMedia-нога попала в журнал: %+v", journal.calls)
	}
	if len(notifier.notices) != 0 {
		t.Errorf("о служебной externalMedia-ноге отправлено %d уведомлений", len(notifier.notices))
	}
}

// mustParseEvent собирает событие AMI через parseCallEvent: у ARI-ноги
// CallerIDNum пуст, номер звонящего — только в DestCallerIDNum (caller).
// dialed — кого набираем (нужен для DialBegin/DialEnd); linked — общий
// идентификатор вызова. Для DialEnd подставляется статус ANSWER.
func mustParseEvent(t *testing.T, kind, channel, caller, dialed, linked string) CallEvent {
	t.Helper()
	var block []string
	switch kind {
	case "DialBegin":
		block = []string{
			"Event: DialBegin",
			"Channel: " + channel,
			"DestChannel: " + channel,
			"DestCallerIDNum: " + caller,
			"DialString: " + dialed,
			"DestLinkedid: " + linked,
		}
	case "DialEnd":
		block = []string{
			"Event: DialEnd",
			"DestChannel: " + channel,
			"DialStatus: ANSWER",
			"DestLinkedid: " + linked,
		}
	case "Hangup":
		block = []string{
			"Event: Hangup",
			"Channel: " + channel,
			"DestLinkedid: " + linked,
		}
	default:
		t.Fatalf("неизвестный вид события %q", kind)
	}
	event, ok := parseCallEvent(block, time.Now())
	if !ok {
		t.Fatalf("событие %s не разобрано", kind)
	}
	return event
}

// Звонок незнакомого номера (служебный вызов сервера) не пишем и не
// сообщаем: оператору это не новость.
func TestWatcherIgnoresUnknownCaller(t *testing.T) {
	watcher, journal, notifier := testWatcher()
	ctx := context.Background()

	dialBegin(watcher, ctx, "call-4", "999", "SIP/114-0006", "114")
	dialEnd(watcher, ctx, "call-4", "999", "SIP/114-0006", "NOANSWER")

	if len(journal.calls) != 0 {
		t.Errorf("звонок с неизвестного номера попал в журнал: %d записей", len(journal.calls))
	}
	if len(notifier.notices) != 0 {
		t.Errorf("о звонке с неизвестного номера отправлено уведомление")
	}
}

// Выключенные уведомления: запись в журнале остаётся, сообщения нет.
func TestWatcherKeepsJournalWhenNotificationsOff(t *testing.T) {
	panelID := uuid.New()
	journal := newStubJournal()
	notifier := &stubNotifier{}
	directory := stubDirectory{
		"101": {
			Number: "101", Name: "Калитка", AccountID: &panelID,
			NotifyMissed: false,
		},
		"114": {Number: "114", Name: "Трубка"},
	}
	watcher := NewIntercomCallWatcher(journal, directory, notifier)
	ctx := context.Background()

	dialBegin(watcher, ctx, "call-5", "101", "SIP/114-0007", "114")
	dialEnd(watcher, ctx, "call-5", "101", "SIP/114-0007", "NOANSWER")

	if len(journal.calls) != 1 {
		t.Fatalf("в журнале %d записей, ожидалась 1", len(journal.calls))
	}
	if len(notifier.notices) != 0 {
		t.Errorf("уведомления выключены, но отправлено %d", len(notifier.notices))
	}
	if len(journal.marked) != 1 {
		t.Errorf("запись не отмечена обработанной: %d отметок", len(journal.marked))
	}
}

// Разные статусы набора дают разные результаты: оператору важно отличать
// «не ответили» от «номер недоступен».
func TestCallResultFromDialStatus(t *testing.T) {
	cases := []struct {
		status string
		result string
		failed bool
	}{
		{"ANSWER", domain.CallAnswered, false},
		{"NOANSWER", domain.CallMissed, true},
		{"CANCEL", domain.CallMissed, true},
		{"BUSY", domain.CallBusy, true},
		{"CONGESTION", domain.CallUnavailable, true},
		{"CHANUNAVAIL", domain.CallUnavailable, true},
	}
	for _, c := range cases {
		result, failed := callResultFromDialStatus(c.status)
		if result != c.result || failed != c.failed {
			t.Errorf("статус %s: получено (%s, %v), ожидалось (%s, %v)",
				c.status, result, failed, c.result, c.failed)
		}
	}
}

// Номер из строки набора: Asterisk пишет его по-разному.
func TestParseDialedNumber(t *testing.T) {
	cases := map[string]string{
		"114":                               "114",
		"114@from-devices":                  "114",
		"SIP/114":                           "114",
		"PJSIP/301-0000001a":                "301",
		"SIP/114&SIP/115":                   "114",
		"Local/199@from-devices-00000001;1": "199",
	}
	for input, expected := range cases {
		if got := parseDialedNumber(input); got != expected {
			t.Errorf("набор %q разобран как %q, ожидалось %q", input, got, expected)
		}
	}
}
