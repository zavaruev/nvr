"""Тесты подтверждения номеров по кадрам.

Главные сценарии — с реальных камер и корпусного замера:

1. Одна и та же машина читается с «гуляющей» длиной: полное чтение и
   усечённое (проглочен последний символ) раньше не складывались в
   одну группу — событием мог стать более слабый усечённый текст.

2. Лучшее чтение выбирается по уверенности с гистерезисом: новое
   чтение занимает место текущего, только когда заметно увереннее.

3. Направление движения считается по центрам рамок и приходит
   кратным 15°, в шкале атрибутики машин (верх кадра — 0°).
"""
import sys
import os

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from dataclasses import dataclass, field, replace

import plate_confirm as pc

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


@dataclass
class Probe:
    text: str
    confidence: float
    bbox: dict = field(default_factory=dict)


def bbox(x, y):
    # Размер — как у номера в кадре зоны: перемещение между кадрами
    # должно влезать в запас близости рамок, а тесты двигают номер
    # заметно (десятки пикселей), чтобы направление было однозначным.
    return {"x": x, "y": y, "w": 200, "h": 100}


print("\n=== дистанция редактирования ===")
check("равные строки похожи", pc.edit_distance_at_most_one("A123BC77", "A123BC77"))
check("один символ заменён", pc.edit_distance_at_most_one("E217HT14", "E217HT16"))
check("последний символ проглочен",
      pc.edit_distance_at_most_one("A123BC777", "A123BC77"))
check("лишний символ вставлен",
      pc.edit_distance_at_most_one("A123BC77", "A123BC777"))
check("два отличия не похожи", pc.edit_distance_at_most_one("A123BC77", "A123BC66") is False)
check("разные длины на два символа не похожи",
      pc.edit_distance_at_most_one("A123BC775", "A123BC7") is False)

print("\n=== подтверждение подряд ===")
c = pc.PlateConfirm(confirm_frames=2)
ok = c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
check("первый кадр не подтверждает", ok == [])
ok = c.feed("cam", [Probe("A123BC77", 0.9)], now=1.4)
check("второй кадр подтверждает", len(ok) == 1 and ok[0].probe.text == "A123BC77")

# Пропуск кадра обнуляет счётчик: подтверждение требует подряд, а не
# накопление, и один кадр текстуры не может дотянуть до события.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
c.feed("cam", [Probe("B999XX99", 0.5)], now=1.4)
ok = c.feed("cam", [Probe("A123BC77", 0.9)], now=1.8)
check("разрыв сбрасывает счётчик", ok == [])

print("\n=== большинство голосов ===")
# Повторённое чтение важнее одиночного полного: раньше при ничьей
# побеждало длинное, но живая камера дала обратное — длинные строки
# с лишней цифрой приходили по разу, а настоящее чтение повторялось.
c = pc.PlateConfirm(confirm_frames=3)
c.feed("cam", [Probe("A123BC77", 0.99)], now=1.0)          # повторяется
c.feed("cam", [Probe("A123BC77", 0.99)], now=1.4)
ok = c.feed("cam", [Probe("A123BC777", 0.93)], now=1.8)     # один раз и полнее
check("повторённое чтение важнее одиночного полного",
      len(ok) == 1 and ok[0].probe.text == "A123BC77",
      f"→ {ok[0].probe.text if ok else '-'}")

# Живой случай: один автомобиль (Changan CS55 Plus) читается за проезд
# то с проглоченной цифрой региона, то полностью. Раньше побеждало самое
# уверенное чтение — и проезды публиковались разными строками, а поиск по
# архиву находил только один из них.
c = pc.PlateConfirm(confirm_frames=4)
c.feed("cam", [Probe("K136TK14", 0.93)], now=1.0)          # усечённое и уверенное
c.feed("cam", [Probe("K136TK147", 0.72)], now=1.4)         # полное, слабее
c.feed("cam", [Probe("K136TK147", 0.71)], now=1.8)
ok = c.feed("cam", [Probe("K136TK147", 0.90)], now=2.2)
check("большинство важнее случайного уверенного чтения",
      len(ok) == 1 and ok[0].probe.text == "K136TK147",
      f"→ {ok[0].probe.text if ok else '-'}")

# При равенстве голосов решает сумма уверенностей, а не порядок кадров.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("E217HT16", 0.60)], now=1.0)
ok = c.feed("cam", [Probe("E217HT14", 0.95)], now=1.4)
check("при равенстве голосов побеждает уверенное чтение",
      len(ok) == 1 and ok[0].probe.text == "E217HT14",
      f"→ {ok[0].probe.text if ok else '-'}")
# Уверенность опубликованного номера — средняя по его голосам: одно
# случайное «уверенное» чтение не должно ее задирать.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("E217HT16", 0.80)], now=1.0)
ok = c.feed("cam", [Probe("E217HT16", 0.60)], now=1.4)
check("уверенность — средняя по голосам",
      len(ok) == 1 and abs(ok[0].probe.confidence - 0.70) < 1e-6,
      f"→ {ok[0].probe.confidence if ok else '-'}")

print("\n=== уверенность не решает в одиночку ===")

# Явно слабое усечённое чтение не сместит уверенное полное.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC777", 0.95)], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.60)], now=1.4)
check("слабое усечённое не смещает полное",
      len(ok) == 1 and ok[0].probe.text == "A123BC777")

print("\n=== большинство важнее гистерезиса ===")
c = pc.PlateConfirm(confirm_frames=3)
c.feed("cam", [Probe("E217HT16", 0.90)], now=1.0)
c.feed("cam", [Probe("E217HT14", 0.91)], now=1.4)
ok = c.feed("cam", [Probe("E217HT16", 0.90)], now=1.8)
check("повторённое чтение не смещается другим на один голос",
      len(ok) == 1 and ok[0].probe.text == "E217HT16")

c = pc.PlateConfirm(confirm_frames=3)
c.feed("cam", [Probe("E217HT16", 0.70)], now=1.0)
c.feed("cam", [Probe("E217HT16", 0.70)], now=1.4)
ok = c.feed("cam", [Probe("E217HT14", 0.95)], now=1.8)
check("одинокое уверенное чтение не перебивает два слабых",
      len(ok) == 1 and ok[0].probe.text == "E217HT16")

print("\n=== по одному событию на группу ===")
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9), Probe("A123BC777", 0.9)], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.9), Probe("A123BC777", 0.9)], now=1.4)
check("двойное чтение — одно событие", len(ok) == 1)
# Дубль одного номера — не только рамка: поздний дубль с более полным
# текстом обязан участвовать в выборе лучшего чтения, а не отбрасываться
# первым совпавшим.
check("дубль доставляет полное чтение",
      ok[0].probe.text == "A123BC777", f"→ {ok[0].probe.text}")
# и в обратном порядке кандидатов — выбор от порядка не зависит
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC777", 0.9), Probe("A123BC77", 0.9)], now=1.0)
ok = c.feed("cam", [Probe("A123BC777", 0.9), Probe("A123BC77", 0.9)], now=1.4)
check("полное чтение не зависит от порядка кандидатов",
      len(ok) == 1 and ok[0].probe.text == "A123BC777",
      f"→ {ok[0].probe.text if ok else '-'}")

print("\n=== порог в один кадр ===")
# PLATE_CONFIRM_FRAMES=1 отключает подтверждение: новый номер обязан
# подтверждаться сразу, без второго кадра.
c = pc.PlateConfirm(confirm_frames=1)
ok = c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
check("первый кадр при пороге 1 подтверждает",
      len(ok) == 1 and ok[0].probe.text == "A123BC77")

print("\n=== вторая машина с похожим номером ===")
# Два номера, отличающихся на один символ, в разных частях кадра — это
# две машины: похожесть текста не должна съедать вторую группу.
# Порядок кандидатов на следующем кадре меняется — группы не путаются.
two_far = [Probe("A123BC77", 0.9, bbox(0, 0)), Probe("A123BC777", 0.9, bbox(400, 400))]
two_swapped = [Probe("A123BC777", 0.9, bbox(400, 400)), Probe("A123BC77", 0.9, bbox(0, 0))]
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", two_far, now=1.0)
ok = c.feed("cam", two_swapped, now=1.4)
check("похожие номера в разных местах кадра — два события",
      len(ok) == 2, f"→ {len(ok)}")
check("каждой машине — свой текст",
      {o.probe.text for o in ok} == {"A123BC77", "A123BC777"},
      f"→ {[o.probe.text for o in ok]}")

print("\n=== пауза и пустые кадры ===")
# Подтверждение требует подряд идущих кадров: пустой кадр гасит группы,
# и счётчик начинается заново.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
c.feed("cam", [], now=1.4)
ok = c.feed("cam", [Probe("A123BC77", 0.9)], now=1.8)
check("пустой кадр сбрасывает счётчик", ok == [])
# Долгая пауза без обработанных кадров — то же самое: тянуть старое
# чтение через секунды тишины нельзя (номер уже уехал).
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.99)], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.5)], now=9.0)
check("пауза дольше STALE_TTL гасит группы", ok == [])
# Пустой кадр не обнуляет диагностическое усреднение: нулевого чтения
# не было, обнулять накопленное нечем.
c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
c.feed("cam", [], now=1.4)
check("усреднение не обнуляется пустым кадром", c.conf_ema("cam") == 0.9)

print("\n=== непрерывность по последнему чтению ===")
# Цепочка «77 → 78 → 88»: соседние чтения отличаются на один знак, первое
# и последнее — на два. Непрерывность группы определяется последним
# наблюдением, а не лучшим чтением, — иначе третий кадр открыл бы новую
# группу и сорвал подтверждение.
c = pc.PlateConfirm(confirm_frames=3)
c.feed("cam", [Probe("A123BC77", 0.8, bbox(10, 10))], now=1.0)
c.feed("cam", [Probe("A123BC78", 0.8, bbox(11, 10))], now=1.4)
ok = c.feed("cam", [Probe("A123BC88", 0.8, bbox(12, 10))], now=1.8)
check("цепочка чтений остаётся одной группой",
      len(ok) == 1, f"→ {[x.probe.text for x in ok]}")

print("\n=== направление ===")
c = pc.PlateConfirm(confirm_frames=2)
p = Probe("A123BC77", 0.9, bbox(0, 100))
p2 = Probe("A123BC77", 0.9, bbox(0, 50))       # вверх по кадру
ok = c.feed("cam", [p], now=1.0)
ok += c.feed("cam", [p2], now=1.4)
check("движение вверх — 0°", ok[-1].direction == 0, f"→ {ok[-1].direction}")

c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 0))], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.9, bbox(50, 0))], now=1.4)
check("движение вправо — 90°", ok[-1].direction == 90, f"→ {ok[-1].direction}")

c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 0))], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 100))], now=1.4)
check("движение вниз — 180°", ok[-1].direction == 180, f"→ {ok[-1].direction}")

c = pc.PlateConfirm(confirm_frames=2)
c.feed("cam", [Probe("A123BC77", 0.9, bbox(100, 0))], now=1.0)
ok = c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 0))], now=1.4)
check("движение влево — 270°", ok[-1].direction == 270, f"→ {ok[-1].direction}")

# OCR кадров идёт параллельно и заканчивается не по порядку: позже
# пришедший СТАРЫЙ кадр не должен переворачивать направление —
# порядок задают метки времени приёма, а не порядок вызовов.
c = pc.PlateConfirm(confirm_frames=2)
ok = c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 50))], now=1.4)   # новый кадр
ok += c.feed("cam", [Probe("A123BC77", 0.9, bbox(0, 100))], now=1.0)  # старый, поздний
check("внеочередной старый кадр не переворачивает направление",
      ok[-1].direction == 0, f"→ {ok[-1].direction}")

print("\n=== гейт движения ждёт незакрытое подтверждение ===")
c = pc.PlateConfirm(confirm_frames=2)
check("пустая камера не ждёт", c.pending("cam", 1.0) is False)
c.feed("cam", [Probe("A123BC77", 0.9)], now=1.0)
check("активная группа ждёт", c.pending("cam", 1.4) is True)
check("через 15с тишины не ждёт", c.pending("cam", 16.0) is False)

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)} — {failures}")
    raise SystemExit(1)
print("Все тесты пройдены")
