"""Тесты движка mm2: letterbox, декодирование пар и хешей, закачка
файлов, поведение движка во время закачки и порядок этапов в
detect().
"""
import hashlib
import json
import math
import os
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import numpy as np

import vehicle_make as vm

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL  {name} {extra}")
        failures.append(name)


def near(a, b):
    return abs(float(a) - float(b)) < 1e-9


# --- letterbox: контракт входа mm2 ---
print("\n=== letterbox ===")
# Машина шире, чем выше: масштаб по длиной стороне (300 → 224), высота
# 100 → 74, поля сверху и снизу по центру.
crop = np.full((100, 300, 3), 200, np.uint8)
lb = vm.letterbox(crop)
check("выход 224×224", lb.shape == (224, 224, 3), f"{lb.shape}")
# dh = 150, сверху 75, снизу 75: контент занимает строки 75..148.
nonzero_rows = [r for r in range(224) if lb[r].any()]
check("контент по центру: строки 75..148",
      nonzero_rows == list(range(75, 149)), f"{nonzero_rows[:3]}…"
      f"{nonzero_rows[-3:] if nonzero_rows else ''}")
check("высота контента — 74 (масштаб 224/300)", len(nonzero_rows) == 74, "")
check("поля чёрные", not lb[0].any() and not lb[223].any(), "")
check("по ширине поля не нужны", lb[75, 0].any() and lb[75, 223].any(), "")
# Квадратный кроп — без полей вообще.
sq = vm.letterbox(np.full((50, 50, 3), 7, np.uint8))
check("квадрат не обкладывается полями",
      sq.shape == (224, 224, 3) and sq[0, 0, 0] == 7 and sq[223, 223, 0] == 7,
      "")

# --- декодирование пар ---
print("\n=== top_make_model ===")
pairs = [[1, "Lada", "Granta", "Sedan"],
         [2, "Toyota", "Corolla", "Sedan"],
         [3, "Haval", "Jolion", "SUV"]]
# Лучшей парой назначена вторая.
probs = np.array([0.2, 0.7, 0.1])
top = vm.top_make_model(probs, pairs)
check("лучшая пара первой",
      top[0] == ("Toyota", "Corolla", "Sedan", 0.7), f"{top}")

# Только TOP_N=1 пары наружу: вторая не тащится в событие.
check("ровно одна пара", len(top) == 1, f"{top}")

# Рассинхрон таблицы и софтмакса — ошибка загрузки, а не чтения.
try:
    vm.top_make_model(probs[:2], pairs)
    check("рассинхрон таблицы ломает загрузку", False)
except RuntimeError:
    check("рассинхрон таблицы ломает загрузку", True)

# Та же проверка по ширине — на загрузке (ширина порта) и на чтении
# (ширина софтмакса) вызывается одна и та же процедура.
vm.check_pairs_table(pairs, 3)
check("совпадающая ширина таблицы проходит", True)
try:
    vm.check_pairs_table(pairs, 2)
    check("рассинхрон ширины — ошибка загрузки", False)
except RuntimeError:
    check("рассинхрон ширины — ошибка загрузки", True)


# --- декодирование направления и года ---
print("\n=== decode_direction / decode_year ===")
deg, conf = vm.decode_direction([0.0, 1.0, 0.0])
check("вектор вверх — 0°", deg == 0 and conf == 0.0, f"{deg} {conf}")
deg, conf = vm.decode_direction([1.0, 0.0, 2.0])
check("вектор вправо — 90°", deg == 90 and near(conf, math.tanh(2.0)),
      f"{deg} {conf}")
deg, conf = vm.decode_direction([-1.0, 0.0, 1.0])
check("влево — 270°, не -90", deg == 270 and near(conf, math.tanh(1.0)),
      f"{deg} {conf}")

years = [0] + list(range(2000, 2027))
y0, y1, conf = vm.decode_year([10.0, 0.0], years)
check("mu±2σ по индексам: 2007–2011",
      y0 == 2007 and y1 == 2011, f"{y0} {y1}")
check("уверенность года — масса в клетке mu",
      near(conf, math.erf(0.5 / math.sqrt(2))), f"{conf}")
y0, y1, conf = vm.decode_year([10.0, -30.0], years)
check("вырожденный sigma — точный год",
      y0 == 2009 and y1 == 2009 and conf == 1.0, f"{y0} {y1} {conf}")
y0, y1, conf = vm.decode_year([27.0, 3.0], years)
check("диапазон не выходит за таблицу", 0 <= y0 <= y1 <= 2026,
      f"{y0} {y1}")


# --- степенной пулинг не переполняет FP16 ---
print("\n=== stabilize_pooling ===")

try:
    from openvino.runtime import Core, Model, opset13 as ops
except ImportError:
    # Остальные тесты идут без openvino, этому нужен настоящий граф.
    print("  ПРОПУСК: нет openvino")
else:
    def pooling(p, q, keep_dims=False):
        x = ops.parameter([1, 3, 7, 7], np.float32)
        power = ops.power(x, np.float32(p))
        mean = ops.reduce_mean(power, np.array([2, 3], np.int64), keep_dims)
        root = ops.power(mean, np.float32(q))
        # Степень выведена вторым выходом: переполняется именно она.
        return Model([ops.relu(root), power], [x], "pooling")

    def run(model, x):
        net = Core().compile_model(
            model, "CPU", {"INFERENCE_PRECISION_HINT": "f32"})
        out = net(x)
        return np.array(out[0]), float(np.max(out[1]))

    # Каналы: сильный (как на сбойных кропах), слабый и погасший.
    x = np.random.default_rng(1).random((1, 3, 7, 7), np.float32)
    x *= np.array([9.6, 0.05, 0.0], np.float32).reshape(1, 3, 1, 1)
    for keep in (False, True):
        before, peak_before = run(pooling(5.236274, 0.1909755, keep), x)
        model = pooling(5.236274, 0.1909755, keep)
        count = vm.stabilize_pooling(model)
        after, peak_after = run(model, x)
        check(f"пулинг найден, keep_dims={keep}", count == 1, f"{count}")
        check("пример и правда переполняет FP16", peak_before > 65504,
              f"{peak_before:.0f}")
        check("после правки степень не больше единицы", peak_after <= 1.0001,
              f"{peak_after}")
        check("ответ прежний, форма прежняя",
              before.shape == after.shape
              and np.allclose(before, after, rtol=1e-4, atol=1e-6),
              f"{before.ravel()} {after.ravel()}")
    check("корень не обратен степени — граф не трогаем",
          vm.stabilize_pooling(pooling(3.0, 0.5)) == 0)


# --- MakeModelReader.read на фальшивой сети ---
print("\n=== MakeModelReader.read на фальшивой сети ===")


class FakeNet:
    """Отвечает заготовленными выходами голов, помнит входы."""

    def __init__(self, outputs):
        self.outputs = outputs
        self.inputs = []

    def __call__(self, batch):
        self.inputs.append(batch)
        return dict(self.outputs)


def make_reader(mm, color=None, orientation=None, direction=None,
               year=None, threshold=0.5):
    """Собирает читателя на фальшивой сети (без openvino).

    Незаданная голова — как у весов без неё: порт читателя пуст,
    атрибуты головы не заполняются.
    """
    reader = object.__new__(vm.MakeModelReader)
    head_ports = [("mm_port", mm), ("color_port", color),
                  ("orientation_port", orientation),
                  ("direction_port", direction), ("year_port", year)]
    outputs = {}
    for i, (attr, head) in enumerate(head_ports):
        setattr(reader, attr, i if head is not None else None)
        if head is not None:
            outputs[i] = np.asarray(head)[None]
    reader.net = FakeNet(outputs)
    reader.pairs = pairs
    reader.years = years
    reader.threshold = threshold
    return reader


vehicle_crop = np.full((400, 600, 3), 9, np.uint8)

# Цвет: red — четвёртый класс; ракурс: Rear; направление: 90°;
# год: mu=10, sigma=1 → 2008–2012.
color_probs = np.array([0.05, 0.05, 0.05, 0.05, 0.6,
                        0.05, 0.05, 0.05, 0.05])
orientation_probs = np.array([0.2, 0.7, 0.1])

reader = make_reader(probs, color=color_probs,
                     orientation=orientation_probs,
                     direction=[1.0, 0.0, 2.0], year=[10.0, 0.0])
attrs = reader.read(vehicle_crop)
check("пара читается", attrs.make == "Toyota" and attrs.model == "Corolla",
      f"{attrs.make} {attrs.model}")
check("уверенность передаётся", near(attrs.make_confidence, 0.7),
      f"{attrs.make_confidence}")
check("тип кузова — из записи пары", attrs.body_type == "Sedan",
      attrs.body_type)
check("цвет читается", attrs.color == "red" and near(attrs.color_confidence, 0.6),
      f"{attrs.color} {attrs.color_confidence}")
check("ракурс читается",
      attrs.orientation == "Rear" and near(attrs.orientation_confidence, 0.7),
      f"{attrs.orientation} {attrs.orientation_confidence}")
check("направление читается",
      attrs.direction == 90 and near(attrs.direction_confidence, math.tanh(2.0)),
      f"{attrs.direction} {attrs.direction_confidence}")
check("год читается", attrs.year_from == 2007 and attrs.year_to == 2011,
      f"{attrs.year_from} {attrs.year_to}")
# Форма входа и диапазон пикселей: после /255 значения обязаны
# уложиться в 0..1, форма — стать 1×224×224×3.
batch_seen = reader.net.inputs[0]
check("вход приведён к 1×224×224×3",
      batch_seen.shape == (1, 224, 224, 3), f"{batch_seen.shape}")
check("пиксели поделены на 255",
      float(batch_seen.min()) >= 0.0 and float(batch_seen.max()) <= 1.0,
      f"max={float(batch_seen.max()):.4f}")

md = attrs.metadata()
check("metadata: марка, модель, тип, оценка",
      md["vehicle_make"] == "Toyota" and md["vehicle_model"] == "Corolla"
      and md["vehicle_body"] == "Sedan"
      and md["vehicle_make_confidence"] == 0.7,
      f"{md}")
check("metadata: цвет, ракурс, направление, год",
      md["vehicle_color"] == "red" and md["vehicle_orientation"] == "Rear"
      and md["vehicle_direction"] == 90 and md["vehicle_year_from"] == 2007,
      f"{md}")

# Не-числа в оценках (NaN, бесконечность) выгрызают группу целиком:
# иначе метаданные события пронесли бы JSON-литералы NaN/Infinity, и
# строгий парсер на стороне потребителя отбросил бы всё событие, а не
# один атрибут.
bad = vm.VehicleAttrs(make="Toyota", model="Corolla",
                      body_type="Sedan", make_confidence=float("nan"),
                      color="red", color_confidence=float("inf"),
                      orientation="Rear", orientation_confidence=0.9,
                      direction=90, direction_confidence=float("nan"),
                      year_from=2007, year_to=2011,
                      year_confidence=float("inf"))
md = bad.metadata()
check("группы с не-числами не публикуются",
      md == {"vehicle_orientation": "Rear",
             "vehicle_orientation_confidence": 0.9},
      f"{md}")
try:
    json.dumps(md, allow_nan=False)
    check("строгий json собирается", True, "")
except ValueError:
    check("строгий json собирается", False, "")

# Слабая уверенность бракуется порогом — и только марку.
reader = make_reader(np.array([0.45, 0.3, 0.2]), color=color_probs,
                     threshold=0.5)
attrs = reader.read(vehicle_crop)
check("уверенность ниже порога — без марки",
      attrs.make == "" and attrs.model == "" and attrs.body_type == ""
      and attrs.make_confidence == 0.0,
      f"{attrs.make} {attrs.model}")
check("марка за порогом — цвет остаётся", attrs.color == "red",
      attrs.color)
check("metadata без марки не держит полей марки",
      "vehicle_make" not in attrs.metadata()
      and attrs.metadata().get("vehicle_color") == "red",
      f"{attrs.metadata()}")

# Класс unknown в цвете и ракурсе — отказ модели, поля не заполняются.
unknown_color = np.zeros(9)
unknown_color[8] = 1.0
unknown_orientation = np.array([0.05, 0.05, 0.9])
reader = make_reader(probs, color=unknown_color,
                     orientation=unknown_orientation)
attrs = reader.read(vehicle_crop)
check("unknown-цвет не публикуется", attrs.color == "" and
      attrs.color_confidence == 0.0, f"{attrs.color!r}")
check("unknown-ракурс не публикуется", attrs.orientation == "",
      f"{attrs.orientation!r}")

# Пустой кроп — без инференса.
reader = make_reader(probs)
attrs = reader.read(np.zeros((0, 0, 3), np.uint8))
check("пустой кроп — пустое чтение без инференса",
      attrs.make == "" and attrs.color == "" and reader.net.inputs == [],
      "")


def env_set(**kv):
    """Ставит переменные и возвращает сохранённые значения."""
    saved = {}
    for key, value in kv.items():
        saved[key] = os.environ.get(key)
        if value is None:
            os.environ.pop(key, None)
        else:
            os.environ[key] = value
    return saved


def env_restore(saved):
    for key, value in saved.items():
        if value is None:
            os.environ.pop(key, None)
        else:
            os.environ[key] = value


print("\n=== закачка файлов движка ===")
payloads = {
    "saved_model.xml": b"XML",
    "saved_model.bin": b"BIN",
    "model_ids.json": b"JSON",
}
src_dir = tempfile.mkdtemp()
for name, data in payloads.items():
    with open(os.path.join(src_dir, name), "wb") as f:
        f.write(data)

# Локальные имена переименованы, удалённые — канонические: связь
# задаётся явно, а не именем локального файла. bin кладётся рядом
# с переименованным xml.
dst_dir = tempfile.mkdtemp()
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "модель.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "пары.json"))
try:
    check("недостающий набор качается", vm.download_missing())
    with open(os.path.join(dst_dir, "модель.xml"), "rb") as f:
        check("xml под переименованным именем", f.read() == b"XML")
    with open(os.path.join(dst_dir, "модель.bin"), "rb") as f:
        check("bin вычисляется от переименованного xml", f.read() == b"BIN")
    with open(os.path.join(dst_dir, "пары.json"), "rb") as f:
        check("таблица пар на месте", f.read() == b"JSON")
    check("временных файлов не осталось",
          not [f for f in os.listdir(dst_dir) if f.endswith(".part")])
    check("повторный заход ничего не качает", vm.download_missing())
    check("xml качается последним",
          vm.mm2_plan()[-1][0] == "saved_model.xml", "")
finally:
    env_restore(saved)

# Свёрка sha256: имя файла в источнике = хешу.
digests = {name: hashlib.sha256(data).hexdigest()
           for name, data in payloads.items()}
digest_line = " ".join(f"{name}={value}" for name, value in digests.items())
dst_dir = tempfile.mkdtemp()
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "model_ids.json"),
                PLATE_MM2_SHA256=digest_line)
try:
    check("верные хеши проходят", vm.download_missing())
finally:
    env_restore(saved)

# Испорченный хеш: файл не публикуется.
dst_dir = tempfile.mkdtemp()
good = digests["saved_model.xml"]
bad = ("f" if good[0] != "f" else "0") + good[1:]
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "model_ids.json"),
                PLATE_MM2_SHA256=digest_line.replace(good, bad, 1))
try:
    check("несовпавший хеш бракует закачку", not vm.download_missing())
    left = os.listdir(dst_dir)
    check("файл с испорченным хешем не опубликован",
          "saved_model.xml" not in left, f"{left}")
    check("временного файла не осталось",
          not [f for f in left if f.endswith(".part")], "")
finally:
    env_restore(saved)


class Torn:
    """Читается кусок, и связь рвётся: регрессия атомарной закачки."""

    def __init__(self, piece):
        self.piece = piece
        self.done = False
        # Длины нет — как в чанковой отдаче: обрыв ловится ошибкой
        # чтения, а не сверкой длины.
        self.headers = {}

    def read(self, n):
        if not self.done:
            self.done = True
            return self.piece
        raise OSError("обрыв связи")

    def close(self):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


dst_dir = tempfile.mkdtemp()
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "model_ids.json"))
try:
    real_urlopen = vm.urllib.request.urlopen
    vm.urllib.request.urlopen = lambda url, timeout=None: Torn(b"chunk")
    try:
        check("оборванная закачка не удалась", not vm.download_missing())
    finally:
        vm.urllib.request.urlopen = real_urlopen
    check("оборванная закачка не оставила ни файла, ни мусора",
          os.listdir(dst_dir) == [], f"{os.listdir(dst_dir)}")
    check("следующий заход докачивает заново", vm.download_missing())
    with open(os.path.join(dst_dir, "saved_model.xml"), "rb") as f:
        check("файл после докачки цел", f.read() == b"XML")
finally:
    env_restore(saved)

print("\n=== закачка против кэша и обрыва ===")

# Кэш не совпадает со своим пином — его перекачивают, а не
# принимают по наличию: пины могли смениться вместе с релизом или
# весами оператора, и старый файл остался бы в деле.
dst_dir = tempfile.mkdtemp()
with open(os.path.join(dst_dir, "saved_model.xml"), "wb") as f:
    f.write(b"OLD")
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "model_ids.json"),
                PLATE_MM2_SHA256=digest_line)
try:
    check("кэш с чужим хешем перекачивается", vm.download_missing())
    with open(os.path.join(dst_dir, "saved_model.xml"), "rb") as f:
        check("кэш заменён содержимым источника", f.read() == b"XML", "")
finally:
    env_restore(saved)

# Кэш с верными пинами закачку не тревожит: сверка идёт по пину,
# а не по свежести источника.
src_dir2 = tempfile.mkdtemp()
for name, data in payloads.items():
    with open(os.path.join(src_dir2, name), "wb") as f:
        f.write(b"NEW-" + data)
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir2,
                PLATE_MM2_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_MM2_IDS=os.path.join(dst_dir, "model_ids.json"),
                PLATE_MM2_SHA256=digest_line)
try:
    check("кэш с верными пинами закачка не трогает",
          vm.download_missing()
          and open(os.path.join(dst_dir, "saved_model.xml"),
                   "rb").read() == b"XML")
finally:
    env_restore(saved)


class ShortBody:
    """Отдаёт меньше байтов, чем заявляет Content-Length, и закрывается."""

    def __init__(self, data, length):
        self.data = data
        self.headers = {"Content-Length": str(length)}
        self.sent = False

    def read(self, n=-1):
        if self.sent:
            return b""
        self.sent = True
        return self.data

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


# Обрыв по EOF без пина раньше выглядел успешной закачкой: короткий
# файл навсегда занял бы место полного.
dst_dir = tempfile.mkdtemp()
dst = os.path.join(dst_dir, "f.json")
real_urlopen = vm.urllib.request.urlopen
try:
    vm.urllib.request.urlopen = \
        lambda url, timeout=None: ShortBody(b"x" * 40, 100)
    check("обрыв до заявленной длины бракуется без пина",
          not vm._fetch("http://example.invalid/f.json", dst, None))
    check("обрыванный файл не опубликован и не мусорит",
          os.listdir(dst_dir) == [], f"{os.listdir(dst_dir)}")
    vm.urllib.request.urlopen = \
        lambda url, timeout=None: ShortBody(b"x" * 100, 100)
    check("полная длина принимается",
          vm._fetch("http://example.invalid/f.json", dst, None)
          and os.path.exists(dst))
finally:
    vm.urllib.request.urlopen = real_urlopen

# Голое имя файла: пустой dirname раньше ронял закачивающий поток
# (os.makedirs("")), теперь это обычный случай.
cwd = os.getcwd()
os.chdir(tempfile.mkdtemp())
saved = env_set(PLATE_MM2_MODEL_URL="file://" + src_dir,
                PLATE_MM2_MODEL="модель.xml",
                PLATE_MM2_IDS="пары.json")
try:
    check("голое имя файла скачивается",
          vm.download_missing() and os.path.exists("модель.xml")
          and os.path.exists("пары.json"))
finally:
    os.chdir(cwd)
    env_restore(saved)

# Каталог создать нельзя (родитель — файл): неудачный заход
# с предупреждением, а не мёртвый поток закачки.
blocker = os.path.join(tempfile.mkdtemp(), "blocker")
open(blocker, "w").close()
check("сбой создания каталога — неудачный заход, не обвал",
      not vm._fetch("file://" + os.path.join(src_dir, "model_ids.json"),
                    os.path.join(blocker, "x.json"), None))

print("\n=== признаки полного набора ===")
check_dir = tempfile.mkdtemp()
xml = os.path.join(check_dir, "m.xml")
ids = os.path.join(check_dir, "ids.json")
check("без файлов набора нет", not vm.files_complete(xml, ids))
open(xml, "w").close()
check("один xml — не набор", not vm.files_complete(xml, ids))
open(xml[:-4] + ".bin", "w").close()
check("xml с bin, без таблицы пар — не набор", not vm.files_complete(xml, ids))
open(ids, "w").close()
check("полный набор распознаётся", vm.files_complete(xml, ids))

print("\n=== поведение движка во время закачки ===")
# Конструктор ридера всегда падает: сценарии отличаются только
# комплектностью файлов и наличием URL — проверяется логика
# отключения, а не инференс.
import recognition  # noqa: E402

crop_any = np.zeros((10, 30, 3), np.uint8)
work = tempfile.mkdtemp()
orig_init = vm.MakeModelReader.__init__


def broken_init(*args, **kwargs):
    raise RuntimeError("инициализация провалилась")


def recognizer_stub():
    """PlateRecognizer без тяжёлых побочных эффектов конструктора.

    Пути — атрибуты инстанса: классовые уже разрешены при импорте
    модуля, и на env, меняющийся в тесте, не реагируют.
    """
    rec = recognition.PlateRecognizer.__new__(recognition.PlateRecognizer)
    rec.make_engine = "mm2"
    rec.mm2_threshold = 0.5
    rec.MM2_MODEL_PATH = os.path.join(work, "saved_model.xml")
    rec.MM2_IDS_PATH = os.path.join(work, "model_ids.json")
    rec.ov_device = "cpu"
    rec._mm2 = None
    rec._mm2_tried_at = 0.0
    rec._mm2_disabled = False
    return rec


saved = env_set(PLATE_MM2_MODEL_URL="http://example.invalid/release")
vm.MakeModelReader.__init__ = broken_init
try:
    rec = recognizer_stub()
    # xml уже на диске, bin и таблица ещё качаются. Это «качается», а
    # не «сломано»: движок не выключается, слот повтора не тратится —
    # докачку донесёт фоновый поток, и тогда модель загрузится.
    open(rec.MM2_MODEL_PATH, "w").close()
    result = rec._read_vehicle(crop_any)
    check("незавершённая закачка не отключает движок",
          result is None and not rec._mm2_disabled
          and rec._mm2_tried_at == 0.0)

    rec = recognizer_stub()
    open(os.path.splitext(rec.MM2_MODEL_PATH)[0] + ".bin", "w").close()
    open(rec.MM2_IDS_PATH, "w").close()
    result = rec._read_vehicle(crop_any)
    check("полный набор, который не грузится — отключение",
          result is None and rec._mm2_disabled)

    rec = recognizer_stub()
    for path in (rec.MM2_MODEL_PATH,
                 os.path.splitext(rec.MM2_MODEL_PATH)[0] + ".bin",
                 rec.MM2_IDS_PATH):
        if os.path.exists(path):
            os.unlink(path)
    os.environ.pop("PLATE_MM2_MODEL_URL", None)
    result = rec._read_vehicle(crop_any)
    check("файлов нет и качать неоткуда — отключение",
          result is None and rec._mm2_disabled)
    os.environ["PLATE_MM2_MODEL_URL"] = "http://example.invalid/release"

    rec = recognizer_stub()
    result = rec._read_vehicle(crop_any)
    check("файлов нет, но закачка объявлена — ждём",
          result is None and not rec._mm2_disabled
          and rec._mm2_tried_at == 0.0)
finally:
    vm.MakeModelReader.__init__ = orig_init
    env_restore(saved)

print("\n=== читаются атрибуты через заглушку ридера ===")


class StubReader:
    """Атрибуты фиксированные, как у настоящего ридера после порога."""

    def read(self, crop):
        return vm.VehicleAttrs(make="Lada", model="Granta",
                               body_type="Sedan", make_confidence=0.81,
                               color="white", color_confidence=0.9)


rec = recognizer_stub()
rec._mm2 = StubReader()
attrs = rec._read_vehicle(crop_any)
check("заглушка отдаёт марку",
      attrs.make == "Lada" and attrs.model == "Granta"
      and attrs.body_type == "Sedan" and near(attrs.make_confidence, 0.81),
      f"{attrs.make} {attrs.model}")
check("заглушка отдаёт цвет",
      attrs.color == "white" and near(attrs.color_confidence, 0.9),
      f"{attrs.color}")

rec = recognizer_stub()
rec._mm2_disabled = True
check("отключённый движок не зовёт сеть",
      rec._read_vehicle(crop_any) is None and rec._mm2 is None)


class ExplodingReader:
    def read(self, crop):
        raise RuntimeError("сбой инференса")


rec = recognizer_stub()
rec._mm2 = ExplodingReader()
check("сбой кропа — None, без исключения",
      rec._read_vehicle(crop_any) is None, "")

print("\n=== detect: OCR раньше атрибутики ===")


def detect_stub(reader):
    """PlateRecognizer под detect() — с заглушками внутренних шагов.

    Поиск машин и OCR подменяются: проверяется порядок этапов, а не
    их точность. Два номера внутри двух машин — рабочий кадр
    крупного потока.
    """
    rec = recognition.PlateRecognizer.__new__(recognition.PlateRecognizer)
    rec.available = True
    rec.make_engine = "mm2"
    rec.mm2_threshold = 0.5
    rec.OCR_BUDGET_MS = 400
    rec.CROP_PAD = 0.08
    rec.VEHICLE_MODE_MIN_WIDTH = 1200
    rec._mm2 = reader
    rec._mm2_tried_at = 0.0
    rec._mm2_disabled = False
    rec._model_candidates = lambda work: []
    rec._candidates_inside_vehicles = lambda work: [
        ((100, 100, 200, 60), (50, 50, 700, 500)),
        ((300, 300, 200, 60), (250, 250, 700, 500)),
    ]
    rec._center_outside_osd = lambda c, shape: True
    rec._neural_read_text = lambda crop, fmt: ("A123BC77", 0.9)
    return rec


class SlowReader:
    """Читает дольше всего OCR-бюджета — как загрузка mm2 в кадре."""

    def read(self, crop):
        time.sleep(0.6)
        return vm.VehicleAttrs(make="Lada", model="Granta",
                               make_confidence=0.8)


wide = np.zeros((720, 1280, 3), np.uint8)
probes = detect_stub(SlowReader()).detect(wide)
# Оба номера обязаны прочитаться: атрибутика стоит после цикла OCR.
# Внутри цикла (как было) первого читателя — 0.6 с — хватило бы,
# чтобы бюджет OCR (0.4 с) кончился раньше второго номера.
check("долгая атрибутика не съедает OCR соседей",
      len(probes) == 2 and [p.text for p in probes] == ["A123BC77"] * 2,
      f"{[p.text for p in probes]}")
check("атрибутика после OCR доезжает до номеров",
      all(p.vehicle is not None and p.vehicle.make == "Lada"
          for p in probes), "")


class FastReader:
    def read(self, crop):
        return vm.VehicleAttrs(make="Toyota", model="Corolla",
                               make_confidence=0.9)


# Флаг пути зоны: поиск номеров по машинам остаётся, атрибутика не
# считается — кадр там вырезан по зоне, и машина была бы обрезана
# границей.
rec = detect_stub(FastReader())
probes = rec.detect(wide)
check("по умолчанию атрибутика считается",
      len(probes) == 2 and all(p.vehicle is not None for p in probes),
      "")
probes = rec.detect(wide, vehicle_attrs=False)
check("зонный флаг гасит атрибутику, поиск оставляя",
      len(probes) == 2 and all(p.vehicle is None for p in probes),
      "")

print("\n=== порог движка не валит старт ===")
saved = env_set(PLATE_VEHICLE_MAKE="mm2", PLATE_MM2_THRESHOLD="abc")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("кривой порог — дефолт без краха",
          near(rec.mm2_threshold, 0.5), f"{rec.mm2_threshold}")
    check("движок распознан", rec.make_engine == "mm2", rec.make_engine)
finally:
    env_restore(saved)
saved = env_set(PLATE_VEHICLE_MAKE="mm2", PLATE_MM2_THRESHOLD="0.75")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("валидный порог применяется",
          near(rec.mm2_threshold, 0.75), f"{rec.mm2_threshold}")
finally:
    env_restore(saved)
saved = env_set(PLATE_VEHICLE_MAKE="", PLATE_MM2_THRESHOLD="abc")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("движок не выбран — порог не парсится вовсе",
          near(rec.mm2_threshold, 0.5) and rec.make_engine == "",
          rec.make_engine)
finally:
    env_restore(saved)

print("\n=== атрибуты машины в PlateProbe ===")
probe = recognition.PlateProbe(text="A123BC77", confidence=0.9)
check("атрибуты по умолчанию отсутствуют", probe.vehicle is None, "")
probe2 = recognition.PlateProbe(
    text="X", confidence=0.5,
    vehicle=vm.VehicleAttrs(make="Toyota", model="Corolla",
                            make_confidence=0.7))
check("атрибуты заполняются",
      probe2.vehicle.make == "Toyota" and probe2.vehicle.model == "Corolla")

# --- выбор кадра при уточнении атрибутов по нескольким кадрам ---
#
# Марку модель читает неустойчиво, поэтому при чтении номера смотрят
# несколько кадров и берут лучший. Правило: марка важнее остального.
print("\n=== выбор лучшего кадра для атрибутов ===")


def attrs(make=None, conf=0.0, color=None, year=None):
    return vm.VehicleAttrs(make=make, model="X" if make else None,
                           make_confidence=conf, color=color,
                           year_from=year)


check("кандидата нет — оставляем текущего",
      not vm.better_vehicle(attrs("Honda", 0.6), None))
check("у текущего нет марки, у кандидата есть — берём кандидата",
      vm.better_vehicle(attrs(color="black", year=2008), attrs("Toyota", 0.55)))
check("марка есть у обоих — берём более уверенного",
      vm.better_vehicle(attrs("Honda", 0.51), attrs("Toyota", 0.9)))
check("марка есть у обоих, кандидат слабее — оставляем текущего",
      not vm.better_vehicle(attrs("Toyota", 0.9), attrs("Honda", 0.51)))
check("у кандидата марки нет — не переключаемся",
      not vm.better_vehicle(attrs("Toyota", 0.9), attrs(color="white")))
check("текущего нет вовсе, кандидат дал хоть что-то — берём",
      vm.better_vehicle(None, attrs(color="white", year=2015)))
check("текущего нет, кандидат не дал ничего — оставляем пусто",
      not vm.better_vehicle(None, vm.VehicleAttrs()))

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)}")
    print("  " + ", ".join(failures))
    sys.exit(1)
print("OK")
