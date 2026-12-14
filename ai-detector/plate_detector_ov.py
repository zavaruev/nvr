"""Детектор номеров и машин в OpenVINO IR — второй движок поиска номеров.

Включается файлом .xml в PLATE_DETECTOR_MODEL: пока там .pt, работает
YOLOv8 (Ultralytics) и стек не меняется. Полезен не только поиском:
один прямой проход даёт и рамки номеров, и рамки машин — по ним
считается тип кузова события (metadata vehicle_kind) и кроп для
атрибутики mm2, отдельный проход детектора машин не нужен.

Вход — кадр, сжатый до 512×512 без сохранения пропорций, BGR как
есть, без деления на 255. Выход [1, 5376, 14]: четыре регистра рамки,
объектность и 9 классов; объектность и классы просигмоиды в самом
графе, оценка = объектность × класс. Решётки трёх масштабов идут
подряд строками: шаг 8 (64×64 клеток), 16 (32×32), 32 (16×16) —
4096 + 1024 + 256 = 5376 клеток.

Метка 0 — номерной знак; 1..8 — big_truck, bus, motorcycle, pickup,
sedan, suv, van, unknown.

Веса (xml + bin) в репозиторий не входят, кладутся в том
plate_models. При заданном PLATE_MODEL_URL (базовый URL каталога
релиза) ensure_model качает их в фоне с повторами и сверкой sha256 —
раздел «авто-доставка» внизу модуля; имена файлов в источнике
фиксированы. Сверка идёт и для уже лежащих файлов: хеш в настройке —
обещание оператора, и несовпавший файл перекачивается или сдаётся
оператору с предупреждением.
"""
from __future__ import annotations

import hashlib
import logging
import os
import threading
import time
import urllib.request

import cv2
import numpy as np

logger = logging.getLogger("ai-detector.plate-ov")

# --- контракт модели --------------------------------------------------------
# Размер входа.
INPUT_SIZE = 512
# Колонок на клетку: 4 регистра рамки, объектность, 9 классов.
OUTPUT_COLUMNS = 14
# Шаги решёток трёх масштабов.
STRIDES = (8, 16, 32)
# Клеток выхода: 64×64 + 32×32 + 16×16. Заодно контракт для сверки
# на инференсе — модель с другим числом клеток к этой решётке не
# привязана, и её «рамки» были бы мусором, а не детекциями.
OUTPUT_CELLS = sum((INPUT_SIZE // s) ** 2 for s in STRIDES)

# Метки модели.
PLATE_LABEL = 0
LABELS = ("plate", "big_truck", "bus", "motorcycle", "pickup",
          "sedan", "suv", "van", "unknown")

# Порог участия в отборе. Хвост ниже порога давится чуть более
# сильными рамками точно так же, поэтому набор выше рабочих порогов
# от этой отсечки не зависит — она нужна, чтобы не гонять по списку
# заведомый шум. Рабочие пороги по классам применяет вызывающий
# (см. recognition.py).
NMS_GATE = 0.01
# Пересечение, при котором оставленная рамка давит более слабую.
# Своя метка — строже: рамки одного и того же номера с соседних
# клеток пересекаются постоянно. Чужая — свободнее: номер лежит
# внутри рамки машины, и давить его вместе с машиной нельзя.
IOU_SAME_LABEL = 0.5
IOU_DIFF_LABEL = 0.9

_GRID: tuple[np.ndarray, np.ndarray, np.ndarray] | None = None


def _grid():
    """Таблицы клеток: (x, y, шаг) для всех 5376 клеток подряд."""
    global _GRID
    if _GRID is None:
        gx, gy, st = [], [], []
        for stride in STRIDES:
            side = INPUT_SIZE // stride
            x, y = np.meshgrid(np.arange(side, dtype=np.float32),
                               np.arange(side, dtype=np.float32))
            # Построчно: y внешним циклом, x внутренним.
            gx.append(x.reshape(-1))
            gy.append(y.reshape(-1))
            st.append(np.full(side * side, float(stride), dtype=np.float32))
        _GRID = (np.concatenate(gx), np.concatenate(gy), np.concatenate(st))
    return _GRID


def decode(raw):
    """Выход сети [b, 5376, 14] → (оценки [b, 9, 5376], рамки [b, 4, 5376]).

    Центр = (регистр + координата клетки) × шаг; размер =
    exp(регистр) × шаг. Экспонента без предела легко даёт «рамку» в
    миллиарды пикселей, а центр — за краем кадра: и того и другого не
    бывает, размер обрезается входом, центры прижимаются к нему по
    каждой оси.
    """
    raw = np.ascontiguousarray(raw, dtype=np.float32)
    gx, gy, st = _grid()
    cells = np.stack([gx, gy], axis=-1)
    strides = st.reshape(1, -1, 1)
    xy = (raw[:, :, 0:2] + cells) * strides
    wh = np.exp(raw[:, :, 2:4]) * strides
    edge = np.float32(INPUT_SIZE)
    wh = np.minimum(wh, edge)
    xy = np.clip(xy, np.float32(0.0), edge)
    boxes = np.ascontiguousarray(
        np.concatenate([xy, wh], axis=2).transpose(0, 2, 1))
    scores = np.ascontiguousarray(
        (raw[:, :, 4:5] * raw[:, :, 5:]).transpose(0, 2, 1))
    return scores, boxes


def nms(scores, boxes):
    """Кусорный отбор: одна рамка на клетку, слабое давится сильным.

    Клетку представляет лучшая её метка (при равных оценках — меньшая
    метка). Клетки с оценкой ниже NMS_GATE и NaN в отбор не идут.
    Дальше рамки партии обходятся по убыванию оценки (при равных —
    по номеру клетки): оставленная рамка попадает в результат и гасит
    более слабые с пересечением выше порога своей или чужой метки.
    Геометрия считается в f64 по регистрам f32: плавающая точка не
    должна менять состав отбора от машины к машине.

    Возвращает int32 [n, 3]: (партия, метка, клетка) в порядке оценок.
    """
    sc = np.asarray(scores)
    bx = np.asarray(boxes)
    gate = np.float32(NMS_GATE)
    same_thr = float(np.float32(IOU_SAME_LABEL))
    diff_thr = float(np.float32(IOU_DIFF_LABEL))
    batches, labels, cells = sc.shape
    rows: list[tuple[int, int, int]] = []
    for b in range(batches):
        best = sc[b][0]
        label = np.zeros(cells, dtype=np.int64)
        for l in range(1, labels):
            upd = sc[b][l] > best
            best = np.where(upd, sc[b][l], best)
            label = np.where(upd, l, label)
        live = np.nonzero((best >= gate) & np.isfinite(best))[0]
        if live.size == 0:
            continue
        g = bx[b][:, live].astype(np.float64)
        xmin = g[0] - g[2] / 2
        xmax = g[0] + g[2] / 2
        ymin = g[1] - g[3] / 2
        ymax = g[1] + g[3] / 2
        area = g[2] * g[3]
        score = best[live].astype(np.float64)
        order = np.argsort(-score, kind="stable")
        # Метки сначала срезаем по живым клеткам: переупорядочение
        # считает ранги в списке живых, а не индексы всех 5376 клеток.
        label = label[live]
        live = live[order]
        label = label[order]
        x1, x2 = xmin[order], xmax[order]
        y1, y2 = ymin[order], ymax[order]
        a = area[order]
        alive = np.ones(live.size, dtype=bool)
        for i in range(live.size):
            if not alive[i]:
                continue
            rows.append((b, int(label[i]), int(live[i])))
            j = np.nonzero(alive[i + 1:])[0] + i + 1
            if j.size == 0:
                continue
            wx = np.minimum(x2[i], x2[j]) - np.maximum(x1[i], x1[j])
            wy = np.minimum(y2[i], y2[j]) - np.maximum(y1[i], y1[j])
            wx = np.where(wx > 0, wx, 0.0)
            wy = np.where(wy > 0, wy, 0.0)
            inter = wx * wy
            iou = inter / (a[i] + a[j] - inter + 1e-6)
            kill = np.where(label[j] == label[i], iou > same_thr,
                            iou > diff_thr)
            alive[j[kill]] = False
    if not rows:
        return np.zeros((0, 3), dtype=np.int32)
    return np.asarray(rows, dtype=np.int32)


def _round_clip(value, low, high):
    """К ближайшему целому, половина — к чётному, потом в границы."""
    v = round(float(value))
    if v < low:
        return low
    if v > high:
        return high
    return v


def frame_detections(kept, scores, boxes, width, height):
    """Оставленные рамки в целые координаты кадра: (x, y, w, h).

    Рамки умножаются на отношение сторон исходного кадра к входу
    модели; координаты округляются (половина — к чётному, как в
    арифметике, из которой модель родилась) и прижимаются к
    последнему ПИКСЕЛЮ кадра. Вырожденные рамки — нулевая ширина или
    высота после округления — отбрасываются.
    """
    kx = width / INPUT_SIZE
    ky = height / INPUT_SIZE
    out: list[tuple[tuple[int, int, int, int], float, int]] = []
    for row in np.asarray(kept):
        b, label, cell = int(row[0]), int(row[1]), int(row[2])
        cx, cy, w, h = (float(boxes[b, 0, cell]), float(boxes[b, 1, cell]),
                        float(boxes[b, 2, cell]), float(boxes[b, 3, cell]))
        x1 = _round_clip((cx - w / 2) * kx, 0, width - 1)
        y1 = _round_clip((cy - h / 2) * ky, 0, height - 1)
        x2 = _round_clip((cx + w / 2) * kx, 0, width - 1)
        y2 = _round_clip((cy + h / 2) * ky, 0, height - 1)
        if x1 >= x2 or y1 >= y2:
            continue
        out.append(((x1, y1, x2 - x1, y2 - y1),
                    float(scores[b, label, cell]), label))
    return out


class OvDetector:
    """OpenVINO-детектор: один вызов detect(кадр).

    Импорт openvino внутри __init__: тесты бегают на фальшивой сети,
    без библиотеки. Инференс под блокировкой: рамки ищут сразу
    несколько воркеров (PLATE_WORKERS), а CPU-плагин и так
    распараллелен поканально — очередь из лишних вызовов дешевле
    свалки конкурентных запросов.
    """

    def __init__(self, model_path: str):
        from openvino.runtime import Core

        net = Core().compile_model(model_path, "CPU")
        if len(net.outputs) != 1:
            raise RuntimeError(
                f"у модели детектора выходов {len(net.outputs)}, ожидался один")
        self.net = net
        self.out = net.output(0)
        try:
            columns = self.out.partial_shape[-1].get_length()
        except Exception:
            # Размерность динамическая — проверим на первом инференсе.
            columns = OUTPUT_COLUMNS
        if columns != OUTPUT_COLUMNS:
            raise RuntimeError(
                f"у модели детектора {columns} колонок на клетку, "
                f"ожидалось {OUTPUT_COLUMNS}")
        self.lock = threading.Lock()

    def detect(self, img: np.ndarray
               ) -> list[tuple[tuple[int, int, int, int], float, int]]:
        """Кадр BGR → [(рамка (x, y, w, h), оценка, метка)]."""
        if img is None or img.shape[0] < 1 or img.shape[1] < 1:
            return []
        # Сжатие без сохранения пропорций: контракт входа модели.
        frame = cv2.resize(img, (INPUT_SIZE, INPUT_SIZE),
                           interpolation=cv2.INTER_LINEAR)
        batch = np.ascontiguousarray(
            frame.astype(np.float32).transpose(2, 0, 1)[None])
        with self.lock:
            raw = self.net(batch)[self.out]
        raw = np.asarray(raw, dtype=np.float32)
        if raw.ndim != 3 or raw.shape[2] != OUTPUT_COLUMNS:
            raise RuntimeError(
                f"выход модели детектора {raw.shape}, "
                f"ожидался [n, m, {OUTPUT_COLUMNS}]")
        if raw.shape[1] != OUTPUT_CELLS:
            # Число клеток — часть контракта: решётки 8/16/32 зашиты
            # в декодер, и модель с другим выходом не «другая», а
            # чужая — координаты из неё считались бы от пустого места.
            raise RuntimeError(
                f"у модели детектора {raw.shape[1]} клеток, "
                f"ожидалось {OUTPUT_CELLS} (шаги 8/16/32)")
        scores, boxes = decode(raw)
        return frame_detections(nms(scores, boxes), scores, boxes,
                                img.shape[1], img.shape[0])


# --- авто-доставка файлов модели --------------------------------------------
def files_complete(model_path: str) -> bool:
    """Полный ли набор модели: xml и парный bin.

    Один xml — не готовность: закачка идёт двумя файлами, и xml без
    пары означает «качается», а не «скачано». По тому же критерию
    _ov_detections в recognition.py решает, ждать ли закачку.
    """
    return os.path.exists(model_path) and \
        os.path.exists(os.path.splitext(model_path)[0] + ".bin")


def model_plan() -> list[tuple[str, str]]:
    """Файлы закачки: (имя в источнике, локальный путь).

    Имя в источнике не выводится из локального имени: базовый URL
    отдаёт канонические yolox_multi.xml / yolox_multi.bin, а локальный
    путь задаётся переменной окружения и оператором может быть
    переименован — переименование локальных файлов не должно искать
    под собой переименованные удалённые. bin получается через
    splitext: расширение xml сверяется без учёта регистра, и «.XML»
    — тоже IR-модель. xml — последним: частично укомплектованный
    каталог без xml не выглядит готовым ни для человека, ни для
    загрузчика.
    """
    xml = os.getenv("PLATE_DETECTOR_MODEL", "")
    return [
        ("yolox_multi.bin", os.path.splitext(xml)[0] + ".bin"),
        ("yolox_multi.xml", xml),
    ]


def _digest_map() -> tuple[dict[str, str], str]:
    """PLATE_MODEL_SHA256 в виде {имя файла: хеш} и текст ошибки.

    Формат — «имя=хеш» через пробел; куски без «=» пропускаются.
    Пустая переменная — проверка выключена: файлы, принесённые
    руками, идут без хешей.

    Непустая карта обязана покрывать все файлы закачки и содержать
    только sha256 (64 шестнадцатеричных знака). Карта, покрывающая
    лишь часть файлов, означала бы закачку пары, где половина идёт
    без сверки; ошибка — не исключение, закачку просто прекращают,
    а текст уходит в предупреждение (один раз на проход, а не на
    каждый файл).
    """
    items = os.getenv("PLATE_MODEL_SHA256", "").split()
    digests: dict[str, str] = {}
    for item in items:
        name, sep, value = item.partition("=")
        if sep:
            digests[name] = value.strip().lower()
    if not items:
        return digests, ""
    hex_digits = set("0123456789abcdef")
    for name in ("yolox_multi.bin", "yolox_multi.xml"):
        value = digests.get(name, "")
        if len(value) != 64 or not set(value) <= hex_digits:
            what = "некорректен" if name in digests else "не задан"
            return digests, (
                f"PLATE_MODEL_SHA256: хеш файла {name} {what} ({value!r}); "
                "закачка выключена, карта обязана покрывать оба файла "
                "64-разрядным sha256")
    return digests, ""


def _file_digest(path: str) -> str:
    """sha256 файла; пустая строка — файл не читается."""
    digest = hashlib.sha256()
    try:
        with open(path, "rb") as f:
            for chunk in iter(lambda: f.read(1 << 16), b""):
                digest.update(chunk)
    except OSError:
        return ""
    return digest.hexdigest()


def _fetch(url: str, path: str, sha256: str | None) -> bool:
    """Скачивание в два хода: временный файл, потом замена. True — успех.

    Качать сразу в конечное имя нельзя: обрыв связи оставит битый
    файл, а следующий старт принимает существование файла за
    «скачано» и докачивать не будет. Временное имя фиксированное и в
    том же каталоге: os.replace атомарен только внутри одной файловой
    системы, а обрывок прошлой попытки перезаписывается, а не копится.

    Обрыв виден по Content-Length, когда источник его объявляет:
    прочитано меньше заявленного — файл не публикуется, «готовый»
    наполовину xml так же опасен, как отсутствующий. Хеш шума не
    ловит: пустая карта оставляла бы обрезанный bin готовым.
    """
    tmp = path + ".part"
    digest = hashlib.sha256()
    try:
        # Каталог создаём здесь же, а не до try: сбой создания —
        # та же история, что и сбой сети — предупреждение и повтор,
        # а не падение фонового потока. Имени без каталога быть
        # может: пустой dirname — не ошибка, makedirs("") падает.
        parent = os.path.dirname(path)
        if parent:
            os.makedirs(parent, exist_ok=True)
        with urllib.request.urlopen(url, timeout=30) as src:
            # Таймаут на операцию чтения, а не на закачку целиком:
            # канал может быть медленным, но живым.
            header = src.headers.get("Content-Length", "")
            try:
                expected = int(header) if header else None
            except ValueError:
                expected = None
            written = 0
            with open(tmp, "wb") as dst:
                while True:
                    chunk = src.read(65536)
                    if not chunk:
                        break
                    dst.write(chunk)
                    digest.update(chunk)
                    written += len(chunk)
        if expected is not None and written != expected:
            raise ValueError(
                f"закачка оборвана: получено {written} из {expected} байт")
        if sha256 and digest.hexdigest() != sha256:
            # Несовпавший хеш — не сетевой сбой: источник отдаёт не те
            # файлы, повторять бессмысленно. Файл не публикуем,
            # предупреждение называет причину оператору.
            raise ValueError(
                f"ожидали sha256 {sha256}, получили {digest.hexdigest()}")
        os.replace(tmp, path)
        logger.info(f"детектор номеров: загружен {os.path.basename(path)}")
        return True
    except Exception as e:
        if os.path.exists(tmp):
            os.unlink(tmp)
        logger.warning(f"детектор номеров: не удалось скачать {url}: {e}")
        return False


def download_missing() -> bool:
    """Один заход закачки недостающих файлов. True — полный набор.

    Расширение .xml сверяется без учёта регистра: путь детектора
    пишет оператор, и «.XML» — тоже IR-модель. Другое расширение —
    .pt по умолчанию — означает «не просили»: их файлы ведёт
    ensure_plate_model в main.py.

    Хеши проверяются и у уже лежащих файлов, не только у свежих:
    релиз может заменить пары под прежними именами, и несверенный
    старый файл выдавал бы себя за новый вечно. Сверка идёт раз на
    проход фонового потока — не на каждый кадр. Несовпавший файл
    перекачивается: слово источника (объявленный хеш) весит больше,
    чем молчание файла.
    """
    xml = os.getenv("PLATE_DETECTOR_MODEL", "")
    if not xml.lower().endswith(".xml"):
        return False
    digests, config_error = _digest_map()
    if config_error:
        logger.warning(f"детектор номеров: {config_error}")
        return False
    url = os.getenv("PLATE_MODEL_URL", "").rstrip("/")
    for name, path in model_plan():
        pinned = digests.get(name)
        if os.path.exists(path):
            if not pinned:
                continue
            actual = _file_digest(path)
            if actual == pinned:
                continue
            # actual == "": файл не читается — считаем несовпадением.
            if not url:
                logger.warning(
                    f"детектор номеров: {name} не сходится с заданным "
                    "хешем, а PLATE_MODEL_URL не задан — исправить "
                    "файл может только оператор")
                return False
            logger.warning(
                f"детектор номеров: {name} не сходится с заданным "
                f"хешем ({actual or 'не читается'}), перекачивается")
        elif not url:
            # Источник не задан и файла нет — это настройка «файлы
            # принесут руками», а не сбой.
            return False
        if not _fetch(f"{url}/{name}", path, pinned):
            return False
    return True


def ensure_model() -> None:
    """Фоновая закачка файлов модели с повторами, до полного набора.

    Канал может быть недоступен именно в момент старта; без повторов
    детектор остался бы на морфологии до перезапуска контейнера.
    Пауза растёт от минуты до десяти, чтобы надолго упавший источник
    не писал в журнал поминутно.

    Без источника поводы повторяться кончились (файлы принесут
    руками), но один проход всё равно нужен: заданная карта хешей —
    обещание оператора, и молча принять под ней чужой файл нельзя.
    """
    if not os.getenv("PLATE_DETECTOR_MODEL", "").lower().endswith(".xml"):
        return
    url = os.getenv("PLATE_MODEL_URL", "")
    if not url and not os.getenv("PLATE_MODEL_SHA256", ""):
        return
    delay = 60
    while not download_missing():
        if not url:
            # Файлы неполные или не сходятся с хешами, а докачать
            # нечем: предупреждение уже вышло, повторять нечего.
            return
        time.sleep(delay)
        delay = min(delay * 2, 600)
