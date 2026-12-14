"""Юнит-тест: забытые и пропавшие предметы.

Запуск:
  python3 test_abandoned.py

Модели и база не нужны — только модуль abandoned.
"""
import sys

sys.path.insert(0, "/app")

from abandoned import AbandonedTracker

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


W, H = 800, 448
BAG = {"object_class": "backpack", "confidence": 0.7, "track_id": 7,
       "bbox": {"x": 300, "y": 200, "w": 80, "h": 100}}
PERSON_FAR = {"object_class": "person", "confidence": 0.9, "track_id": 1,
              "bbox": {"x": 0, "y": 0, "w": 60, "h": 120}}
PERSON_NEAR = {"object_class": "person", "confidence": 0.9, "track_id": 2,
               "bbox": {"x": 340, "y": 190, "w": 60, "h": 120}}


def frame(events):
    return [dict(e) for e in events]


# 1. Сумка стоит 60 секунд, никого рядом — забытый предмет.
t = AbandonedTracker()
out = []
for i in range(0, 61, 5):
    out = t.update("cam", frame([BAG]), W, H, now=1000.0 + i,
                   classes={"backpack"}, static_seconds=60)
check("предмет без человека становится забытым",
      len(out) == 1 and out[0]["metadata"].get("abandoned") is True, str(out))

# 2. Повторно не сообщает, пока предмет там же.
out = t.update("cam", frame([BAG]), W, H, now=1070.0,
               classes={"backpack"}, static_seconds=60)
check("повторно не сообщает о том же предмете", out == [], str(out))

# 3. Человек стоит рядом — предмет не забыт.
t2 = AbandonedTracker()
out = []
for i in range(0, 61, 5):
    out = t2.update("cam", frame([BAG, PERSON_NEAR]), W, H, now=2000.0 + i,
                    classes={"backpack"}, static_seconds=60)
check("человек рядом — не считается забытым", out == [], str(out))

# 4. Предмет сдвинулся — отсчёт начинается заново.
t3 = AbandonedTracker()
t3.update("cam", frame([BAG]), W, H, now=3000.0,
          classes={"backpack"}, static_seconds=60)
moved = dict(BAG)
moved["bbox"] = {"x": 500, "y": 200, "w": 80, "h": 100}
out = t3.update("cam", frame([moved]), W, H, now=3050.0,
                classes={"backpack"}, static_seconds=60)
check("сдвинувшийся предмет не забыт", out == [], str(out))
out = t3.update("cam", frame([moved]), W, H, now=3060.0,
                classes={"backpack"}, static_seconds=60)
check("после сдвига отсчёт начат заново", out == [], str(out))

# 5. Пропажа: предмет был забыт, потом исчез без человека — событие removed.
t4 = AbandonedTracker(gone_seconds=5.0)
for i in range(0, 61, 5):
    t4.update("cam", frame([BAG]), W, H, now=4000.0 + i,
              classes={"backpack"}, static_seconds=60)
out = t4.update("cam", frame([PERSON_FAR]), W, H, now=4075.0,
                classes={"backpack"}, static_seconds=60)
check("исчезнувший забытый предмет — пропажа",
      len(out) == 1 and out[0]["metadata"].get("removed") is True, str(out))

# 6. Предмет исчез, но рядом был человек — это не пропажа, а «унесли».
t5 = AbandonedTracker(gone_seconds=5.0)
for i in range(0, 61, 5):
    t5.update("cam", frame([BAG]), W, H, now=5000.0 + i,
              classes={"backpack"}, static_seconds=60)
t5.update("cam", frame([BAG, PERSON_NEAR]), W, H, now=5062.0,
          classes={"backpack"}, static_seconds=60)
out = t5.update("cam", frame([PERSON_FAR]), W, H, now=5075.0,
                classes={"backpack"}, static_seconds=60)
check("предмет унесли при человеке — не пропажа", out == [], str(out))

# 7. Класс вне списка не отслеживается.
t6 = AbandonedTracker()
out = []
for i in range(0, 61, 5):
    out = t6.update("cam", frame([BAG]), W, H, now=6000.0 + i,
                    classes={"handbag"}, static_seconds=60)
check("класс вне списка не считается", out == [], str(out))

# 8. Объект без track_id не отслеживается (непроверяемо).
t7 = AbandonedTracker()
bag_no_id = dict(BAG)
bag_no_id["track_id"] = None
out = []
for i in range(0, 61, 5):
    out = t7.update("cam", frame([bag_no_id]), W, H, now=7000.0 + i,
                    classes={"backpack"}, static_seconds=60)
check("без track_id не считается", out == [], str(out))

print()
if failures:
    print("ПРОВАЛЕНО:", ", ".join(failures))
    sys.exit(1)
print("ВСЁ ПРОШЛО")
