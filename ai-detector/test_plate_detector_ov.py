"""Тесты IR-детектора номеров: декодирование решётки, отбор рамок,
округление координат, авто-закачка пары файлов модели и связка
детектора с распознавателем (recognition.py).

OpenVINO не нужен: сеть подменяется заглушкой (приём из
test_plate_ocr3.py), нужны только numpy и opencv.
"""
import glob
import hashlib
import logging
import os
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import numpy as np

import plate_detector_ov as pov
import recognition

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


def near(a, b, eps=1e-6):
    return abs(float(a) - float(b)) <= eps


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


def cell_at(stride, x, y):
    """Индекс клетки решётки по шагу и координатам клетки."""
    base = {8: 0, 16: 4096, 32: 4096 + 1024}[stride]
    side = pov.INPUT_SIZE // stride
    return base + y * side + x


def set_cell(scores, boxes, i, box, label, value):
    """Клетка i: рамка (центр, размер) и оценка метки."""
    boxes[0, 0, i], boxes[0, 1, i] = box[0], box[1]
    boxes[0, 2, i], boxes[0, 3, i] = box[2], box[3]
    scores[0, label, i] = value


print("=== контракт модели ===")
check("решётки трёх масштабов: 4096+1024+256 = 5376 клеток",
      sum((pov.INPUT_SIZE // s) ** 2 for s in pov.STRIDES) == 5376)
check("метка 0 — номер, метка 5 — sedan",
      pov.LABELS[pov.PLATE_LABEL] == "plate" and pov.LABELS[5] == "sedan")

print("\n=== декодирование решётки ===")
raw = np.zeros((1, 5376, pov.OUTPUT_COLUMNS), np.float32)
c = cell_at(8, 1, 2)
raw[0, c, 0] = 10.0
raw[0, c, 1] = 20.0
raw[0, c, 2] = float(np.log(8))
raw[0, c, 3] = float(np.log(2))
raw[0, c, 4] = 0.5
raw[0, c, 5] = 0.4
raw[0, c, 10] = 0.9
scores, boxes = pov.decode(raw)
check("центр = (регистр + клетка) × шаг, размер = exp × шаг",
      near(boxes[0, 0, c], 88.0) and near(boxes[0, 1, c], 176.0)
      and near(boxes[0, 2, c], 64.0) and near(boxes[0, 3, c], 16.0),
      f"{boxes[0, :, c].tolist()}")
check("оценка = объектность × класс",
      near(scores[0, 0, c], 0.2) and near(scores[0, 5, c], 0.45),
      f"{scores[0, 0, c]:.4f} {scores[0, 5, c]:.4f}")

c16 = cell_at(16, 0, 2)
c32 = cell_at(32, 15, 15)
check("границы решёток: шаг 16 идёт после шага 8, шаг 32 — последним",
      near(boxes[0, 0, c16], 0.0) and near(boxes[0, 1, c16], 32.0)
      and near(boxes[0, 0, c32], 480.0) and near(boxes[0, 1, c32], 480.0),
      f"{boxes[0, :, c16].tolist()} {boxes[0, :, c32].tolist()}")

clamp = np.zeros((1, 5376, pov.OUTPUT_COLUMNS), np.float32)
cbig = cell_at(8, 5, 5)
clamp[0, cbig, 0] = 800.0
clamp[0, cbig, 2] = 800.0
clow = cell_at(8, 6, 6)
clamp[0, clow, 0] = -100000.0
with np.errstate(over="ignore"):
    _, bclamp = pov.decode(clamp)
check("экспонента без предела: размер обрезан входом, центр прижат к кадру",
      bclamp[0, 0, cbig] == 512.0 and bclamp[0, 2, cbig] == 512.0
      and bclamp[0, 0, clow] == 0.0,
      f"{bclamp[0, :, cbig].tolist()} {bclamp[0, 0, clow]}")

print("\n=== отбор рамок ===")
N = 8
sc = np.zeros((1, 9, N), np.float32)
bx = np.zeros((1, 4, N), np.float32)
set_cell(sc, bx, 0, (100, 100, 100, 100), 0, 0.50)   # эталон
set_cell(sc, bx, 1, (100, 110, 100, 100), 0, 0.45)   # своя метка, IoU .82
set_cell(sc, bx, 2, (100, 110, 100, 100), 1, 0.40)   # чужая метка, IoU .82
set_cell(sc, bx, 3, (100, 110, 100, 100), 1, 0.30)   # своя с 2-й, IoU 1.0
set_cell(sc, bx, 4, (400, 400, 50, 50), 0, 0.02)      # далеко от остальных
set_cell(sc, bx, 5, (300, 100, 60, 60), 0, 0.005)     # ниже врат
set_cell(sc, bx, 6, (150, 100, 100, 100), 0, 0.10)   # IoU с 0-й 1/3 < 0.5
set_cell(sc, bx, 7, (100, 110, 100, 100), 2, 0.35)   # чужая метка, IoU 1.0
kept = pov.nms(sc, bx)
check("отбор: врата, своя/чужая метка, порядок по убыванию оценки",
      kept.tolist() == [[0, 0, 0], [0, 1, 2], [0, 0, 6], [0, 0, 4]],
      f"{kept.tolist()}")
# Пояснение к ожиданию: клетка 5 отрезана вратами 0.01, клетки 1 и 3
# погашены своей меткой (IoU > 0.5), клетка 7 — чужой при IoU > 0.9,
# клетка 6 выжила: 1/3 ниже порога своей метки.

gate_sc = np.zeros((1, 9, 2), np.float32)
gate_bx = np.zeros((1, 4, 2), np.float32)
set_cell(gate_sc, gate_bx, 0, (0, 0, 10, 10), 0, 0.010)
set_cell(gate_sc, gate_bx, 1, (400, 400, 10, 10), 0, 0.009)
check("клетка ровно на вратах участвует, ниже — отбрасывается",
      pov.nms(gate_sc, gate_bx).tolist() == [[0, 0, 0]])

tie_sc = np.zeros((1, 9, 1), np.float32)
tie_bx = np.zeros((1, 4, 1), np.float32)
set_cell(tie_sc, tie_bx, 0, (256, 256, 50, 50), 0, 0.6)
tie_sc[0, 3, 0] = 0.6
check("равные оценки в клетке — побеждает меньшая метка",
      pov.nms(tie_sc, tie_bx).tolist() == [[0, 0, 0]])

nan_sc = np.zeros((1, 9, 2), np.float32)
nan_bx = np.zeros((1, 4, 2), np.float32)
set_cell(nan_sc, nan_bx, 0, (100, 100, 40, 40), 0, 0.5)
nan_sc[0, 0, 1] = np.nan
nan_sc[0, 5, 1] = 0.9
check("NaN в клетке гасит её целиком, соседние живут",
      pov.nms(nan_sc, nan_bx).tolist() == [[0, 0, 0]])

two_sc = np.zeros((2, 9, 1), np.float32)
two_bx = np.zeros((2, 4, 1), np.float32)
for b in range(2):
    two_sc[b, 0, 0] = 0.5
    two_bx[b, :, 0] = (100, 100, 50, 50)
check("партии независимы: строка результата знает свою партию",
      pov.nms(two_sc, two_bx).tolist() == [[0, 0, 0], [1, 0, 0]])

print("\n=== координаты кадра ===")
check("половина — к чётному (50.5→50, 51.5→52, 52.5→52)",
      pov._round_clip(50.5, 0, 100) == 50 and pov._round_clip(51.5, 0, 100) == 52
      and pov._round_clip(52.5, 0, 100) == 52)
check("прижим к границам",
      pov._round_clip(-5, 0, 10) == 0 and pov._round_clip(15, 0, 10) == 10)

ones = np.zeros((1, 9, 1), np.float32)
oneb = np.zeros((1, 4, 1), np.float32)
oneb[0, :, 0] = (88, 176, 64, 16)
ones[0, 0, 0] = 0.77
out = pov.frame_detections(np.array([[0, 0, 0]], dtype=np.int32), ones, oneb,
                           512, 512)
check("рамка без масштабирования: округление и перенос оценки/метки",
      len(out) == 1 and out[0][0] == (56, 168, 64, 16)
      and near(out[0][1], 0.77) and out[0][2] == 0,
      f"{out}")

tiny_b = np.zeros((1, 4, 1), np.float32)
tiny_b[0, :, 0] = (100.25, 50, 0.5, 20)
out = pov.frame_detections(np.array([[0, 0, 0]], dtype=np.int32), ones, tiny_b,
                          512, 512)
check("вырожденная рамка отбрасывается после округления",
      out == [])
# 100 − 0.25 → 100, 100 + 0.25 → 100 (половина к чётному): ширина нулевая.

print("\n=== OvDetector на фальшивой сети ===")


class FakeNet:
    """Сеть-заглушка: помнит, чем её кормили, и отвечает заготовкой."""

    def __init__(self, raw):
        self.raw = np.asarray(raw, dtype=np.float32)
        self.batches = []

    def __call__(self, batch):
        self.batches.append(batch)
        return {"raw": self.raw}


raw_ov = np.zeros((1, 5376, pov.OUTPUT_COLUMNS), np.float32)
c_plate = cell_at(8, 1, 2)
raw_ov[0, c_plate, 0] = 10.0
raw_ov[0, c_plate, 1] = 20.0
raw_ov[0, c_plate, 2] = float(np.log(8))
raw_ov[0, c_plate, 3] = float(np.log(2))
raw_ov[0, c_plate, 4] = 0.5
raw_ov[0, c_plate, 5] = 0.4
c_sedan = cell_at(8, 56, 46)
raw_ov[0, c_sedan, 0] = -24.0
raw_ov[0, c_sedan, 1] = -39.75
raw_ov[0, c_sedan, 2] = float(np.log(25))
raw_ov[0, c_sedan, 3] = float(np.log(15))
raw_ov[0, c_sedan, 4] = 0.6
raw_ov[0, c_sedan, 10] = 0.8

det = object.__new__(pov.OvDetector)
det.net = FakeNet(raw_ov)
det.out = "raw"
det.lock = threading.Lock()
img = np.zeros((480, 640, 3), np.uint8)
out = det.detect(img)
check("вход сети: сжатый до 512×512 float32 BGR",
      len(det.net.batches) == 1 and det.net.batches[0].shape == (1, 3, 512, 512)
      and det.net.batches[0].dtype == np.float32)
# Ожидания: рамки модели (88,176,64,16) и (256,50,200,120) на кадре
# 640×480 (kx=1.25, ky=0.9375); край машины уходит вверх кадра и
# прижимается к нулю.
check("рамки пересчитаны в кадр 640×480, порядок по убыванию оценки",
      out[0][0] == (195, 0, 250, 103) and out[0][2] == 5
      and near(out[0][1], 0.48)
      and out[1][0] == (70, 158, 80, 14) and out[1][2] == 0
      and near(out[1][1], 0.2),
      f"{out}")
det_bgs = len(det.net.batches)
check("пустой кадр — пустой результат, без инференса",
      det.detect(None) == [] and det.detect(np.zeros((0, 0, 3), np.uint8)) == []
      and len(det.net.batches) == det_bgs)

bad = object.__new__(pov.OvDetector)
bad.net = FakeNet(np.zeros((1, 5376, 13), np.float32))
bad.out = "raw"
bad.lock = threading.Lock()
try:
    bad.detect(img)
    check("кривая размерность выхода — ошибка, а не мусор", False)
except RuntimeError:
    check("кривая размерность выхода — ошибка, а не мусор", True)

short = object.__new__(pov.OvDetector)
short.net = FakeNet(np.zeros((1, 100, pov.OUTPUT_COLUMNS), np.float32))
short.out = "raw"
short.lock = threading.Lock()
try:
    short.detect(img)
    check("чужое число клеток — ошибка, а не мусорные рамки", False)
except RuntimeError:
    check("чужое число клеток — ошибка, а не мусорные рамки", True)

print("\n=== план и закачка файлов модели ===")
work = tempfile.mkdtemp()
src_dir = os.path.join(work, "src")
os.mkdir(src_dir)
payloads = {"yolox_multi.bin": b"BIN", "yolox_multi.xml": b"XML"}
for name, data in payloads.items():
    with open(os.path.join(src_dir, name), "wb") as f:
        f.write(data)
sha = {name: hashlib.sha256(data).hexdigest()
       for name, data in payloads.items()}
dst_dir = os.path.join(work, "dst")
os.mkdir(dst_dir)
dst_xml = os.path.join(dst_dir, "детектор.xml")
dst_bin = os.path.join(dst_dir, "детектор.bin")
good_sha = (f"junk yolox_multi.xml={sha['yolox_multi.xml']} "
            f"yolox_multi.bin={sha['yolox_multi.bin']}")

saved = env_set(PLATE_DETECTOR_MODEL=dst_xml,
                PLATE_MODEL_URL=None,
                PLATE_MODEL_SHA256=None)
try:
    plan = pov.model_plan()
    check("bin качается первым, xml — последним (частичный набор не готов)",
          plan[0][0] == "yolox_multi.bin" and plan[1][0] == "yolox_multi.xml",
          f"{plan}")
    check("локальное имя не зависит от источника",
          plan[1][1] == dst_xml and plan[0][1] == dst_bin)
    check("источника нет, файлов нет — не закачивать (их принесут руками)",
          not pov.download_missing())

    os.environ["PLATE_MODEL_SHA256"] = good_sha
    check("карта хешей: «имя=хеш» через пробел, мусор пропускается",
          pov._digest_map() ==
          ({"yolox_multi.xml": sha["yolox_multi.xml"],
            "yolox_multi.bin": sha["yolox_multi.bin"]}, ""),
          f"{pov._digest_map()}")
    check("набор не полон, пока нет пары файлов",
          not pov.files_complete(dst_xml))
    os.environ["PLATE_MODEL_URL"] = "file://" + src_dir
    check("закачка пары файлов с совпавшими хешами",
          pov.download_missing()
          and open(dst_bin, "rb").read() == b"BIN"
          and open(dst_xml, "rb").read() == b"XML")
    check("полный набор — повторная закачка не нужна",
          pov.download_missing() and pov.files_complete(dst_xml))

    # Лежащий файл сверяется с картой, а не «есть — значит готов»:
    # релиз может заменить пару под прежними именами, и несверенное
    # старьё жило бы вечно.
    with open(dst_bin, "wb") as f:
        f.write(b"OLD")
    check("файл на месте, но хеш не тот — перекачивается",
          pov.download_missing() and open(dst_bin, "rb").read() == b"BIN")
    with open(dst_xml, "wb") as f:
        f.write(b"OLD")
    os.environ["PLATE_MODEL_URL"] = ""
    check("несходство без источника — закачки нет, предупреждение оператору",
          not pov.download_missing() and open(dst_xml, "rb").read() == b"OLD")
    os.environ["PLATE_MODEL_URL"] = "file://" + src_dir
    check("источник вернулся — не сошедший с хешем файл выправлен закачкой",
          pov.download_missing() and open(dst_xml, "rb").read() == b"XML")

    check("xml без парного bin — набор неполный",
          not pov.files_complete(dst_xml + ".solo"))

    os.unlink(dst_bin)
    os.unlink(dst_xml)
    os.environ["PLATE_MODEL_SHA256"] = (
        f"yolox_multi.xml={sha['yolox_multi.xml']} "
        f"yolox_multi.bin={'0' * 64}")
    check("битый хеш bin: файл не опубликован, обрывков .part нет",
          not pov.download_missing()
          and not os.path.exists(dst_bin) and not os.path.exists(dst_xml)
          and not glob.glob(os.path.join(dst_dir, "*.part")))

    os.environ["PLATE_MODEL_SHA256"] = good_sha
    check("правильная карта поднимает закачку после сбоя",
          pov.download_missing()
          and open(dst_bin, "rb").read() == b"BIN"
          and open(dst_xml, "rb").read() == b"XML")

    os.unlink(dst_bin)
    os.unlink(dst_xml)
    os.environ["PLATE_MODEL_SHA256"] = (
        f"yolox_multi.bin={sha['yolox_multi.bin']} "
        f"yolox_multi.xml={'0' * 64}")
    ok = pov.download_missing()
    check("битый хеш xml: bin опубликован (хеш сошёлся), xml — нет",
          not ok and os.path.exists(dst_bin) and open(dst_bin, "rb").read() == b"BIN"
          and not os.path.exists(dst_xml)
          and not glob.glob(os.path.join(dst_dir, "*.part")))

    # Неполная карта — ошибка настройки, а не «качаем что сверяется»:
    # половина пары без сверки открывала бы дорогу любому файлу.
    os.environ["PLATE_MODEL_SHA256"] = f"yolox_multi.bin={sha['yolox_multi.bin']}"
    check("карта без xml-хеша — закачка запрещена целиком",
          not pov.download_missing() and not os.path.exists(dst_xml))
    os.environ["PLATE_MODEL_SHA256"] = (
        f"yolox_multi.bin={sha['yolox_multi.bin']} yolox_multi.xml=beef")
    check("хеш не из 64 знаков — закачка запрещена до полной карты",
          not pov.download_missing() and not os.path.exists(dst_xml))
    os.environ["PLATE_MODEL_SHA256"] = good_sha
    check("полная карта снова разрешает закачку",
          pov.download_missing() and open(dst_xml, "rb").read() == b"XML")
finally:
    env_restore(saved)

saved = env_set(PLATE_DETECTOR_MODEL="/app/models/yolov8n.pt")
try:
    check("модель .pt закачкой IR не интересуется",
          not pov.download_missing())
finally:
    env_restore(saved)

# Заглавное .XML — та же IR-модель (путь пишет оператор), bin
# строится от базового имени, а пустой dirname не должен ронять
# makedirs в _fetch.
bare_dir = tempfile.mkdtemp()
old_cwd = os.getcwd()
os.chdir(bare_dir)
saved = env_set(PLATE_DETECTOR_MODEL="детектор.XML",
                PLATE_MODEL_URL="file://" + src_dir,
                PLATE_MODEL_SHA256=good_sha)
try:
    check("заглавное .XML и имя без каталога — закачка работает",
          pov.model_plan() == [("yolox_multi.bin", "детектор.bin"),
                               ("yolox_multi.xml", "детектор.XML")]
          and pov.download_missing()
          and open("детектор.bin", "rb").read() == b"BIN"
          and open("детектор.XML", "rb").read() == b"XML"
          and pov.files_complete("детектор.XML"))
finally:
    env_restore(saved)
    os.chdir(old_cwd)


class _ShortHandler(BaseHTTPRequestHandler):
    """Сервер-обманщик: Content-Length больше тела ответа."""

    def do_GET(self):
        body = b"truncated on purpose"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body) + 99))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


short_srv = HTTPServer(("127.0.0.1", 0), _ShortHandler)
threading.Thread(target=short_srv.serve_forever, daemon=True).start()
try:
    trunc_dir = tempfile.mkdtemp()
    trunc_xml = os.path.join(trunc_dir, "t.xml")
    saved = env_set(PLATE_DETECTOR_MODEL=trunc_xml,
                    PLATE_MODEL_URL=(f"http://127.0.0.1:"
                                     f"{short_srv.server_address[1]}"),
                    PLATE_MODEL_SHA256=None,
                    no_proxy="127.0.0.1", NO_PROXY="127.0.0.1")
    try:
        # Карта пуста — сверять нечем, обрыв обязан поймать сам _fetch:
        # «готовый» наполовину bin так же опасен, как отсутствующий.
        check("обрыв по Content-Length: файл не опубликован, обрывков нет",
              not pov.download_missing()
              and not os.path.exists(trunc_xml)
              and not glob.glob(os.path.join(trunc_dir, "*.part")))
    finally:
        env_restore(saved)
finally:
    short_srv.shutdown()

print("\n=== движок OCR по умолчанию ===")
saved = env_set(PLATE_OCR_ENGINE=None)
try:
    check("пустой PLATE_OCR_ENGINE — движок ocr3",
          recognition.plate_ocr_engine() == "ocr3",
          recognition.plate_ocr_engine())
finally:
    env_restore(saved)
saved = env_set(PLATE_OCR_ENGINE="fast-plate-ocr")
try:
    check("явный fast-plate-ocr — стек на cct",
          recognition.plate_ocr_engine() == "fast-plate-ocr")
finally:
    env_restore(saved)

print("\n=== пороги IR-модели в конструкторе ===")
xml_path = os.path.join(work, "yolox_multi.xml")  # файла нет и не будет
saved = env_set(PLATE_DETECTOR_MODEL=xml_path,
                PLATE_MODEL_CONF=None, PLATE_VEHICLE_CONF=None,
                PLATE_CROP_PAD=None)
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("xml-модель: порог 0.2 по номерам и машинам, дефолт ocr3, кроп 8%",
          rec.uses_ir_model and near(rec.MODEL_CONF, 0.2)
          and near(rec.VEHICLE_CONF, 0.2)
          and rec.ocr_engine == "ocr3" and near(rec.CROP_PAD, 0.08),
          f"{rec.MODEL_CONF} {rec.VEHICLE_CONF} {rec.CROP_PAD}")
finally:
    env_restore(saved)
saved = env_set(PLATE_DETECTOR_MODEL=xml_path,
                PLATE_MODEL_CONF="0.4", PLATE_VEHICLE_CONF="0.3",
                PLATE_CROP_PAD="0.05")
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("явные пороги сильнее движковых дефолтов",
          near(rec.MODEL_CONF, 0.4) and near(rec.VEHICLE_CONF, 0.3)
          and near(rec.CROP_PAD, 0.05))
finally:
    env_restore(saved)
saved = env_set(PLATE_DETECTOR_MODEL=None,
                PLATE_MODEL_CONF=None, PLATE_VEHICLE_CONF=None,
                PLATE_CROP_PAD=None)
try:
    rec = recognition.PlateRecognizer(region="ru")
    check("pt-модель: прежний порог 0.35, IR не включён",
          not rec.uses_ir_model and near(rec.MODEL_CONF, 0.35))
finally:
    env_restore(saved)

print("\n=== распознаватель: IR-ветка detect() ===")


class FakeOv:
    """Подменяет OvDetector: помнит вызовы, отвечает заготовкой."""

    def __init__(self, dets):
        self.dets = list(dets)
        self.calls = []

    def detect(self, img):
        self.calls.append(img.shape)
        return self.dets


class BoomOv:
    def detect(self, img):
        raise RuntimeError("сбой инференса")


plate1 = ((600, 300, 60, 20), 0.30, 0)
plate2 = ((100, 300, 60, 20), 0.30, 0)
plate_cheap = ((900, 300, 60, 20), 0.19, 0)
sedan = ((540, 240, 200, 150), 0.25, 5)

saved = env_set(PLATE_DETECTOR_MODEL=xml_path,
                PLATE_OCR_ENGINE=None,
                PLATE_MODEL_CONF=None, PLATE_VEHICLE_CONF=None,
                PLATE_CROP_PAD=None)
try:
    wide = np.zeros((720, 1280, 3), np.uint8)
    # Номер в рамке sedan-детекции — получает тип кузова; номер вне
    # машин — нет; слабый номер (0.19 < 0.2) отфильтрован порогом.
    rec = recognition.PlateRecognizer(region="ru")
    rec._ov = FakeOv([plate1, sedan, plate_cheap, plate2])
    rec._neural_read_text = lambda crop, fmt: ("А123БВ45", 0.9)
    rec._read_text = lambda crop, fmt: ("", 0.0)
    probes = rec.detect(wide)
    check("широкий кадр: номер в машине получает тип кузова sedan",
          len(probes) == 2 and probes[0].text == "А123БВ45"
          and probes[0].vehicle_kind == "sedan"
          and probes[0].vehicle is None,
          f"{[p.vehicle_kind for p in probes]}")
    check("номер вне машины — без типа",
          probes[1].vehicle_kind is None
          and probes[1].bbox == {"x": 100.0, "y": 300.0, "w": 60.0, "h": 20.0})
    check("тип кузова несёт уверенность рамки машины",
          near(probes[0].vehicle_kind_confidence, 0.25)
          and probes[1].vehicle_kind_confidence is None,
          f"{[p.vehicle_kind_confidence for p in probes]}")
    check("инференс один на кадр",
          len(rec._ov.calls) == 1, f"{rec._ov.calls}")

    rec._ov = FakeOv([plate1])
    probes = rec.detect(np.zeros((600, 1100, 3), np.uint8))
    check("узкий кадр (<1200 px): тип не искали, номер найден",
          len(probes) == 1 and probes[0].vehicle_kind is None)

    # Полосы OSD: дата камеры похожа на номер и по форме, и по смыслу.
    bottom = ((600, 640, 60, 20), 0.30, 0)   # центр 650 > границы 590.4
    top = ((100, 10, 60, 20), 0.30, 0)      # центр 20 < границы 72
    rec._ov = FakeOv([bottom, sedan, top])
    probes = rec.detect(wide)
    check("номера в полосах OSD отбрасываются", probes == [], f"{probes}")

    # Сбой инференса — «ответа нет», а не «кадр чист»: морфология
    # обязана включиться, предупреждение — выйти один раз, не на
    # каждый кадр.
    rec._ov = BoomOv()
    rec._ov_warn_at = 0.0
    morph_called = []
    rec._find_plate_areas = (
        lambda work: morph_called.append(work.shape[1])
        or [(200, 200, 60, 20)])
    warned = []

    class _Capture(logging.Handler):
        def emit(self, record):
            warned.append(record.getMessage())

    rec_logger = logging.getLogger("ai-detector.recognition")
    capture = _Capture()
    rec_logger.addHandler(capture)
    try:
        got = rec._ov_detections(wide)
        probes = rec.detect(wide)
        again = rec._ov_detections(wide)
    finally:
        rec_logger.removeHandler(capture)
    check("сбой инференса — None и морфология вместо «чистого нуля»",
          got is None and again is None
          and len(probes) == 1 and probes[0].text == "А123БВ45"
          and morph_called == [1280], f"{got} {probes} {morph_called}")
    check("предупреждение о сбое — одно, а не на каждый кадр",
          len(warned) == 1 and "морфолог" in warned[0], f"{warned}")

    # Файлов модели нет — распознаватель живёт морфологией; тип кузова
    # морфологии неоткуда взять.
    morph = []
    rec2 = recognition.PlateRecognizer(region="ru")
    rec2._find_plate_areas = (
        lambda work: morph.append(work.shape[1]) or [(200, 200, 60, 20)])
    rec2._neural_read_text = lambda crop, fmt: ("А123БВ45", 0.9)
    rec2._read_text = lambda crop, fmt: ("", 0.0)
    probes = rec2.detect(wide)
    check("нет IR-файлов — кадровый путь морфологии",
          morph == [1280] and len(probes) == 1
          and probes[0].vehicle_kind is None, f"{morph}")

    # Рамки машин для атрибутики NPU-камер — тем же IR-проходом,
    # отдельная детектор-модель не грузится.
    rec3 = recognition.PlateRecognizer(region="ru")
    rec3._ov = FakeOv([sedan, plate1])
    vehicle_boxes = rec3._vehicle_boxes(wide)
    check("рамки машин — из прохода детектора, с запасом и границами",
          vehicle_boxes == [(530, 230, 220, 170)] and len(rec3._ov.calls) == 1,
          f"{vehicle_boxes}")

    class FakeVehicleYolo:
        """Заглушка YOLOv8 машин: помнит вызовы, отвечает рамками xyxy."""

        def __init__(self, xyxy):
            self.xyxy = [np.array(x, dtype=float) for x in xyxy]
            self.calls = 0

        def predict(self, img, **kw):
            self.calls += 1
            row = type("row", (), {})()
            row.boxes = [type("box", (), {"xyxy": [b]})() for b in self.xyxy]
            return [row]

    # Пустой IR-проход — честный ноль работающей модели: будить из-за
    # него запасной детектор незачем.
    rec_clean = recognition.PlateRecognizer(region="ru")
    rec_clean._ov = FakeOv([plate1])
    fake_clean = FakeVehicleYolo([(0, 0, 1, 1)])
    rec_clean._vehicle_model = fake_clean
    check("пустой IR-проход машин — запасной YOLO не заводится",
          rec_clean._vehicle_boxes(wide) == [] and fake_clean.calls == 0
          and len(rec_clean._ov.calls) == 1)

    # None (файлов нет / сбой) — атрибутику машин спасает YOLOv8:
    # рамки берутся с тем же запасом и границами, что в пути .pt.
    rec_none = recognition.PlateRecognizer(region="ru")
    fake_yolo = FakeVehicleYolo([(100, 100, 200, 200)])
    rec_none._vehicle_model = fake_yolo
    boxes_fallback = rec_none._vehicle_boxes(wide)
    check("IR молчит (None) — рамки машин от запасного YOLO",
          fake_yolo.calls == 1 and boxes_fallback == [(95, 95, 110, 110)],
          f"{boxes_fallback}")
finally:
    env_restore(saved)

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)}")
    print("  " + ", ".join(failures))
    sys.exit(1)
print("все проверки пройдены")
