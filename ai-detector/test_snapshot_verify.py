"""Юнит-тест: проверка снимка события на наличие объекта.

Запуск:
  python3 test_snapshot_verify.py

Импортируется только snapshot_verify — в нём нет numpy, OpenCV и моделей,
поэтому тест можно гонять без загрузки детектора.
"""
import sys

sys.path.insert(0, "/app")

from snapshot_verify import (
    bbox_center_inside,
    bbox_iou,
    in_ignore_zone,
    keeps_object,
    parent_classes,
    pick_focus,
    to_fraction,
)

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


def box(x, y, w, h):
    return {"x": x, "y": y, "w": w, "h": h}


# --- Классы-родители -------------------------------------------------------
check("объект ищется по своему классу",
      parent_classes("car") == ("car",))
check("лицо ищется как человек",
      parent_classes("face") == ("person",))
check("номер ищется как машина",
      "car" in parent_classes("plate") and "truck" in parent_classes("plate"))

# --- Пиксели → доли кадра --------------------------------------------------
check("рамка переводится в доли кадра",
      to_fraction(box(960, 540, 480, 270), (1920, 1080))
      == box(0.5, 0.5, 0.25, 0.25))
check("нулевая рамка отбрасывается",
      to_fraction(box(10, 10, 0, 20), (1920, 1080)) is None)
check("без размера кадра переводить нечего",
      to_fraction(box(10, 10, 20, 20), None) is None)
check("пустая рамка не ломает проверку",
      to_fraction(None, (1920, 1080)) is None)

# --- IoU и «центр внутри» --------------------------------------------------
check("совпадающие рамки дают IoU 1",
      round(bbox_iou(box(0.1, 0.1, 0.2, 0.2), box(0.1, 0.1, 0.2, 0.2)), 6) == 1.0)
check("непересекающиеся рамки дают IoU 0",
      bbox_iou(box(0.0, 0.0, 0.1, 0.1), box(0.5, 0.5, 0.1, 0.1)) == 0.0)
check("центр малой рамки внутри большой",
      bbox_center_inside(box(0.2, 0.2, 0.4, 0.4), box(0.3, 0.3, 0.05, 0.05)))
check("центр снаружи — не внутри",
      not bbox_center_inside(box(0.2, 0.2, 0.1, 0.1), box(0.6, 0.6, 0.05, 0.05)))

# --- Решение «объект остался на снимке» ------------------------------------
# Смещение за пару секунд: объект сдвинулся на треть своей ширины, IoU
# остаётся выше порога — снимок годный.
expected_car = [{"object_class": "car", "bbox": box(0.40, 0.40, 0.20, 0.20)}]
check("сдвинувшаяся машина остаётся на снимке",
      keeps_object(expected_car,
                   [{"object_class": "car", "bbox": box(0.47, 0.42, 0.20, 0.20)}]))
check("пустой снимок отбрасывается",
      not keeps_object(expected_car, []))
check("другой класс не считается объектом события",
      not keeps_object(expected_car,
                       [{"object_class": "person", "bbox": box(0.40, 0.40, 0.20, 0.20)}]))
check("машина вне кадра — снимок отбрасывается",
      not keeps_object(expected_car,
                       [{"object_class": "car", "bbox": box(0.0, 0.0, 0.05, 0.05)}]))

# Лицо и номер проверяются по родителю: на снимке есть человек/машина, а
# рамка лица/номера лежит внутри неё.
expected_face = [{"object_class": "face", "bbox": box(0.30, 0.30, 0.03, 0.03)}]
check("лицо подтверждается человеком на снимке",
      keeps_object(expected_face,
                   [{"object_class": "person", "bbox": box(0.25, 0.20, 0.25, 0.50)}]))
check("лицо не подтверждается машиной на снимке",
      not keeps_object(expected_face,
                       [{"object_class": "car", "bbox": box(0.25, 0.20, 0.25, 0.50)}]))

expected_plate = [{"object_class": "plate", "bbox": box(0.42, 0.60, 0.06, 0.03)}]
check("номер подтверждается машиной на снимке",
      keeps_object(expected_plate,
                   [{"object_class": "car", "bbox": box(0.30, 0.40, 0.40, 0.40)}]))
check("номер не подтверждается человеком на снимке",
      not keeps_object(expected_plate,
                       [{"object_class": "person", "bbox": box(0.30, 0.40, 0.40, 0.40)}]))

# --- Снимок с другого потока: положение не сравнивается ---------------------
# Основной и субпоток камеры отличаются соотношением сторон и углом обзора,
# поэтому та же машина оказывается в других долях кадра. Проверка по месту
# такой снимок отвергала, хотя объект на нём есть.
elsewhere = [{"object_class": "car", "bbox": box(0.05, 0.05, 0.15, 0.15)}]
check("по месту объект не найден — снимок отбрасывается",
      not keeps_object(expected_car, elsewhere))
check("без сравнения места объект найден — снимок годится",
      keeps_object(expected_car, elsewhere, ignore_position=True))
check("без сравнения места чужой класс всё равно отбрасывается",
      not keeps_object(expected_car,
                       [{"object_class": "person", "bbox": box(0.05, 0.05, 0.15, 0.15)}],
                       ignore_position=True))
check("без сравнения места пустой снимок отбрасывается",
      not keeps_object(expected_car, [], ignore_position=True))

# --- Фокус карточки: рамка на объекте события, а не на чужом ----------------
# Живой случай 01.01.2027, камера «забор»: событие «машина» на дороге, а на
# снимке — припаркованная машина в правой части кадра (она в чёрной зоне).
# Раньше карточка обводила и увеличивала именно её: фокус выбирался по
# размеру рамки, а из всех объектов снимка самый крупный — припаркованный.
parked = {"object_class": "car", "bbox": box(0.80, 0.45, 0.18, 0.20)}
event_car = {"object_class": "car", "bbox": box(0.32, 0.10, 0.18, 0.14)}
found_with_both = [parked, event_car]
expected = box(0.32, 0.10, 0.18, 0.14)
check("фокус — объект события, а не самый крупный",
      pick_focus("car", expected, found_with_both) == 1)
# Объект сдвинулся между кадром детекции и снимком — всё равно он.
shifted = {"object_class": "car", "bbox": box(0.44, 0.10, 0.18, 0.14)}
check("сдвинувшийся объект события остаётся фокусом",
      pick_focus("car", expected, [parked, shifted]) == 1)
# Один объект нужного класса на снимке — это он, даже если место не совпало
# (у потоков камеры бывает разный угол обзора).
check("единственный объект того же класса — фокус",
      pick_focus("car", box(0.05, 0.05, 0.10, 0.10),
                 [{"object_class": "car", "bbox": box(0.60, 0.60, 0.10, 0.10)}]) == 0)
check("объекта события на снимке нет — фокуса нет",
      pick_focus("car", expected, [{"object_class": "person",
                                    "bbox": box(0.3, 0.3, 0.1, 0.1)}]) is None)
# Две чужие машины, ни одна не на месте события — рамку не рисуем вовсе:
# лучше без рамки, чем рамка на чужой машине.
two_foreign = [parked, {"object_class": "car", "bbox": box(0.55, 0.55, 0.1, 0.1)}]
check("несколько чужих машин — фокуса нет",
      pick_focus("car", expected, two_foreign) is None)
# Номер ищется по родителю-машине, лицо — по человеку.
check("номер находит машину-фокус",
      pick_focus("plate", box(0.40, 0.16, 0.05, 0.03),
                 [parked, {"object_class": "car", "bbox": box(0.32, 0.10, 0.18, 0.14)}]) == 1)
check("лицо находит человека-фокус",
      pick_focus("face", box(0.50, 0.30, 0.05, 0.08),
                 [parked, {"object_class": "person", "bbox": box(0.46, 0.25, 0.12, 0.20)}]) == 1)

# --- Чёрные зоны: объект в зоне игнорирования на карточку не попадает -------
# Правая часть кадра «забора» — чёрная зона, там припаркованная машина.
zone = [{"x": 0.78, "y": 0.37}, {"x": 0.99, "y": 0.38},
        {"x": 0.99, "y": 0.97}, {"x": 0.77, "y": 0.97}]
check("припаркованная машина в чёрной зоне — не в кадре событие",
      in_ignore_zone(parked["bbox"], [zone]))
check("машина на дороге в зону не попадает",
      not in_ignore_zone(event_car["bbox"], [zone]))
check("без зон ничего не отбрасывается",
      not in_ignore_zone(parked["bbox"], []))
check("пустая рамка в зону не попадает",
      not in_ignore_zone(None, [zone]))
# Зона из двух точек — не зона (как и в настройках детекции).
check("некорректная зона не учитывается",
      not in_ignore_zone(parked["bbox"], [[{"x": 0.7, "y": 0.3}, {"x": 0.99, "y": 0.97}]]))


print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)} — {failures}")
    raise SystemExit(1)
print("Все тесты пройдены")
