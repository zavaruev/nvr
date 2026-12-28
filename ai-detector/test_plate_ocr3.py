"""Тесты движка OCR3: декодирование CTC, шаблоны регионов, закачка
файлов и поведение движка во время незавершённой закачки.

OpenVINO не нужен: сеть подменяется заглушкой, конструктор ридера в
сценариях отключения ломается намеречно; нужны numpy и opencv.
"""
import hashlib
import json
import os
import re
import sys
import time
import threading
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import numpy as np

import plate_ocr3 as p3

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


def near(a, b):
    return abs(float(a) - float(b)) < 1e-9


def probs_for(steps, top=0.9, t_total=32):
    """Вероятности [32,37]. steps — классы по шагам; None — шаг-бланк.

    Прочие классы 0.001: второй вариант шага не проходит отсечку 0.05.
    """
    probs = np.full((t_total, len(p3.CHARS) + 1), 0.001)
    for t in range(t_total):
        probs[t, p3.BLANK] = 0.005
        if t < len(steps) and steps[t] is not None:
            probs[t, steps[t]] = top
    return probs


# --- контракт charset ---
print("\n=== контракт модели ===")
check("charset: цифры, a..z, бланк", len(p3.CHARS) == 36 and p3.CHARS[0] == "0"
      and p3.CHARS[24] == "o" and p3.BLANK == 36)

# --- жадный CTC ---
print("\n=== ctc_decode ===")
steps = [p3.CHARS.index(c) for c in "a123bc7"] + [None, p3.CHARS.index("7")]
# «77» разделены бланком: подряд идущие повторы CTC склеивает.
text, size = p3.ctc_decode(probs_for(steps))
check("текст без бланков", text == "a123bc77", f"got {text!r}")
check("размер = длина жадного текста", size == 8, f"got {size}")

text2, size2 = p3.ctc_decode(probs_for([7, 7]))
check("подряд идущие повторы склеены", text2 == "7" and size2 == 1,
      f"got {text2!r}")

# --- приёмы декодирования ---
print("\n=== приёмы 0→o и спорные пары ===")
opt = p3._options(probs_for([0]), np.argsort(probs_for([0]), -1))[0]
check("«0» даёт и цифру, и «o» пониже",
      opt[0][0] == 0 and opt[1][0] == p3.O_CLASS and near(opt[1][1], 0.89),
      f"{opt}")

opt = p3._options(probs_for([1]), np.argsort(probs_for([1]), -1))[0]
check("одиночная «1» добавляет спорную «i»", opt[1] == (18, 0.05), f"{opt}")

opt = p3._options(probs_for([8]), np.argsort(probs_for([8]), -1))[0]
check("одиночная «8» добавляет спорную «b»", opt[1] == (11, 0.05), f"{opt}")

# --- накопитель кандидатов ---
print("\n=== top_candidates ===")
probs = probs_for([0, 1])
cands = p3.top_candidates(np.argsort(probs, -1), probs, 2)
check("лучший — жадный вариант",
      cands[0][1] == "01" and near(cands[0][0], 0.9), f"{cands[:2]}")
check("«o»-вариант рядом, чуть слабее",
      cands[1][1] == "o1" and near(cands[1][0], 0.895), f"{cands[1]}")

# Символы с обеих сторон бланка собираются в один кандидат.
seq = [p3.CHARS.index("a"), None, None, p3.CHARS.index("z"), None]
probs = probs_for(seq)
cands = p3.top_candidates(np.argsort(probs, -1), probs, 2)
check("бланк в середине не обрывает путь",
      len(cands) == 1 and cands[0][1] == "az", f"{cands}")

print("\n=== границы перебора ===")
# Вырожденные вероятности: победителю на каждом шаге вторым классом
# идёт бланк. Без отсечки тупиковых путей перебор — 2**32 визитов,
# и этот тест просто не завершился бы; счётчик узлов делает границу
# проверяемой по числу, а не по таймеру.
seq_cls = [2, 3, 4, 5, 6, 7, 9]  # без «0» и спорных пар
probs = np.full((32, len(p3.CHARS) + 1), 0.001)
for t in range(32):
    probs[t, seq_cls[t % 7]] = 0.9
    probs[t, p3.BLANK] = 0.1
counter = {}
cands = p3.top_candidates(np.argsort(probs, -1), probs, 32, counter)
check("перебор полиномиален",
      counter["nodes"] < 500, f"{counter['nodes']} узлов")
expect = "".join(p3.CHARS[seq_cls[t % 7]] for t in range(32))
check("единственный кандидат — путь без бланков",
      len(cands) == 1 and cands[0][1] == expect, f"{cands[:2]}")

# --- фильтр шаблонов ---
print("\n=== template_filter ===")
tmpl = [re.compile("^a[0-9]{3}[a-z]{2}[0-9]{2}$")]
check("совпавший кандидат проходит",
      p3.template_filter(tmpl, [(0.9, "a123bc77"), (0.7, "zzz")])
      == [(0.9, "a123bc77")])
check("без совпадений — возврат исходного списка",
      p3.template_filter(tmpl, [(0.9, "zzz")]) == [(0.9, "zzz")])
many = [(0.9 - i * 0.001, f"a123bc7{i}") for i in range(15)]
check("не больше 10 совпадений", len(p3.template_filter(tmpl, many)) == 10)

# --- шаблоны регионов из таблицы ---
print("\n=== compile_regions ===")
with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
    json.dump({
        # «us» — страна с под-регионами.
        "PLATE_PATTERNS": {"us": {"ca": ["[a-z][0-9]{4}"]}},
        # ru/kz лежат в EUROPE: ru вложен ещё раз, kz — плоский список
        # с пробелами в шаблоне.
        "EUROPE": {
            "ru": {"ru": ["[a-z]{2}[0-9]{3}[a-z]{2}[0-9]{2,3}"]},
            "kz": ["[0-9]{3} [a-z]{2} [0-9]{2}"],
        },
    }, f)
    patterns_path = f.name
try:
    pats = [m.pattern for m in p3.compile_regions(patterns_path, ["ru"])]
    check("вложенный EUROPE подключается",
          pats == ["^[a-z]{2}[0-9]{3}[a-z]{2}[0-9]{2,3}$"], f"{pats}")

    pats = [m.pattern for m in p3.compile_regions(patterns_path, ["ru", "kz"])]
    check("ru+kz дают два шаблона", len(pats) == 2, f"{pats}")
    check("пробелы вытянуты из шаблона kz",
          "^[0-9]{3}[a-z]{2}[0-9]{2}$" in pats, f"{pats}")

    check("незнакомый регион — без шаблонов",
          p3.compile_regions(patterns_path, ["xx"]) == [])

    pats = [m.pattern for m in p3.compile_regions(patterns_path, ["us-ca"])]
    check("составной регион us-ca", pats == ["^[a-z][0-9]{4}$"], f"{pats}")
finally:
    os.unlink(patterns_path)

# --- полный read() на фальшивой сети ---
print("\n=== Ocr3Reader.read на фальшивой сети ===")


class FakeNet:
    """Отвечает заготовленными вероятностями [1,32,37]."""

    def __init__(self, probs):
        self.probs = probs
        self.batches = []

    def __call__(self, batch):
        self.batches.append(batch.shape)
        return {0: np.asarray(self.probs)[None]}


def make_reader(probs, templates=(), threshold=0.6):
    # __new__ в обход __init__: без импорта openvino.
    reader = object.__new__(p3.Ocr3Reader)
    reader.net = FakeNet(probs)
    reader.ocr_port = 0
    reader.templates = list(templates)
    reader.threshold = threshold
    return reader


crop = np.zeros((20, 60, 3), np.uint8)
steps = [p3.CHARS.index(c) for c in "a123bc7"] + [None, p3.CHARS.index("7")]

reader = make_reader(probs_for(steps))
text, conf = reader.read(crop)
check("номер читается целиком", text == "a123bc77", f"{text!r}")
check("уверенность — средняя по символам", near(conf, 0.9), f"{conf}")
check("вход приведён к 130×70×3",
      reader.net.batches[0] == (1, 70, 130, 3), f"{reader.net.batches}")

reader = make_reader(probs_for(steps, top=0.5))
text, conf = reader.read(crop)
check("слабое чтение отсекается порогом", text == "" and conf == 0.0,
      f"{text!r} {conf}")

# Порог стоит до шаблонов: слабый кандидат не проходит по совпадению.
ok_tmpl = [re.compile("^a[0-9]{3}[a-z]{2}[0-9]{2}$")]
reader = make_reader(probs_for(steps, top=0.5), templates=ok_tmpl)
text, conf = reader.read(crop)
check("порог срабатывает раньше шаблонов", text == "" and conf == 0.0,
      f"{text!r} {conf}")

reader = make_reader(probs_for(steps), templates=ok_tmpl)
text, conf = reader.read(crop)
check("совпавший с шаблоном кандидат остаётся", text == "a123bc77", f"{text!r}")

bad_tmpl = [re.compile("^x$")]
reader = make_reader(probs_for(steps), templates=bad_tmpl)
text, conf = reader.read(crop)
check("нет совпадений — откат на лучшего кандидата", text == "a123bc77",
      f"{text!r}")

reader = make_reader(probs_for(steps))
text, conf = reader.read(np.zeros((0, 0, 3), np.uint8))
check("пустой кроп — пустое чтение без инференса",
      text == "" and conf == 0.0 and reader.net.batches == [])

print("\n=== выбор кандидата по правилам камеры ===")
# Подряд идущие одинаковые классы не склеиваются: двойные знаки
# («...11») модель может испустить и без бланка между ними —
# склейка лишила бы такие чтения кандидатов.
steps11 = [p3.CHARS.index(c) for c in "a11"]
reader = make_reader(probs_for(steps11))
text, conf = reader.read(crop)
check("двойной знак по соседним шагам сохраняется",
      text == "a11", f"{text!r}")

# Правила камеры перебирают кандидаты по убыванию score: берётся
# первый годный, а не лучший по движку; годных нет — пустое чтение.
steps_o = [p3.CHARS.index("a"), p3.CHARS.index("0")]
reader = make_reader(probs_for(steps_o))
text, conf = reader.read(crop)
check("без правил — лучший кандидат", text == "a0", f"{text!r}")
text, conf = reader.read(crop, accept=lambda t: t == "ao")
check("первый кандидат, годный по правилам", text == "ao", f"{text!r}")
text, conf = reader.read(crop, accept=lambda t: False)
check("ни один кандидат не годен — пустое чтение",
      text == "" and conf == 0.0, f"{text!r} {conf}")
# Порог срабатывает до правил: слабое чтение не пробивается
# фильтром кандидатов пониже.
reader = make_reader(probs_for(steps_o, top=0.5), threshold=0.6)
text, conf = reader.read(crop, accept=lambda t: True)
check("слабый лучший кандидат валит чтение до правил камеры",
      text == "" and conf == 0.0, f"{text!r} {conf}")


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
    "patterns_data.json": b"JSON",
}
src_dir = tempfile.mkdtemp()
for name, data in payloads.items():
    with open(os.path.join(src_dir, name), "wb") as f:
        f.write(data)

# Локальные имена переименованы, удалённые — канонические: связь
# задаётся явно, а не именем локального файла. bin кладётся рядом
# с xml под переименованным именем.
dst_dir = tempfile.mkdtemp()
saved = env_set(PLATE_OCR3_MODEL_URL="file://" + src_dir,
                PLATE_OCR3_MODEL=os.path.join(dst_dir, "модель.xml"),
                PLATE_OCR3_PATTERNS=os.path.join(dst_dir, "шаблоны.json"))
try:
    check("недостающий набор качается", p3.download_missing())
    with open(os.path.join(dst_dir, "модель.xml"), "rb") as f:
        check("xml под переименованным именем", f.read() == b"XML")
    with open(os.path.join(dst_dir, "модель.bin"), "rb") as f:
        check("bin вычисляется от переименованного xml", f.read() == b"BIN")
    with open(os.path.join(dst_dir, "шаблоны.json"), "rb") as f:
        check("таблица шаблонов на месте", f.read() == b"JSON")
    check("временных файлов не осталось",
          not [f for f in os.listdir(dst_dir) if f.endswith(".part")])
    check("повторный заход ничего не качает", p3.download_missing())
finally:
    env_restore(saved)

# Свёрка sha256: имя файла в источнике = хешу.
digests = {name: hashlib.sha256(data).hexdigest()
           for name, data in payloads.items()}
digest_line = " ".join(f"{name}={value}"
                       for name, value in digests.items())
dst_dir = tempfile.mkdtemp()
saved = env_set(PLATE_OCR3_MODEL_URL="file://" + src_dir,
                PLATE_OCR3_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_OCR3_PATTERNS=os.path.join(
                    dst_dir, "patterns_data.json"),
                PLATE_OCR3_SHA256=digest_line)
try:
    check("верные хеши проходят", p3.download_missing())
finally:
    env_restore(saved)

# Испорченный хеш: xml не публикуется. Шаблоны и bin к этому моменту
# уже скачаны — бракуется только файл с несовпавшим хешем.
dst_dir = tempfile.mkdtemp()
good = digests["saved_model.xml"]
bad = ("f" if good[0] != "f" else "0") + good[1:]
saved = env_set(PLATE_OCR3_MODEL_URL="file://" + src_dir,
                PLATE_OCR3_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_OCR3_PATTERNS=os.path.join(
                    dst_dir, "patterns_data.json"),
                PLATE_OCR3_SHA256=digest_line.replace(good, bad, 1))
try:
    check("несовпавший хеш бракует закачку", not p3.download_missing())
    left = os.listdir(dst_dir)
    check("файл с испорченным хешем не опубликован",
          "saved_model.xml" not in left, f"{left}")
    check("временного файла не осталось",
          not [f for f in left if f.endswith(".part")])
finally:
    env_restore(saved)


class Torn:
    """Читается кусок, и связь рвётся: регрессия атомарной закачки."""

    def __init__(self, piece):
        self.piece = piece
        self.done = False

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
saved = env_set(PLATE_OCR3_MODEL_URL="file://" + src_dir,
                PLATE_OCR3_MODEL=os.path.join(dst_dir, "saved_model.xml"),
                PLATE_OCR3_PATTERNS=os.path.join(
                    dst_dir, "patterns_data.json"))
try:
    real_urlopen = p3.urllib.request.urlopen
    p3.urllib.request.urlopen = lambda url, timeout=None: Torn(b"chunk")
    try:
        check("оборванная закачка не удалась", not p3.download_missing())
    finally:
        p3.urllib.request.urlopen = real_urlopen
    check("оборванная закачка не оставила ни файла, ни мусора",
          os.listdir(dst_dir) == [], f"{os.listdir(dst_dir)}")
    check("следующий заход докачивает заново", p3.download_missing())
    with open(os.path.join(dst_dir, "saved_model.xml"), "rb") as f:
        check("файл после докачки цел", f.read() == b"XML")
finally:
    env_restore(saved)

print("\n=== признаки полного набора ===")
check_dir = tempfile.mkdtemp()
xml = os.path.join(check_dir, "m.xml")
pat = os.path.join(check_dir, "p.json")
check("без файлов набора нет", not p3.files_complete(xml, pat))
open(xml, "w").close()
check("один xml — не набор", not p3.files_complete(xml, pat))
open(xml[:-4] + ".bin", "w").close()
check("xml с bin, без шаблонов — не набор", not p3.files_complete(xml, pat))
open(pat, "w").close()
check("полный набор распознаётся", p3.files_complete(xml, pat))

print("\n=== поведение движка во время закачки ===")
# Конструктор ридера всегда падает: сценарии отличаются только
# комплектностью файлов и наличием URL. OpenVINO не нужен —
# проверяется логика отключения, а не сам инференс.
import recognition  # noqa: E402

crop_any = np.zeros((10, 30, 3), np.uint8)
work = tempfile.mkdtemp()
orig_init = p3.Ocr3Reader.__init__


def broken_init(*args, **kwargs):
    raise RuntimeError("инициализация провалилась")


def recognizer_stub():
    """PlateRecognizer без тяжёлых побочных эффектов конструктора.

    Пути — атрибуты инстанса: классовые уже разрешены при импорте
    модуля, и на env, меняющийся в тесте, не реагируют.
    """
    rec = recognition.PlateRecognizer.__new__(recognition.PlateRecognizer)
    rec.ocr_engine = "ocr3"
    rec.ocr3_regions = ["ru", "kz"]
    rec.ocr3_threshold = 0.6
    rec.OCR3_MODEL_PATH = os.path.join(work, "saved_model.xml")
    rec.OCR3_PATTERNS_PATH = os.path.join(work, "patterns.json")
    rec.ov_device = "cpu"
    rec._ocr3 = None
    rec._ocr3_tried_at = 0.0
    rec._ocr3_disabled = False
    return rec


# Загрузка дольше паузы между попытками: второй поток не начинает свою.
starts = []


def slow_init(self, *args, **kwargs):
    starts.append(1)
    time.sleep(0.5)
    raise RuntimeError("не загрузилась")


saved = env_set(PLATE_OCR3_MODEL_URL="http://example.invalid/release")
ready = p3.Ocr3Reader.__init__
p3.Ocr3Reader.__init__ = slow_init
try:
    rec = recognizer_stub()
    first = threading.Thread(target=rec._ocr3_read_text, args=(crop_any, None))
    first.start()
    time.sleep(0.2)
    rec._ocr3_tried_at = 0.0  # пауза истекла, пока модель грузится
    asked = time.monotonic()
    result = rec._ocr3_read_text(crop_any, None)
    check("пока модель грузится, вторая загрузка не начинается",
          len(starts) == 1 and result is None
          and time.monotonic() - asked < 0.2, len(starts))
    first.join()
    check("пауза до повтора — от конца попытки",
          time.monotonic() - rec._ocr3_tried_at < 0.3)
finally:
    p3.Ocr3Reader.__init__ = ready
    env_restore(saved)

saved = env_set(PLATE_OCR3_MODEL_URL="http://example.invalid/release")
p3.Ocr3Reader.__init__ = broken_init
try:
    rec = recognizer_stub()
    # xml уже на диске, bin и шаблоны ещё качаются: раньше это
    # выключало движок до перезапуска, теперь ждём докачку.
    open(rec.OCR3_MODEL_PATH, "w").close()
    result = rec._ocr3_read_text(crop_any, None)
    check("незавершённая закачка не отключает движок",
          result is None and not rec._ocr3_disabled)

    rec = recognizer_stub()
    open(os.path.splitext(rec.OCR3_MODEL_PATH)[0] + ".bin", "w").close()
    open(rec.OCR3_PATTERNS_PATH, "w").close()
    result = rec._ocr3_read_text(crop_any, None)
    check("полный набор, который не грузится — отключение",
          result is None and rec._ocr3_disabled)

    rec = recognizer_stub()
    for path in (rec.OCR3_MODEL_PATH,
                 os.path.splitext(rec.OCR3_MODEL_PATH)[0] + ".bin",
                 rec.OCR3_PATTERNS_PATH):
        if os.path.exists(path):
            os.unlink(path)
    os.environ.pop("PLATE_OCR3_MODEL_URL", None)
    result = rec._ocr3_read_text(crop_any, None)
    check("файлов нет и качать неоткуда — отключение",
          result is None and rec._ocr3_disabled)
    os.environ["PLATE_OCR3_MODEL_URL"] = "http://example.invalid/release"

    rec = recognizer_stub()
    result = rec._ocr3_read_text(crop_any, None)
    check("файлов нет, но закачка объявлена — ждём",
          result is None and not rec._ocr3_disabled)
finally:
    p3.Ocr3Reader.__init__ = orig_init
    env_restore(saved)

print("\n=== читается кандидат, годный правилам камеры ===")


class StubReader:
    """Кандидаты в фиксированном порядке, фильтруется через accept."""

    def __init__(self, cands):
        self.cands = list(cands)

    def read(self, crop, accept=None):
        for score, text in self.cands:
            if accept is None or accept(text):
                return text, score
        return "", 0.0


import plate_format  # noqa: E402

fmt_ru = plate_format.PlateFormat(
    min_length=8, max_length=12,
    pattern=plate_format.PLATE_PATTERNS["ru"]["pattern"])
rec = recognizer_stub()
rec._ocr3 = StubReader([(0.9, "a123bc7"), (0.7, "a123bc77")])
text, conf = rec._ocr3_read_text(crop_any, fmt_ru)
check("годный кандидат вместо лучшего по движку",
      text == "A123BC77" and near(conf, 0.7), f"{text!r} {conf}")

rec = recognizer_stub()
rec._ocr3 = StubReader([(0.9, "a123bc7"), (0.7, "b234cd7")])
text, conf = rec._ocr3_read_text(crop_any, fmt_ru)
check("без годных — пустое чтение, кроп уйдёт на запасной путь",
      text == "" and conf == 0.0, f"{text!r} {conf}")

rec = recognizer_stub()
rec._ocr3 = StubReader([(0.9, "a123bc77")])
text, conf = rec._ocr3_read_text(crop_any, None)
check("правил нет — лучший кандидат как есть",
      text == "A123BC77" and near(conf, 0.9), f"{text!r} {conf}")

print("\n=== порог движка не валит старт ===")
saved = env_set(PLATE_OCR_ENGINE="ocr3", PLATE_OCR3_THRESHOLD="abc")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("кривой порог — дефолт без краха",
          near(rec.ocr3_threshold, 0.6), f"{rec.ocr3_threshold}")
finally:
    env_restore(saved)
saved = env_set(PLATE_OCR_ENGINE="ocr3", PLATE_OCR3_THRESHOLD="0.75")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("валидный порог применяется",
          near(rec.ocr3_threshold, 0.75), f"{rec.ocr3_threshold}")
finally:
    env_restore(saved)
saved = env_set(PLATE_OCR_ENGINE="", PLATE_OCR3_THRESHOLD="abc")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("пустая переменная — дефолт ocr3, кривой порог не валит старт",
          rec.ocr_engine == "ocr3" and near(rec.ocr3_threshold, 0.6),
          rec.ocr_engine)
finally:
    env_restore(saved)

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)}")
    print("  " + ", ".join(failures))
    sys.exit(1)
print("все проверки пройдены")
