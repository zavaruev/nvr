package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Условие по номеру в правиле: срабатывает только на свой номер (точный или
// по шаблону) и не срабатывает, если номера в событии нет вовсе.
func TestRuleMatchesPlatePattern(t *testing.T) {
	e := acsTestEngine(t)

	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"plate"},
		PlatePatterns: []string{"А123ВС77"},
	}
	hit := ruleEvent{ObjectClass: "plate", PlateText: "A123BC77"}
	if !e.ruleMatchesEvent(rule, hit) {
		t.Error("номер, набранный латиницей, должен подходить под кириллический шаблон")
	}

	miss := ruleEvent{ObjectClass: "plate", PlateText: "A123BC78"}
	if e.ruleMatchesEvent(rule, miss) {
		t.Error("чужой номер не должен подходить под условие")
	}

	// Событие без номера (человек, машина без чтения) не должно
	// срабатывать по правилу «номер → действие», даже если класс выбран
	// как plate: иначе ворота открывались бы на кого угодно.
	noPlate := ruleEvent{ObjectClass: "plate"}
	if e.ruleMatchesEvent(rule, noPlate) {
		t.Error("событие без текста номера не должно подходить под условие по номеру")
	}

	// Шаблон: все номера региона 147.
	mask := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"plate"},
		PlatePatterns: []string{"*147"},
	}
	if !e.ruleMatchesEvent(mask, ruleEvent{ObjectClass: "plate", PlateText: "E267YM147"}) {
		t.Error("шаблон «*147» должен находить номера региона 147")
	}
	if e.ruleMatchesEvent(mask, ruleEvent{ObjectClass: "plate", PlateText: "E267YM150"}) {
		t.Error("номер другого региона не должен подходить под «*147»")
	}

	// Пустой список условий по номеру — правило про номера ничего не
	// требует: ведёт себя как раньше.
	any := domain.SecurityRule{Source: "detection", ObjectClasses: []string{"plate"}}
	if !e.ruleMatchesEvent(any, ruleEvent{ObjectClass: "plate", PlateText: "X000XX00"}) {
		t.Error("без условия по номеру правило должно срабатывать на любой номер")
	}
}

// Сценарий «белая машина с номером *217»: условия по цвету, камере и
// времени работают вместе и не должны пропускать чужое.
func TestRuleMatchesScenarioConditions(t *testing.T) {
	e := acsTestEngine(t)
	cam := uuid.New()

	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"plate"},
		PlatePatterns: []string{"*217"},
		Colors:        []string{"white"},
		CameraIDs:     []uuid.UUID{cam},
	}
	hit := ruleEvent{CameraID: cam, ObjectClass: "plate", PlateText: "A123BC217",
		Color: "white", Time: time.Now()}
	if !e.ruleMatchesEvent(rule, hit) {
		t.Error("белая машина с номером на 217 (по шаблону *217) на своей камере должна подойти")
	}

	// Шаблон «*217» — это номер, оканчивающийся на 217; цифры в середине
	// номера под него не подходят.
	middle := hit
	middle.PlateText = "A217BC77"
	if e.ruleMatchesEvent(rule, middle) {
		t.Error("номер с 217 в середине не должен подходить под «*217»")
	}

	// Цвет приходит ещё и полем vehicle_color — от модели атрибутов.
	byVehicleColor := hit
	byVehicleColor.Color = ""
	byVehicleColor.VehicleColor = "white"
	if !e.ruleMatchesEvent(rule, byVehicleColor) {
		t.Error("цвет из vehicle_color должен учитываться наравне с color")
	}

	other := hit
	other.Color = "black"
	other.VehicleColor = ""
	if e.ruleMatchesEvent(rule, other) {
		t.Error("чёрная машина не должна подходить под условие «белая»")
	}

	otherCam := hit
	otherCam.CameraID = uuid.New()
	if e.ruleMatchesEvent(rule, otherCam) {
		t.Error("событие с чужой камеры не должно подходить")
	}
}

// Окно времени и дни недели: «по будням с 8 до 20» и ночное окно через
// полночь. Время считается по местному поясу сервера.
func TestRuleTimeMatches(t *testing.T) {
	at := func(day time.Weekday, hh, mm int) time.Time {
		// 2026-12-21 — понедельник; остальное считается от него.
		base := time.Date(2026, 12, 21, hh, mm, 0, 0, time.Local)
		return base.AddDate(0, 0, int(day)-int(time.Monday))
	}

	workdays := domain.SecurityRule{
		Weekdays: []int{1, 2, 3, 4, 5},
		TimeFrom: "08:00",
		TimeTo:   "20:00",
	}
	if !ruleTimeMatches(workdays, at(time.Wednesday, 12, 0)) {
		t.Error("среда, полдень — должно подходить")
	}
	if ruleTimeMatches(workdays, at(time.Wednesday, 7, 59)) {
		t.Error("среда, 07:59 — до начала окна")
	}
	if ruleTimeMatches(workdays, at(time.Wednesday, 20, 0)) {
		t.Error("20:00 — конец окна не включается")
	}
	if ruleTimeMatches(workdays, at(time.Saturday, 12, 0)) {
		t.Error("суббота — выходной день")
	}

	night := domain.SecurityRule{TimeFrom: "22:00", TimeTo: "06:00"}
	if !ruleTimeMatches(night, at(time.Sunday, 23, 30)) {
		t.Error("23:30 — внутри ночного окна")
	}
	if !ruleTimeMatches(night, at(time.Monday, 5, 0)) {
		t.Error("05:00 — утренняя часть ночного окна")
	}
	if ruleTimeMatches(night, at(time.Monday, 12, 0)) {
		t.Error("полдень — вне ночного окна")
	}

	// Без условий времени — работает всегда.
	if !ruleTimeMatches(domain.SecurityRule{}, at(time.Sunday, 3, 0)) {
		t.Error("без окна времени сценарий работает всегда")
	}

	// Только дни недели, без окна: «по выходным» — без границ суток.
	weekend := domain.SecurityRule{Weekdays: []int{0, 6}}
	if ruleTimeMatches(weekend, at(time.Monday, 12, 0)) {
		t.Error("понедельник не должен подходить под «выходные»")
	}
	if !ruleTimeMatches(weekend, at(time.Sunday, 12, 0)) {
		t.Error("воскресенье должно подходить под «выходные»")
	}
}

// Открытие двери по номеру: правило вызывает openDoor с контроллером и
// дверью из действия. Флаг any_mode должен работать в снятой охране —
// иначе сценарий «свой номер → ворота» перестанет действовать днём.
func TestSecurityRuleOpenDoorAction(t *testing.T) {
	e := acsTestEngine(t)
	controllerID := uuid.New()
	opened := make(chan string, 1)
	e.openDoor = func(_ context.Context, ctrl uuid.UUID, door string) error {
		opened <- ctrl.String() + "|" + door
		return nil
	}

	rule := domain.SecurityRule{
		ID:   uuid.New(),
		Name: "Свой номер — открыть ворота",
		Actions: domain.SecurityActions{
			OpenDoor: &domain.SecurityOpenDoorAction{
				ControllerID: controllerID,
				DoorID:       "1",
			},
		},
	}
	e.apply(context.Background(), rule, ruleEvent{
		ObjectClass: "plate", PlateText: "A123BC77", Time: time.Now(),
	})

	select {
	case got := <-opened:
		if got != controllerID.String()+"|1" {
			t.Errorf("открыта дверь %q, ожидалось %q", got, controllerID.String()+"|1")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("действие «открыть дверь» не выполнено")
	}
}

// HTTP-действие: подстановки в URL и теле, метод и код ответа.
func TestSecurityRuleHTTPAction(t *testing.T) {
	var gotMethod, gotPath, gotBody, gotAuth string
	var gotCamera string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		// camera приходит в адресе кириллицей — сервер должен получить её
		// уже декодированной из параметра, а не сырым не-ASCII в URL.
		gotCamera = r.URL.Query().Get("camera")
		gotAuth = r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	action := domain.SecurityHTTPAction{
		URL:     srv.URL + "/api/services/switch/turn_on?plate={plate}&camera={camera}",
		Method:  "POST",
		Headers: map[string]string{"Authorization": "Bearer test-token"},
		Body:    `{"entity_id":"switch.gate","plate":"{plate}","camera":"{camera}"}`,
	}
	ev := ruleEvent{PlateText: "E267YM147", CameraName: "на гараже", Time: time.Now()}

	if err := runHTTPAction(action, ev, "тест"); err != nil {
		t.Fatalf("HTTP-действие не выполнено: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("метод = %q, ожидался POST", gotMethod)
	}
	if gotPath != "/api/services/switch/turn_on" {
		t.Errorf("путь = %q", gotPath)
	}
	if gotCamera != "на гараже" {
		t.Errorf("параметр camera в адресе = %q, ожидалось «на гараже»", gotCamera)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("заголовок Authorization = %q", gotAuth)
	}
	if !strings.Contains(gotBody, `"plate":"E267YM147"`) ||
		!strings.Contains(gotBody, `"camera":"на гараже"`) {
		t.Errorf("подстановки в теле не выполнены: %s", gotBody)
	}
}

// Ошибка внешнего сервера должна возвращаться, а не глотаться: иначе
// «настроил и не работает» снова станет невидимым.
func TestSecurityRuleHTTPActionFailsOnBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	err := runHTTPAction(domain.SecurityHTTPAction{URL: srv.URL}, ruleEvent{Time: time.Now()}, "тест")
	if err == nil {
		t.Fatal("ответ 401 должен считаться ошибкой действия")
	}
}

// Пустой адрес и неизвестный метод не должны сохраняться: правило
// выглядело бы рабочим, но не делало бы ничего.
func TestValidateRuleActions(t *testing.T) {
	if err := validateRuleActions(domain.SecurityActions{
		HTTP: &domain.SecurityHTTPAction{URL: "ftp://example.org"},
	}); err == nil {
		t.Error("адрес не http/https должен отклоняться")
	}
	if err := validateRuleActions(domain.SecurityActions{
		HTTP: &domain.SecurityHTTPAction{URL: "http://example.org", Method: "DELETE"},
	}); err == nil {
		t.Error("неподдерживаемый метод должен отклоняться")
	}
	if err := validateRuleActions(domain.SecurityActions{
		OpenDoor: &domain.SecurityOpenDoorAction{ControllerID: uuid.New()},
	}); err == nil {
		t.Error("открытие двери без номера двери должно отклоняться")
	}
	if err := validateRuleActions(domain.SecurityActions{
		OpenDoor: &domain.SecurityOpenDoorAction{ControllerID: uuid.New(), DoorID: "1"},
		HTTP:     &domain.SecurityHTTPAction{URL: "http://example.org", Method: "post"},
	}); err != nil {
		t.Errorf("правильные действия отклонены: %v", err)
	}
}
