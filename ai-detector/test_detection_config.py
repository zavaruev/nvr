"""Юнит-тесты геометрии детекции и фильтров точности.

Проверяются: зона, линия и её пересечения, центры рамок, а также фильтры,
которые отсекают ложные срабатывания — размер объекта, форма рамки,
неподвижность и условие запуска распознавания лиц.
"""
from detection_config import (
    point_in_polygon, line_side, LineCrossingTracker, bbox_center,
    DetectionConfig, DetectionConfigStore, similar_plate,
    RECOGNITION_CLASSES, missing_track_objects, PLATE_BURST_SEC,
)
import time

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


# --- Зона (полигон) ---
zone = [{"x": 0.2, "y": 0.2}, {"x": 0.8, "y": 0.2}, {"x": 0.8, "y": 0.8}, {"x": 0.2, "y": 0.8}]
check("зона: центр внутри", point_in_polygon({"x": 0.5, "y": 0.5}, zone) is True)
check("зона: слева снаружи", point_in_polygon({"x": 0.1, "y": 0.5}, zone) is False)
check("зона: угол снаружи", point_in_polygon({"x": 0.9, "y": 0.9}, zone) is False)
check("зона: пустая = весь кадр", point_in_polygon({"x": 0.99, "y": 0.99}, []) is True)

# --- Сторона линии ---
# Соглашение по знаку: для линии слева-направо точка ВЫШЕ неё даёт
# отрицательное произведение, ниже — положительное. Важен не сам знак,
# а его смена между кадрами — именно она означает пересечение.
line = [{"x": 0.0, "y": 0.5}, {"x": 1.0, "y": 0.5}]
check("линия: сверху < 0", line_side({"x": 0.5, "y": 0.2}, line) < 0,
      f"→ {line_side({'x': 0.5, 'y': 0.2}, line):.2f}")
check("линия: снизу > 0", line_side({"x": 0.5, "y": 0.8}, line) > 0,
      f"→ {line_side({'x': 0.5, 'y': 0.8}, line):.2f}")
check("линия: на линии = 0", abs(line_side({"x": 0.5, "y": 0.5}, line)) < 1e-9)

# --- Пересечение линии ---
t = LineCrossingTracker()
r1 = t.check("cam1", 1, {"x": 0.5, "y": 0.2}, line, "both")
check("пересечение: первый кадр не считается", r1 is None)
r2 = t.check("cam1", 1, {"x": 0.5, "y": 0.8}, line, "both")
check("пересечение: сверху вниз", r2 is not None, f"→ {r2}")
r3 = t.check("cam1", 1, {"x": 0.5, "y": 0.2}, line, "both")
check("пересечение: обратно", r3 is not None and r3 != r2, f"→ {r3}")

# Один и тот же трек в одну сторону дважды не должен давать два события
t_same = LineCrossingTracker()
t_same.check("c", 1, {"x": 0.5, "y": 0.2}, line, "both")
t_same.check("c", 1, {"x": 0.5, "y": 0.8}, line, "both")
dup = t_same.check("c", 1, {"x": 0.5, "y": 0.7}, line, "both")
check("пересечение: без повтора в той же стороне", dup is None)

# Треки разных камер не смешиваются
t_sep = LineCrossingTracker()
t_sep.check("camA", 7, {"x": 0.5, "y": 0.2}, line, "both")
crs = t_sep.check("camB", 7, {"x": 0.5, "y": 0.8}, line, "both")
check("пересечение: треки камер независимы", crs is None)

# Фильтр направления
t_dir = LineCrossingTracker()
t_dir.check("c", 5, {"x": 0.5, "y": 0.2}, line, "forward")
res_fwd = t_dir.check("c", 5, {"x": 0.5, "y": 0.8}, line, "forward")
check("направление forward пропускает прямое", res_fwd is not None, f"→ {res_fwd}")

t_bwd = LineCrossingTracker()
t_bwd.check("c", 5, {"x": 0.5, "y": 0.2}, line, "backward")
res_bwd = t_bwd.check("c", 5, {"x": 0.5, "y": 0.8}, line, "backward")
check("направление backward блокирует прямое", res_bwd is None)

# --- Центр рамки в нормализованных координатах ---
c = bbox_center({"x": 100, "y": 50, "w": 200, "h": 100}, 1000, 500)
check("bbox_center: 1000x500 → 0.2,0.2",
      abs(c["x"] - 0.2) < 1e-6 and abs(c["y"] - 0.2) < 1e-6, f"→ {c}")
c2 = bbox_center({"x": 0, "y": 0, "w": 0, "h": 0}, 0, 0)
check("bbox_center: нулевой кадр не делит на ноль",
      c2["x"] == 0 and c2["y"] == 0, f"→ {c2}")

# --- Фильтры точности ---
# На реальной системе за сутки набегало 475 событий по лицам при 104 по
# людям и 261 по котам. Проверяем, что новые фильтры отсекают источники шума.

store = DetectionConfigStore.__new__(DetectionConfigStore)
store._static_state = {}


def cfg_with(**kw):
    """Настройки камеры с значениями по умолчанию и переопределениями."""
    base = DetectionConfig(camera_id="cam", enabled=True, object_classes=["person"])
    for key, value in kw.items():
        setattr(base, key, value)
    return base


# Размер объекта: кадр 1920x1080 = 2 073 600 пикселей.
FW, FH = 1920, 1080

# 20x20 пикселей = 0.019% площади — мелкий шум, отсекается порогом 0.4%.
tiny = {"x": 900, "y": 500, "w": 20, "h": 20}
check("размер: мелкая рамка отсечена",
      store.should_report(cfg_with(min_object_area=0.004), "person", 0.9, tiny, FW, FH) is False)

# 30x40 = 1200 пикселей = 0.058% — всё ещё шум.
noise = {"x": 900, "y": 500, "w": 30, "h": 40}
check("размер: рамка 0.06% отсечена",
      store.should_report(cfg_with(min_object_area=0.004), "person", 0.9, noise, FW, FH) is False)

# 100x200 = 20000 пикселей ≈ 0.96% — проходит порог 0.4%.
small = {"x": 900, "y": 400, "w": 100, "h": 200}
check("размер: рамка 0.96% проходит при пороге 0.4%",
      store.should_report(cfg_with(min_object_area=0.004), "person", 0.9, small, FW, FH) is True)
check("размер: рамка 0.96% отсечена при пороге 2%",
      store.should_report(cfg_with(min_object_area=0.02), "person", 0.9, small, FW, FH) is False)

# Проверка на реальных размерах субпотока OpenIPC 704x576.
# Замер на живой камере: человек вдали занимает около 1,7% кадра, а ложные
# рамки от шума — меньше 0,3%. Порог по умолчанию должен пропускать первого
# и отсекать второе.
SW, SH = 704, 576
far_person = {"x": 300, "y": 300, "w": 60, "h": 120}  # 1.78% площади
real_noise = {"x": 400, "y": 300, "w": 20, "h": 20}   # 0.10% площади
check("размер: человек вдали проходит на реальном кадре 704x576",
      store.should_report(cfg_with(min_object_area=0.004),
                          "person", 0.7, far_person, SW, SH) is True)
check("размер: шум на реальном кадре отсечён",
      store.should_report(cfg_with(min_object_area=0.004),
                          "person", 0.9, real_noise, SW, SH) is False)

# 400x800 = 320000 ≈ 15% — нормальный человек в кадре, проходит.
big = {"x": 700, "y": 200, "w": 400, "h": 800}
check("размер: крупный объект проходит",
      store.should_report(cfg_with(min_object_area=0.02), "person", 0.9, big, FW, FH) is True)

# Объект на весь кадр: смена освещения или запотевание объектива.
whole = {"x": 0, "y": 0, "w": 1920, "h": 1080}
check("размер: весь кадр отсечён как ложный",
      store.should_report(cfg_with(max_object_area=0.9), "person", 0.9, whole, FW, FH) is False)

# Форма рамки: 1600x40 — это тень или столб, отношение 40:1.
shadow = {"x": 100, "y": 500, "w": 1600, "h": 40}
check("форма: вытянутая тень отсечена",
      store.should_report(cfg_with(max_aspect_ratio=5.0, min_object_area=0.0001),
                          "person", 0.9, shadow, FW, FH) is False)
check("форма: без проверки тень проходит",
      store.should_report(cfg_with(max_aspect_ratio=0, min_object_area=0.0001),
                          "person", 0.9, shadow, FW, FH) is True)

# Человек 400x800 — отношение 2:1, проходит.
check("форма: человек 2:1 проходит",
      store.should_report(cfg_with(max_aspect_ratio=5.0), "person", 0.9, big, FW, FH) is True)

# Неподвижность: стул или тень на месте не должен давать события.
static_cfg = cfg_with(static_seconds=60.0)
chair = {"x": 900, "y": 500, "w": 200, "h": 200}
check("статика: первый кадр не блокируется",
      store.is_static(static_cfg, "cam", "chair", chair, FW, FH) is False)
check("статика: сразу же — ещё не время",
      store.is_static(static_cfg, "cam", "chair", chair, FW, FH) is False)

# Сдвиг больше допуска (2% кадра) — отсчёт начинается заново.
moved = {"x": 1000, "y": 500, "w": 200, "h": 200}
check("статика: сдвиг сбрасывает отсчёт",
      store.is_static(static_cfg, "cam", "chair", moved, FW, FH) is False)

# Обнуление состояния при выключении детекции
store.reset_static_state("cam", "chair")
check("статика: состояние сбрасывается",
      ("cam", "chair") not in store._static_state)

# Без настройки проверка выключена
check("статика: при static_seconds=0 не проверяется",
      store.is_static(cfg_with(static_seconds=0), "cam", "chair", chair, FW, FH) is False)

# --- Лица только при человеке в кадре ---
# detect_types включаем явно: без "face" распознавание отключено для камеры,
# и проверка условия никогда не дойдёт до человека в кадре.
face_cfg = cfg_with(detect_types=["object", "face"],
                    face_requires_person=True, face_min_confidence=0.6)
check("лица: без человека не распознаём",
      store.should_recognize_faces(face_cfg, []) is False)
check("лица: слабый человек не считается",
      store.should_recognize_faces(face_cfg, [
          {"object_class": "person", "confidence": 0.4}]) is False)
check("лица: уверенный человек включает распознавание",
      store.should_recognize_faces(face_cfg, [
          {"object_class": "person", "confidence": 0.8}]) is True)
check("лица: кот не включает распознавание",
      store.should_recognize_faces(face_cfg, [
          {"object_class": "cat", "confidence": 0.99}]) is False)

# Отключение требования — для камер, где лица ищут без людей в кадре.
check("лица: без требования распознаём всегда",
      store.should_recognize_faces(
          cfg_with(detect_types=["object", "face"], face_requires_person=False),
          []) is True)

# Выключенные лица не распознаются даже при человеке.
check("лица: выключены в настройках",
      store.should_recognize_faces(
          cfg_with(detect_types=["object"], face_requires_person=False), [
              {"object_class": "person", "confidence": 0.9}]) is False)

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)} — {failures}")
    raise SystemExit(1)

# --- Повторы событий по номеру ---
#
# Стоящая во дворе машина распознаётся дважды в секунду. Без подавления это
# дало на живой камере 481 событие за восемь минут, а уведомления шли
# непрерывно. Проверяем: одно событие на номер, пока он в кадре; другой
# номер проходит сразу; при выключенной паузе не подавляем ничего.
plate_store = DetectionConfigStore("")
plate_cfg = cfg_with(cooldown_sec=30)

check("номера: первый раз про номер сообщаем",
      plate_store.plate_reported_recently("cam1", "E217HT14", plate_cfg) is False)
check("номера: повтор, пока машина в кадре, не сообщаем",
      plate_store.plate_reported_recently("cam1", "E217HT14", plate_cfg) is True)
check("номера: другой номер сообщаем сразу",
      plate_store.plate_reported_recently("cam1", "A123BC77", plate_cfg) is False)
check("номера: та же машина на другой камере — своё событие",
      plate_store.plate_reported_recently("cam2", "E217HT14", plate_cfg) is False)
check("номера: пауза выключена — не подавляем",
      plate_store.plate_reported_recently("cam3", "E217HT14", cfg_with(cooldown_sec=0)) is False
      and plate_store.plate_reported_recently("cam3", "E217HT14", cfg_with(cooldown_sec=0)) is False)

# --- Дрожание распознавания ---
#
# Один и тот же номер на соседних кадрах читается по-разному: на живой
# камере выходило E217HT14, E217HT16, E217HY14, E217HT17 — и каждое новое
# прочтение давало отдельное событие с уведомлением. Пока номер виден,
# расхождение в один символ — это дрожание, а не вторая машина.
check("похожесть: одна буква — тот же номер",
      similar_plate("E217HT14", "E217HT16") is True)
check("похожесть: два отличия — разные номера",
      similar_plate("E217HT14", "E217AB14") is False)
check("похожесть: разные длины — разные номера",
      similar_plate("E217H", "E217HT14") is False)
# Потеря или лишний крайний символ — тот же номер. На стенде 12.12.2026 один
# проезд дал K136TK14, K136TK147 и K136TK12: три события на одну машину.
check("похожесть: лишний символ справа — тот же номер",
      similar_plate("K136TK14", "K136TK147") is True)
check("похожесть: пропущенный символ в середине — тот же номер",
      similar_plate("K136T147", "K136TK147") is True)
check("похожесть: два разных символа при разной длине — разные номера",
      similar_plate("E031PP47", "E011PT47") is False)
check("похожесть: разные хвосты — разные номера",
      similar_plate("K136TK12", "K136TK147") is False)
# Усечённое чтение (проглочен последний знак) — тот же номер: иначе событие
# с полным текстом после усечённого проходит фильтр повторов как «новый».
check("похожесть: усечённое чтение — тот же номер",
      similar_plate("E426CK116", "E426CK11") is True
      and similar_plate("A123BC77", "A123BC777") is True)

check("номера: второе прочтение того же номера подавляем",
      plate_store.plate_reported_recently("cam4", "E217HT14", plate_cfg) is False
      and plate_store.plate_reported_recently("cam4", "E217HT16", plate_cfg) is True)
check("номера: третье прочтение тоже подавляем",
      plate_store.plate_reported_recently("cam4", "E217HY14", plate_cfg) is True)
check("номера: другая машина (два отличия) — новое событие",
      plate_store.plate_reported_recently("cam4", "A123BC77", plate_cfg) is False)
# Событие ушло с усечённым текстом, затем лучший полный текст —
# это тот же визит машины, а не второй номер: подавление обязано узнать.
check("номера: полный текст после усечённого — не второе событие",
      plate_store.plate_reported_recently("cam7", "A123BC77", plate_cfg) is False
      and plate_store.plate_reported_recently("cam7", "A123BC777", plate_cfg) is True)

# --- Повторный проезд того же номера ---
#
# На стенде 21.12.2026 номер K136TK147 дал событие один раз, а следующие
# проезды той же машины событий не давали: отметка «номер виден» обновляла
# запись, даже если она уже устарела по паузе, и проверка повторов считала
# номер только что сообщённым. Проверяем оба края: пока номер в кадре —
# запись не устаревает; после паузы — новый проезд становится событием.
repeat_store = DetectionConfigStore("")
check("номера: первый проезд — событие",
      repeat_store.plate_reported_recently("cam9", "E217HT14", plate_cfg) is False)
# Спустя минуту: машина уехала, память о проезде устарела.
repeat_store._plate_reported["cam9"]["E217HT14"] -= 60
repeat_store._plate_last_text["cam9"] = ("E217HT14", time.time() - 60)
repeat_store.mark_plate_seen("cam9", "E217HT14", plate_cfg)
check("номера: после паузы тот же номер — снова событие",
      repeat_store.plate_reported_recently("cam9", "E217HT14", plate_cfg) is False)

in_sight_store = DetectionConfigStore("")
check("номера (в кадре): первое событие",
      in_sight_store.plate_reported_recently("camA", "E217HT14", plate_cfg) is False)
in_sight_store._plate_reported["camA"]["E217HT14"] -= 20  # 20 из 30 с паузы
in_sight_store._plate_last_text["camA"] = ("E217HT14", time.time() - 20)
in_sight_store.mark_plate_seen("camA", "E217HT14", plate_cfg)
check("номера (в кадре): пока номер видно, запись не устаревает",
      in_sight_store.plate_reported_recently("camA", "E217HT14", plate_cfg) is True)

# --- Серия кадров одного проезда ---
#
# На въезде 12.12.2026 одна машина за две секунды прочиталась как N136TK114,
# K136TK142 и W136TK144 — три события и три уведомления на один проезд.
# Похожестью такие варианты не ловятся (OCR путает два-три символа), а по
# времени они рядом: вся серия укладывается в пару секунд.
burst_store = DetectionConfigStore("")
check("серия: первое прочтение проезда — событие",
      burst_store.plate_reported_recently("cam5", "N136TK114", plate_cfg) is False)
check("серия: другое прочтение той же машины в пределах паузы не считается новой",
      burst_store.plate_reported_recently("cam5", "K136TK142", plate_cfg) is True)
check("серия: третье прочтение тоже подавлено",
      burst_store.plate_reported_recently("cam5", "W136TK144", plate_cfg) is True)

# Через паузу серии та же камера должна снова выдавать события: иначе машина,
# приехавшая следом, осталась бы без записи.
burst_store._plate_last_text["cam5"] = (
    burst_store._plate_last_text["cam5"][0],
    burst_store._plate_last_text["cam5"][1] - PLATE_BURST_SEC - 0.1)
check("серия: после паузы другой номер даёт новое событие",
      burst_store.plate_reported_recently("cam5", "A123BC77", plate_cfg) is False)

# Пока машина в кадре, запись не должна устаревать по паузе: иначе тот же
# стоящий номер приносит событие заново раз в cooldown_sec (проверено на
# живой камере). mark_plate_seen обновляет «видели» на каждом распознавании.
seen_store = DetectionConfigStore("")
seen_cfg = cfg_with(cooldown_sec=30)
check("видимость: первое событие выдаём",
      seen_store.plate_reported_recently("cam5", "E217HT14", seen_cfg) is False)
seen_store.mark_plate_seen("cam5", "E217HT16", seen_cfg)  # другое прочтение того же
check("видимость: после отметки повтор не выдаём",
      seen_store.plate_reported_recently("cam5", "E217HY14", seen_cfg) is True)
check("видимость: отметка не создаёт записей для чужих номеров",
      seen_store.plate_reported_recently("cam6", "A123BC77", seen_cfg) is False
      and seen_store.plate_reported_recently("cam6", "A123BC77", seen_cfg) is True)

# Лица и номера приходят от отдельного движка распознавания: трекера у них
# нет, и проверка линии не должна принимать их за объекты без track_id.
# Иначе журнал каждые 10 минут пишет об отказе трекера, хотя машины и люди
# получают идентификаторы — так настоящее предупреждение теряется в шуме.
check("трек: лица и номера не считаются объектами без трека",
      missing_track_objects([
          {"object_class": "face", "track_id": None},
          {"object_class": "plate", "track_id": None},
      ]) == 0)
check("трек: машина без идентификатора считается пропущенной",
      missing_track_objects([
          {"object_class": "car", "track_id": None},
          {"object_class": "person", "track_id": 12},
      ]) == 1)
check("трек: события распознавания входят в набор классов",
      RECOGNITION_CLASSES == frozenset({"face", "plate"}))

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)} — {failures}")
    raise SystemExit(1)
print("Все тесты пройдены")

# --- Причины отказа: журнал решений -------------------------------------
#
# Оператор видит в кадре машину, а события нет. Без причины это неотличимо
# от поломки, поэтому каждый фильтр умеет назвать код отказа. Коды несут
# числа: по ним видно, что именно менять в настройках.

check("причина: мелкая рамка",
      store.object_filter_reason(cfg_with(min_object_area=0.004), "person",
                                 0.9, tiny, FW, FH).startswith("too_small:"))

check("причина: слишком крупная рамка",
      store.object_filter_reason(cfg_with(max_object_area=0.5), "person", 0.9,
                                 {"x": 0, "y": 0, "w": 1900, "h": 1000},
                                 FW, FH).startswith("too_large:"))

check("причина: вытянутая рамка",
      store.object_filter_reason(cfg_with(max_aspect_ratio=2.0), "person", 0.9,
                                 {"x": 100, "y": 100, "w": 600, "h": 100},
                                 FW, FH).startswith("aspect:"))

check("причина: низкая уверенность",
      store.object_filter_reason(cfg_with(min_confidence=0.6), "person", 0.42,
                                 small, FW, FH).startswith("low_confidence:"))

check("причина: класс не разрешён",
      store.object_filter_reason(cfg_with(object_classes=["car"]), "person", 0.9,
                                 small, FW, FH).startswith("class_not_allowed:"))

check("причина: объект вне зоны",
      store.object_filter_reason(
          cfg_with(zone=[{"x": 0.0, "y": 0.0}, {"x": 0.2, "y": 0.0},
                         {"x": 0.2, "y": 0.2}, {"x": 0.0, "y": 0.2}]),
          "person", 0.9, small, FW, FH) == "outside_zone")

check("причина: объект в чёрной зоне",
      store.object_filter_reason(
          cfg_with(ignore_zones=[[{"x": 0.0, "y": 0.0}, {"x": 1.0, "y": 0.0},
                                  {"x": 1.0, "y": 1.0}, {"x": 0.0, "y": 1.0}]]),
          "person", 0.9, small, FW, FH) == "ignore_zone")

check("причина: объект прошёл фильтры — причины нет",
      store.object_filter_reason(cfg_with(), "person", 0.9, small, FW, FH) == "")

check("причина: тип object выключен",
      store.should_report_reason(cfg_with(detect_types=["line"]), "person", 0.9,
                                 small, FW, FH) == "objects_disabled")
