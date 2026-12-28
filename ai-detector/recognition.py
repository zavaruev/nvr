"""Распознавание лиц и автомобильных номеров.

Модуль решает две задачи:

1. ЛИЦА — по кадру находим лица и считаем для каждого эмбеддинг (ArcFace).
   Эмбеддинг уходит в бэкенд, там сравнивается со справочником известных лиц.
   Сравнение вынесено на бэкенд, потому что справочник меняется через API,
   а детектор не должен ходить в БД на каждый кадр.

2. НОМЕРА — находим область номерного знака и распознаём символы.
   Результат (текст + уверенность) тоже уходит в бэкенд.

Почему эмбеддинги, а не сравнение «в лоб»: сравнивать векторы (косинусная
близость) устойчиво к ракурсу и освещению, а прямое сравнение картинок —
нет.

Модуль спроектирован так, чтобы при отсутствии моделей/библиотек детектор
продолжал работать: распознавание просто отключается с предупреждением.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from dataclasses import dataclass, field
from typing import TYPE_CHECKING

import cv2
import numpy as np

from plate_format import PlateFormat
import plate_format

if TYPE_CHECKING:
    from vehicle_make import VehicleAttrs

logger = logging.getLogger("ai-detector.recognition")


@dataclass
class FaceProbe:
    """Найденное лицо: эмбеддинг для сравнения и рамка для отладки."""

    embedding: list[float]
    bbox: dict[str, float] = field(default_factory=dict)
    # Качество/уверенность детекции лица, если модель её отдаёт
    det_score: float = 0.0


@dataclass
class PlateProbe:
    """Распознанный номер: текст, уверенность и рамка.

    Атрибутика машины (марка, модель, тип кузова, цвет, ракурс,
    направление, год) — необязательное поле vehicle: заполняется
    только движком mm2 (PLATE_VEHICLE_MAKE=mm2) и только когда рамка
    машины известна. Его отсутствие — нормальное состояние: событие о
    номере полноценно и без него.

    Грубый тип машины (sedan, bus, ...) — отдельное поле vehicle_kind:
    его даёт IR-детектор номеров в том же проходе, что и рамки (см.
    plate_detector_ov.py), отдельная модель и движок mm2 не нужны.
    None — тип в этом кадре не искали. Рядом идёт уверенность рамки
    машины vehicle_kind_confidence: бэкенд принимает тип и его оценку
    одной группой, и без оценки приём не отличит уверенный тип от
    находки наугад.
    """

    text: str
    confidence: float
    bbox: dict[str, float] = field(default_factory=dict)
    vehicle: "VehicleAttrs | None" = None
    vehicle_kind: str | None = None
    vehicle_kind_confidence: float | None = None


def plate_ocr_engine() -> str:
    """Движок нейро-OCR номеров: выбор или «ocr3» по умолчанию.

    По умолчанию ocr3 — на корпусе 600 кадров он читает 86.0%,
    лучший вариант cct — 63.5%, а на номерах с трёхзначным регионом
    разрыв 83.1% против 27.7%. Пустая переменная — не выбор
    оператора (compose подставляет пустую строку), а явное
    PLATE_OCR_ENGINE=fast-plate-ocr возвращает стек на cct. Веса
    ocr3 качает plate_ocr3.ensure_ocr3_model; до их готовности
    рабочим путём остаётся tesseract.
    """
    return os.getenv("PLATE_OCR_ENGINE", "") or "ocr3"


def available_ocr_models() -> list[str]:
    """Какие модели OCR номеров реально лежат на диске.

    Список нужен странице «Детекция»: в выпадающем списке показываем
    только загруженное. Предложить незагруженную модель нельзя — выбор
    молча ушёл бы на запасной tesseract, и качество чтения упало бы без
    единой ошибки в журнале.
    """
    models: list[str] = []
    # ocr3 — IR-модель под РФ/КЗ (OpenVINO). Показываем, только
    # когда веса на месте.
    ocr3_path = os.getenv("PLATE_OCR3_MODEL",
                          "/app/models/ocr3/saved_model.xml")
    if os.path.exists(ocr3_path):
        models.append("ocr3")
    # Модели fast-plate-ocr лежат в кэше хаба: каталог на модель.
    cache = os.path.expanduser(
        os.getenv("FAST_PLATE_OCR_CACHE", "~/.cache/fast-plate-ocr"))
    try:
        models.extend(
            name for name in sorted(os.listdir(cache))
            if os.path.isdir(os.path.join(cache, name))
        )
    except OSError:
        pass
    return models


def available_plate_detectors() -> list[str]:
    """Модели поиска области номера, которые есть на диске.

    Расширение решает, каким рантаймом считать: .xml — OpenVINO
    (NPU, графика Intel или процессор), .pt — torch (может пойти на видеокарту).
    """
    default = "/app/models"
    found: list[str] = []
    for name in ("yolox_multi.xml", "plate_yolov8n.pt"):
        path = os.path.join(default, name)
        if os.path.exists(path):
            found.append(path)
    return found


def _env_float(name: str, default: float) -> float:
    """Число из переменной окружения; пустая строка — как незаданная.

    Compose с «${VAR:-}» подставляет пустую строку, когда оператор
    ничего не выбрал: разбор обязан это переваривать.
    """
    raw = os.getenv(name, "").strip()
    return float(raw) if raw else default


def _env_set(name: str) -> bool:
    """Явный ли override: пустая строка — «не задано», а не выбор.

    Дефолты, привязанные к движку (пороги IR-модели, запас кропа
    ocr3), включаются только без явного выбора оператора.
    """
    return bool(os.getenv(name, "").strip())


class FaceRecognizer:
    """Детекция лиц и расчёт эмбеддингов через insightface (ArcFace).

    Модель загружается один раз и используется повторно: инициализация
    insightface занимает секунды, делать это на каждый кадр нельзя.
    """

    def __init__(self, device: str = "cpu", det_size: int = 640):
        self.available = False
        self.app = None
        self._lock = threading.Lock()
        # Кадры меньше этого размера модель обрабатывает плохо, поэтому
        # детектор пропускает уменьшенные кадры субпотока.
        self.det_size = det_size

        try:
            import onnxruntime
            from insightface.app import FaceAnalysis

            # Провайдер выбираем по фактическим возможностям onnxruntime, а не
            # по наличию видеокарты: сборка без поддержки CUDA запрос
            # CUDAExecutionProvider принимает, но считает всё равно на
            # процессоре и при этом пишет предупреждение «provider is not in
            # available provider names». Итог работы от этого не меняется,
            # а журнал становится обманчивым и мешает разбирать настоящие сбои.
            actual = set(onnxruntime.get_available_providers())
            if device not in ("cpu", "CPU") and "CUDAExecutionProvider" in actual:
                providers = ["CUDAExecutionProvider", "CPUExecutionProvider"]
                ctx_id = 0
            else:
                providers = ["CPUExecutionProvider"]
                ctx_id = -1

            self.app = FaceAnalysis(
                name="buffalo_l",  # лёгкий набор моделей, детекция + ArcFace
                providers=providers,
                allowed_modules=["detection", "recognition"],
            )
            # det_size задаёт входной размер детектора лиц.
            self.app.prepare(ctx_id=ctx_id, det_size=(self.det_size, self.det_size))
            self.available = True
            # В журнал идёт не список запрошенных провайдеров, а фактический:
            # если onnxruntime собран без CUDA, запрос CUDAExecutionProvider
            # молча откатывается на CPU, и запись в журнале оказывается ложной —
            # по ней казалось, что лица считаются на видеокарте, а на самом
            # деле на процессоре.
            logger.info(f"распознавание лиц включено (провайдеры: {self._providers()})")
        except Exception as e:
            # Отсутствие модели не должно останавливать детекцию объектов.
            logger.warning(f"распознавание лиц недоступно: {e}")

    def _providers(self) -> list[str]:
        """Собирает провайдеры, на которых действительно считаются модели.

        Запрошенный список и фактический совпадают не всегда: onnxruntime без
        поддержки CUDA принимает запрос на GPU и выполняет всё на процессоре.
        """
        used: set[str] = set()
        for model in (getattr(self.app, "models", {}) or {}).values():
            session = getattr(model, "session", None)
            if session is not None:
                used.update(session.get_providers())
        return sorted(used)

    def detect(self, img: np.ndarray, strict: bool = False) -> list[FaceProbe]:
        """Находит лица на кадре и считает эмбеддинги.

        strict=True пробрасывает сбой модели вызывающему. Нужен там, где
        пустой список означает решение («в кадре никого»): в обычном цикле
        кадров сбой лучше проглотить, а в запросе датасета он должен стать
        ошибкой, иначе сломанная модель навсегда запишется как пустая комната.
        """
        if not self.available or img is None:
            return []

        h, w = img.shape[:2]
        if h < 64 or w < 64:
            return []

        # FaceAnalysis не потокобезопасен: onnxruntime-сессия одна на объект.
        with self._lock:
            try:
                faces = self.app.get(img)
            except Exception as e:
                logger.debug(f"сбой детекции лиц: {e}")
                if strict:
                    raise
                return []

        out: list[FaceProbe] = []
        for f in faces:
            emb = getattr(f, "normed_embedding", None)
            if emb is None:
                emb = getattr(f, "embedding", None)
            if emb is None:
                continue
            x1, y1, x2, y2 = [float(v) for v in f.bbox]
            out.append(FaceProbe(
                embedding=[float(v) for v in emb],
                bbox={"x": x1, "y": y1, "w": x2 - x1, "h": y2 - y1},
                det_score=float(getattr(f, "det_score", 0.0)),
            ))
        return out

    # FACE_CROP_PAD — сколько отступить от рамки лица при вырезке эталона,
    # в долях от стороны самой рамки. Кроп получается квадратный, лицо
    # занимает примерно треть его стороны.
    #
    # Почему нужен запас, а не выровненный по точкам лица кроп (norm_crop).
    # Плотно обрезанное выровненное лицо детектор SCRFD не находит (проверено
    # на norm_crop 112 и 256: “лицо не найдено”), а по эталонному снимку
    # бэкенд потом пересчитывает вектор (кнопка «пересчитать» и массовый
    # пересчёт после смены модели). С запасом в сторону лица SCRFD находит
    # его снова, а косинус с вектором по исходному кадру — 0.92–0.97.
    FACE_CROP_PAD = 1.0

    def crop_face(self, img: np.ndarray, probe: FaceProbe) -> bytes:
        """Вырезает лицо по рамке с запасом и возвращает JPEG.

        Зачем: эталоном в справочнике должен быть портрет человека, а не
        кадр с камеры целиком. По кадру нельзя понять, кого назвали, и
        модель ищет лицо там же, где его нашла в событии: на общем плане
        это 20–100 пикселей, и точность узнавания падает.
        """
        x = float(probe.bbox.get("x", 0.0))
        y = float(probe.bbox.get("y", 0.0))
        w = float(probe.bbox.get("w", 0.0))
        h = float(probe.bbox.get("h", 0.0))
        if w <= 0 or h <= 0:
            return b""

        H, W = img.shape[:2]
        side = max(w, h) * (1 + 2 * self.FACE_CROP_PAD)
        half = side / 2
        cx, cy = x + w / 2, y + h / 2
        x1 = int(max(0, round(cx - half)))
        y1 = int(max(0, round(cy - half)))
        x2 = int(min(W, round(cx + half)))
        y2 = int(min(H, round(cy + half)))
        if x2 - x1 < 8 or y2 - y1 < 8:
            return b""

        crop = img[y1:y2, x1:x2]
        ok, buf = cv2.imencode(".jpg", crop, [int(cv2.IMWRITE_JPEG_QUALITY), 92])
        if not ok:
            return b""
        return buf.tobytes()


def face_det_size() -> int:
    """Размер входа детектора лиц, заданный для этой установки.

    По умолчанию 640 — как у существующей детекции NVR. Но наш прежний
    API распознавания работал с 1280, и при переезде кадры, которые он
    видел, могут исчезнуть. Размер вынесен в окружение, чтобы во время
    параллельной проверки можно было поставить то же значение без правки
    кода и сравнить результаты на одних и тех же кадрах.
    """
    raw = os.getenv("FACE_DET_SIZE", "").strip()
    if not raw:
        return 640
    try:
        value = int(raw)
    except ValueError:
        return 640
    return value if 320 <= value <= 1920 else 640


def face_probe_quality(img: np.ndarray, bbox: dict[str, float]) -> tuple[float, float]:
    """Оценка качества кадра по лицу: резкость и средняя яркость.

    Пороги приходят из сервиса, который настраивал их на живых кадрах.
    Здесь только вычисление: если вычисление окажется в другом модуле,
    пороги и числа начнут расходиться. Блюр — дисперсия Лапласиана по
    серому изображению, яркость — среднее по тому же вырезу.
    """
    if img is None or not bbox:
        return 0.0, 0.0
    x, y = int(bbox.get("x", 0)), int(bbox.get("y", 0))
    w, h = int(bbox.get("w", 0)), int(bbox.get("h", 0))
    if w <= 0 or h <= 0:
        return 0.0, 0.0
    crop = img[max(0, y):max(0, y + h), max(0, x):max(0, x + w)]
    if crop.size == 0:
        return 0.0, 0.0
    gray = cv2.cvtColor(crop, cv2.COLOR_BGR2GRAY) if crop.ndim == 3 else crop
    return float(cv2.Laplacian(gray, cv2.CV_64F).var()), float(gray.mean())


class PlateRecognizer:
    """Распознавание автомобильных номеров.

    Порядок обработки:
      1. кадр обрезается до ЗОНЫ поиска (если она задана в настройках) —
         это главная защита от OSD-меню камеры в углу кадра;
      2. в оставшейся части ищутся прямоугольные области, похожие на номер;
      3. текст читается Tesseract и нормализуется;
      4. строка проверяется на соответствие формату номера.

    Детекция области — морфологией и контурами, без отдельной нейросети.
    Такой подход дешевле и не требует ещё одной модели в образе.
    """

    # Кто сейчас грузит модель, см. _load_once.
    _loading = {"_ov": threading.Lock(), "_ocr3": threading.Lock(),
                "_mm2": threading.Lock()}

    # Сколько распознаваний Tesseract разрешено выполнять одновременно.
    #
    # Раньше вызовы шли строго по одному под общей блокировкой, и на потоке
    # кадров зоны номеров это оказалось узким местом. Замер на живой камере:
    # один вызов Tesseract стоит около 0,2 с, а кадр с несколькими
    # кандидатами — до 0,6 с, потому что текст пробуется в нескольких
    # вариантах подготовки. Кадры зоны идут 5 раз в секунду на каждую
    # камеру с включёнными номерами, то есть четыре камеры давали 12-20
    # кадров в секунду при пропускной способности около двух: очередь росла,
    # детектор отставал от потока, и NATS выбрасывал кадры как slow consumer.
    # Побочный эффект был хуже: распознавание номера на основном кадре
    # вставало в ту же очередь и держало общий цикл кадров всех камер
    # шесть секунд.
    #
    # Tesseract вызывается отдельным процессом на каждый запрос и никакого
    # общего состояния не имеет (pytesseract пишет свой временный файл и
    # убирает его за собой), поэтому параллельные вызовы безопасны.
    # Ограничение нужно, чтобы не породить сотни процессов сразу.
    OCR_PARALLEL = 4

    # Сколько прямоугольников-кандидатов отдаётся в OCR за один кадр.
    #
    # Было пять. Замер на живых кадрах зоны показал, что кадр с кандидатами
    # стоит секунды: до 5 кандидатов на 3 варианта подготовки — это до
    # 15 запусков Tesseract по 0,2 с (медиана 3,4 с, максимум 4,4 с). При
    # потоке 2,5 кадра в секунду на камеру очередь не разбирается, и NATS
    # выбрасывает кадры целиком. Лучше разобрать два самых крупных кандидата
    # и дождаться следующего кадра: кадров приходит много, номер виден на
    # нескольких подряд.
    MAX_CANDIDATES = 2

    # Бюджет времени на распознавание одного кадра, миллисекунды.
    #
    # Страховка от кадра, в котором кандидатов много и все — текстуры:
    # без ограничения один такой кадр занимает очередь на секунды, а очередь
    # общая на все камеры. При исчерпании бюджета возвращаем то, что уже
    # прочитано, и ждём следующий кадр.
    OCR_BUDGET_MS = 1000

    def __init__(self, region: str = "ru", device: str = "auto",
                 ocr_engine: str = "", detector_model: str = "",
                 ov_device: str = "auto"):
        self.available = False
        self.region = region
        # Отдельно от device: тот уже сведён к cuda или cpu, а OpenVINO
        # работает с NPU и графикой Intel.
        self.ov_device = ov_device
        # Устройство для нейросетевого OCR. Строка chosen на странице
        # настроек детекции: «auto» — модель сама решит, cpu — только
        # процессор. Значение влияет на fast-plate-ocr, где его можно
        # задать; морфологический запасной путь всегда считает на CPU.
        self.device = device
        self._pytesseract = None
        # Семафор вместо блокировки: параллельность ограничена, но не сведена
        # к одному вызову.
        self._ocr_slots = threading.Semaphore(self.OCR_PARALLEL)
        # Нейросетевой детектор области номера: загружается при первом
        # разборе кадра, чтобы не задерживать старт контейнера.
        self._model = None
        # Время последней попытки загрузки. Файл весов может появиться
        # позже — его скачивает детектор при старте, — поэтому неудачную
        # попытку повторяем, а не запоминаем навсегда.
        self._model_tried_at = 0.0
        # IR-модель области номера (PLATE_DETECTOR_MODEL с расширением
        # .xml, см. plate_detector_ov.py): рамки машин и грубый тип
        # кузова даёт тот же прямой проход, отдельный детектор машин
        # не нужен.
        self._ov = None
        self._ov_tried_at = 0.0
        # Момент последнего предупреждения о сбое инференса: сбой
        # повторяется на каждом кадре, а журнал не должен.
        self._ov_warn_at = 0.0
        # Путь модели детектора и пороги перепричитываем на экземпляре:
        # класс разобрал их при импорте модуля, а окружение меняется
        # позже (compose — на старте, тесты — и вовсе после импорта).
        # Дальше по __init__ выбор движка (расширение .xml) и движковые
        # дефолты подменяют пусто-не-заданные значения.
        # Модель детектора области номера: выбор оператора (со страницы
        # «Детекция») важнее переменной окружения — так же, как устройства
        # вычислений. Расширение файла выбирает движок: .xml — OpenVINO
        # (NPU, графика Intel или CPU), .pt — Ultralytics/torch (может считать на видеокарте).
        self.MODEL_PATH = (detector_model
                           or os.getenv("PLATE_DETECTOR_MODEL", self.MODEL_PATH))
        self.CROP_PAD = _env_float("PLATE_CROP_PAD", self.CROP_PAD)
        self.MODEL_CONF = _env_float("PLATE_MODEL_CONF", self.MODEL_CONF)
        self.VEHICLE_CONF = _env_float("PLATE_VEHICLE_CONF",
                                        self.VEHICLE_CONF)
        # Пороги IR-модели ниже: её оценки — сигмоиды, и уверенность
        # 0.35, подобранная для YOLOv8, отсекает половину верных
        # номеров. 0.2 — настройка, на которой замерен корпус (номера
        # найдены на 599 кадрах из 600). Явные PLATE_MODEL_CONF и
        # PLATE_VEHICLE_CONF сильнее дефолта — тот же приём, что у
        # CROP_PAD движка ocr3.
        if self.uses_ir_model:
            if not _env_set("PLATE_MODEL_CONF"):
                self.MODEL_CONF = 0.2
            if not _env_set("PLATE_VEHICLE_CONF"):
                self.VEHICLE_CONF = 0.2

        # OCR номеров нейросетью вместо Tesseract.
        #
        # Замер на живом проезде камеры .87: номер У185КК178 Tesseract
        # прочитал как «TYAB5KK78», а модель fast-plate-ocr — «Y185KK77».
        # Плюс модель впятеро быстрее: 37 мс против 200 мс на кроп.
        # Пустое значение переменной оставляет старый путь на Tesseract.
        self.ocr_model_name = os.getenv(
            "PLATE_OCR_MODEL", "european-plates-mobile-vit-v2-model")
        self._ocr_model = None
        self._ocr_model_tried_at = 0.0
        # Движок нейро-OCR: «ocr3» (по умолчанию, см. plate_ocr_engine)
        # или «fast-plate-ocr» — см. plate_ocr3.py. Строка, а не объект:
        # контейнер без весов движка обязан стартовать и работать на
        # tesseract, а не падать.
        # Выбор оператора: «ocr3» — модель под РФ/КЗ (точнее), любое другое
        # имя — модель fast-plate-ocr (универсальная, но хуже на российских
        # номерах с трёхзначным регионом). Пусто — значение установки.
        chosen = (ocr_engine or "").strip()
        if chosen and chosen != "ocr3":
            self.ocr_engine = "fast-plate-ocr"
            self.ocr_model_name = chosen
        else:
            self.ocr_engine = plate_ocr_engine()
            if chosen == "ocr3":
                self.ocr_engine = "ocr3"
        self._ocr3 = None
        self._ocr3_tried_at = 0.0
        # Ставится только когда загрузка точно не самоисправится:
        # подробности в _ocr3_read_text.
        self._ocr3_disabled = False
        # RU и KZ даются парой: номера двух стран в потоке перемешаны.
        # «any» — не отсекать по стране и не подсовывать шаблоны.
        region_l = (region or "").strip().lower()
        if region_l in ("ru", "kz"):
            self.ocr3_regions = ["ru", "kz"]
        elif region_l in ("", "any"):
            self.ocr3_regions = []
        else:
            self.ocr3_regions = [region_l]
        # Запас кропа у движков разный: cct точнее без него, OCR3 — с 8%
        # (86.0% против 82.2%): бокс детектора режет крайние знаки.
        # Явный PLATE_CROP_PAD сильнее дефолта.
        if self.ocr_engine == "ocr3" and not _env_set("PLATE_CROP_PAD"):
            self.CROP_PAD = 0.08
        # Порог уверенности кандидатов OCR3: 0.6 — из замера (слабее —
        # мусор в события, сильнее — потеря верных номеров). Парсится
        # здесь, а не на уровне класса: класс грузится вместе с
        # детектором до выбора движка, и кривое значение движка,
        # которого нет, не должно валить старт всего сервиса.
        self.ocr3_threshold = 0.6
        if self.ocr_engine == "ocr3":
            raw = os.getenv("PLATE_OCR3_THRESHOLD", "").strip()
            if raw:
                try:
                    value = float(raw)
                    if not 0.0 <= value <= 1.0:
                        raise ValueError(raw)
                    self.ocr3_threshold = value
                except ValueError:
                    logger.warning(f"кривой PLATE_OCR3_THRESHOLD={raw!r}, "
                                   "работаю с порогом 0.6")
        # Атрибутика машин движком mm2 (см. vehicle_make.py).
        # Строка, а не объект: контейнер без весов mm2 обязан стартовать
        # и работать с одними номерами. «or» убирает пустую строку,
        # которую отдаёт compose.
        self.make_engine = os.getenv("PLATE_VEHICLE_MAKE", "") or ""
        self._mm2 = None
        self._mm2_tried_at = 0.0
        # Ставится только когда загрузка точно не самоисправится:
        # подробности в _read_vehicle.
        self._mm2_disabled = False
        # Порог уверенности марки: 0.5 из замера на корпусе 600 кадров —
        # средняя уверенность верных марок 0.70, неверных 0.42. Парсится
        # только при включённом движке: кривое значение выключенного
        # движка не должно валить старт сервиса (как у PLATE_OCR3).
        self.mm2_threshold = 0.5
        if self.make_engine == "mm2":
            raw = os.getenv("PLATE_MM2_THRESHOLD", "").strip()
            if raw:
                try:
                    value = float(raw)
                    if not 0.0 <= value <= 1.0:
                        raise ValueError(raw)
                    self.mm2_threshold = value
                except ValueError:
                    logger.warning(f"кривой PLATE_MM2_THRESHOLD={raw!r}, "
                                   "работаю с порогом 0.5")
        # Детектор машин (COCO): нужен для поиска номера на крупных кадрах.
        self._vehicle_model = None
        self._vehicle_model_tried = False

        try:
            import pytesseract
            # Проверяем, что бинарник tesseract доступен: без него
            # pytesseract импортируется, но падает при вызове.
            pytesseract.get_tesseract_version()
            self._pytesseract = pytesseract
            self.available = True
            logger.info("распознавание номеров включено (tesseract)")
        except Exception as e:
            logger.warning(f"распознавание номеров недоступно: {e}")

    def detect(self, img: np.ndarray, zone: list[dict] | None = None,
               fmt: PlateFormat | None = None,
               vehicle_attrs: bool = True) -> list[PlateProbe]:
        """Ищет номерные знаки и распознаёт текст.

        zone — полигон зоны поиска в нормализованных координатах (0..1).
               Пустой список означает «весь кадр».
        fmt  — правила формата номера; None означает «не проверять».
        vehicle_attrs — считать ли атрибутику машины по рамке. Путь
               зоны передаёт False: кадр приходит от публикатора уже
               вырезанным по зоне, рамка машины в нём обрезана её
               границей, и атрибутика считалась бы с обрезка.
        """
        if not self.available or img is None:
            return []

        h, w = img.shape[:2]
        if h < 120 or w < 120:
            return []

        # Зона поиска: обрезаем кадр один раз, дальше работаем с фрагментом.
        # Смещение нужно, чтобы вернуть координаты найденного номера
        # в системе исходного кадра.
        offset_x, offset_y = 0, 0
        work = img
        if zone and len(zone) >= 3:
            box = self._zone_box(zone, w, h)
            if box:
                x1, y1, x2, y2 = box
                # Слишком маленькая зона — вероятно, ошибка в разметке;
                # в этом случае ищем по всему кадру, а не отбрасываем кадр.
                if (x2 - x1) >= 40 and (y2 - y1) >= 20:
                    work = img[y1:y2, x1:x2]
                    offset_x, offset_y = x1, y1

        # Рамка машины для каждого кандидата-номера: нужна движку mm2.
        # Незаполненный словарь — машины не искали (мелкий кадр или
        # детектор не доступен), и атрибутика просто не считается.
        vehicle_of: dict[tuple[int, int, int, int],
                         tuple[int, int, int, int]] = {}
        # Грубый тип машины (sedan, bus, ...) и его уверенность —
        # только у IR-детектора: он даёт рамки машин тем же проходом,
        # что и номера.
        kind_of: dict[tuple[int, int, int, int], str] = {}
        kind_conf_of: dict[tuple[int, int, int, int], float] = {}
        if self.uses_ir_model:
            # IR-модель ищет номера на любом кадре сразу (на корпусе —
            # 599 кадров из 600), а рамки машин даёт тот же проход:
            # запроса к отдельному детектору машин не нужно.
            dets = self._ov_detections(work)
            if dets is None:
                # Модели нет или она сбойнула — работаем старым
                # морфологическим поиском.
                candidates = self._find_plate_areas(work)
            else:
                candidates = self._plate_rows(dets)
                if work.shape[1] >= self.VEHICLE_MODE_MIN_WIDTH:
                    rows = self._ir_vehicle_rows(dets, work.shape)
                    vehicle_of, kind_of, kind_conf_of = self._ir_vehicles(
                        candidates, rows)
                candidates = self._outside_osd(candidates, work.shape)
        else:
            candidates = self._model_candidates(work)
            if candidates is None:
                # Модели нет — работаем старым морфологическим поиском.
                candidates = self._find_plate_areas(work)
            else:
                # На крупном кадре номер занимает доли процента площади,
                # и модель области номера его не находит — она обучена на
                # кадрах, где номер виден крупно. Поэтому сначала находим
                # машины обычным детектором, и уже внутри каждой ищем
                # номер.
                #
                # Проверено на кадре 4К: на всём кадре модель номер не
                # находит, а на вырезанной машине — с уверенностью 0.96.
                if work.shape[1] >= self.VEHICLE_MODE_MIN_WIDTH:
                    inside = self._candidates_inside_vehicles(work)
                    if inside:
                        candidates = [c for c, _ in inside]
                        # Пару «номер → машина» храним отдельно: список
                        # кандидатов общий с морфологическим путём, где
                        # машин нет.
                        vehicle_of = dict(inside)
                candidates = self._outside_osd(candidates, work.shape)
        if not candidates:
            return []

        out: list[PlateProbe] = []
        deadline = time.perf_counter() + self.OCR_BUDGET_MS / 1000.0
        # Атрибутика машин считается после цикла, а не внутри:
        # компиляция и инференс mm2 стоят секунды и съели бы бюджет
        # OCR — поздние номера оставались бы нечитанными, хотя OCR
        # доступен. Путь зоны передаёт False: там кадр вырезан по
        # зоне, и атрибутика считалась бы с обрезанной машины.
        do_vehicle = self.make_engine == "mm2" and vehicle_attrs
        pending: list[tuple[PlateProbe, tuple[int, int, int, int]]] = []
        for (x, y, bw, bh) in candidates:
            # Бюджет проверяем между кандидатами: внутри одного кандидата
            # прерываться нельзя, иначе потеряется уже прочитанный текст.
            if time.perf_counter() >= deadline:
                logger.debug(
                    f"бюджет распознавания исчерпан, разобрано "
                    f"{len(out)} из {len(candidates)} кандидатов")
                break
            # Вырезаем с запасом: детектор номера иногда обрезает крайние
            # знаки, и OCR теряет последнюю цифру («K136TK14» вместо
            # «K136TK147»). Запас в 8% по каждой стороне возвращает рамку
            # целиком; границы кадра не выходим.
            pad_x = max(2, int(bw * self.CROP_PAD))
            pad_y = max(2, int(bh * self.CROP_PAD))
            cx1, cy1 = max(0, x - pad_x), max(0, y - pad_y)
            cx2 = min(work.shape[1], x + bw + pad_x)
            cy2 = min(work.shape[0], y + bh + pad_y)
            crop = work[cy1:cy2, cx1:cx2]
            # Сначала пробуем нейросетевой OCR: на номерах он точнее и
            # быстрее. Tesseract остаётся запасным путём — он выручает,
            # когда модель вообще не разобрала изображение.
            result = self._neural_read_text(crop, fmt)
            if result is None:
                result = self._read_text(crop, fmt)
            text, conf = result
            # После ocr3 tesseract не зовём: он в десятки раз медленнее и на
            # таких кропах чаще ошибается, чем читает верно.
            if not text and self.ocr_engine != "ocr3":
                text, conf = self._read_text(crop, fmt)
            if not text:
                continue

            # Проверка формата: отсекает OSD-меню, надписи и мусор OCR.
            if fmt is not None and not plate_format.matches_format(text, fmt):
                logger.debug(f"номер отклонён по формату: {text!r} "
                             f"(длина {len(text)})")
                continue
            if fmt is not None and plate_format.looks_like_word(text):
                logger.debug(f"номер отклонён как слово: {text!r}")
                continue

            out.append(PlateProbe(
                text=text,
                confidence=conf,
                # Координаты возвращаем в системе исходного кадра
                bbox={"x": float(x + offset_x), "y": float(y + offset_y),
                      "w": float(bw), "h": float(bh)},
                vehicle_kind=kind_of.get((x, y, bw, bh)),
                vehicle_kind_confidence=kind_conf_of.get((x, y, bw, bh)),
            ))
            if do_vehicle:
                vehicle = vehicle_of.get((x, y, bw, bh))
                if vehicle is not None:
                    pending.append((out[-1], vehicle))

        # Второй проход: атрибутика машин по собранным парам. Здесь её
        # стоимость не съедает бюджет OCR — он уже отработан.
        for probe, (vx, vy, vw, vh) in pending:
            attrs = self._read_vehicle(work[vy:vy + vh, vx:vx + vw])
            if attrs is not None:
                probe.vehicle = attrs
        return out

    @staticmethod
    def _zone_box(zone: list[dict], w: int, h: int) -> tuple[int, int, int, int] | None:
        """Превращает полигон зоны в ограничивающий прямоугольник (пиксели).

        Для поиска номера достаточно прямоугольника: номер — это вытянутая
        область, а не сложная фигура. Полигон хранится, потому что
        пользователь рисует зону мышью на кадре.
        """
        try:
            xs = [float(p["x"]) for p in zone]
            ys = [float(p["y"]) for p in zone]
        except (KeyError, TypeError, ValueError):
            return None

        x1 = max(0, int(min(xs) * w))
        y1 = max(0, int(min(ys) * h))
        x2 = min(w, int(max(xs) * w))
        y2 = min(h, int(max(ys) * h))
        if x2 <= x1 or y2 <= y1:
            return None
        return x1, y1, x2, y2

    # Минимальный размер области, которую имеет смысл отдавать в OCR.
    # Меряется в пикселях, а не в долях кадра: распознаванию важно
    # абсолютное число точек на символ, а не то, какую часть кадра занимает
    # номер. При высоте меньше ~10 пикселей Tesseract не различает символы
    # и возвращает пустую строку — такие области только тратят время.
    #
    # Ширина задана с запасом: номер, стоящий вдали, занимает немного
    # места, и жёсткий порог отсекал его вместе с шумом. Отсев мусора
    # надёжнее делает проверка формата после OCR.
    MIN_PLATE_HEIGHT = 10
    MIN_PLATE_WIDTH = 30

    # Верхняя граница площади кандидата, доля кадра.
    #
    # Было 0.5, и этого не хватило: на камере 192.168.1.106 морфология
    # сливала в один контур половину кадра (640x274 — это 36% площади),
    # этим «кандидатом» оказывались доски паллета. OCR честно читал с них
    # текст, строка совпадала с форматом номера — и в базу шли события
    # «распознан номер» на кадрах без машин. В журнале таких событий было
    # большинство: в статистике по bbox 25 событий из 40 имели ширину во
    # весь кадр.
    #
    # Номер физически не может занимать треть кадра: при высоте 20-60
    # пикселей на кадре 640x752 это доли процента, а вплотную к камере —
    # единицы процентов.
    MAX_AREA_FRACTION = 0.10

    # Верхняя граница ширины кандидата, доля кадра.
    #
    # Отдельная проверка, потому что у паллета широкий и низкий контур:
    # по площади он проходит, а по ширине — нет. Настоящий номер даже
    # вблизи не бывает во всю ширину кадра, потому что номер — деталь
    # машины, а не фон.
    MAX_WIDTH_FRACTION = 0.7

    # Пороги яркости для проверки «это похоже на номерной знак».
    #
    # Российский номер — светлая (белая) пластина с тёмными символами.
    # Наши камеры дали много ложных срабатываний на текстурах: доски
    # паллета, тёмный забор, камни, надписи камеры. На замерах по живым
    # кадрам у такого «кандидата» доля светлых пикселей 0-0.44, а доля
    # тёмных либо почти нулевая (светлая текстура), либо 0.5-0.87 (тёмный
    # фон). У настоящего номера светлый фон занимает больше половины
    # области, а на символы приходится заметная часть тёмных пикселей.
    BRIGHT_LEVEL = 180
    DARK_LEVEL = 90
    # Пороги вынесены в переменные окружения: на другом объекте освещение
    # иные (ночь, тень, грязный номер), и подгонять их пересборкой образа
    # неудобно. Значения по умолчанию подобраны по замерам на живых кадрах.
    MIN_BRIGHT_FRACTION = float(os.getenv("PLATE_MIN_BRIGHT", "0.45"))
    MIN_DARK_FRACTION = float(os.getenv("PLATE_MIN_DARK", "0.10"))

    # Порог «почти белого» для поиска самой пластины номера.
    #
    # Значение подобрано замером на кадре зоны: при 160 пластина номера
    # сливалась со светлой дорогой в один контур, при 180 она выделяется
    # отдельно (на тестовом кадре — 255×49 с долей ярких пикселей 0.74,
    # тогда как дорога и доски дают 0.10-0.39).
    PLATE_BG_LEVEL = int(os.getenv("PLATE_BG_LEVEL", "180"))

    # Нейросетевой детектор области номера, файл весов. Расширение файла
    # выбирает движок: .pt — YOLOv8 (Ultralytics, далее по коду), .xml —
    # OpenVINO IR из plate_detector_ov.py: номера и машины одним
    # проходом, пороги — в __init__.
    #
    # Морфологический поиск (градиенты + яркость) находил области, но
    # настоящий номер от текстуры не отличал: на живых кадрах «номерами»
    # становились доски паллета и забор. Модель решает эту задачу по
    # внешнему виду номера. Если файла нет, работает старый путь —
    # детектор обязан запускаться и без модели.
    MODEL_PATH = os.getenv("PLATE_DETECTOR_MODEL", "/app/models/plate_yolov8n.pt")
    # Порог уверенности модели.
    #
    # 0.35 выбран из компромисса: при 0.5 номер вдали пропускается, при
    # 0.25 появляются срабатывания на надписях камеры (проверено: модель
    # приняла дату OSD «12:09:45» за номер с уверенностью 0.60). Полосы с
    # надписями камеры дополнительно исключаются проверкой центра.
    MODEL_CONF = _env_float("PLATE_MODEL_CONF", 0.35)
    # Размер входа модели при поиске номера.
    #
    # Ultralytics по умолчанию сжимает кадр до 640 по длинной стороне, и
    # номер на кадре зоны (960 px ширины, номер ~30 px) при этом становится
    # 20 px — модель его не находит вовсе. Проверено на живой камере
    # 192.168.1.117: при 640 — 0 областей, при 960 — 0.48, при 1280 — 0.92
    # (и OCR читает текст). Поэтому по умолчанию 1280.
    #
    # Стоимость растёт не вчетверо: модель v8n на 1280 считается на карте
    # за единицы миллисекунд, а на процессоре — десятки, что для пяти
    # кадров в секунду одной камеры приемлемо.
    MODEL_IMGSZ = int(os.getenv("PLATE_DETECT_IMGSZ", "1280"))
    # С какой ширины кадр считается «кадром зоны» (крупным). Всё, что уже
    # этого, обрабатывается с imgsz=640: мелкий кадр от апскейла не выигрывает.
    MODEL_BIG_FRAME = int(os.getenv("PLATE_BIG_FRAME_WIDTH", "1024"))
    # Запас вокруг найденной области номера, доля её размера.
    #
    # По умолчанию выключен: замер на четырёх кадрах одной машины показал,
    # что с запасом 8% результат хуже (на одном кадре «K136TK157» вместо
    # «K136TK147»), а без запаса три кадра из четырёх читаются точно.
    # Настройка оставлена на случай камер, где детектор режет крайние знаки.
    CROP_PAD = _env_float("PLATE_CROP_PAD", 0.0)

    # --- Второй движок нейро-OCR: модель OCR3 (см. plate_ocr3.py) -----------
    # Включается PLATE_OCR_ENGINE=ocr3. Веса и таблица шаблонов в образ не
    # входят и кладутся в том plate_models, поэтому пути — переменными:
    # другая установка может разложить файлы иначе.
    OCR3_MODEL_PATH = os.getenv("PLATE_OCR3_MODEL",
                                "/app/models/ocr3/saved_model.xml")
    OCR3_PATTERNS_PATH = os.getenv("PLATE_OCR3_PATTERNS",
                                   "/app/models/ocr3/patterns_data.json")

    # --- Марка/модель машины движком mm2 (см. vehicle_make.py) ---------------
    # Включается PLATE_VEHICLE_MAKE=mm2. Веса (~22 МБ) и таблица пар в образ
    # не входят и кладутся в том plate_models, поэтому пути — переменными.
    MM2_MODEL_PATH = os.getenv("PLATE_MM2_MODEL",
                               "/app/models/mm2/saved_model.xml")
    MM2_IDS_PATH = os.getenv("PLATE_MM2_IDS",
                             "/app/models/mm2/model_ids.json")

    # Поиск номера внутри найденной машины.
    #
    # На кадре крупного разрешения (основной поток) номер занимает доли
    # процента площади: на 4К это ~120×32 px при кадре 3840 px, и модель
    # области номера его не видит. Машину находит обычный детектор объектов,
    # а в её кропе номер уже заметен — там модель давала уверенность 0.96.
    # У IR-детектора этот путь не используется: машины и номера он даёт
    # одним проходом, и рамки машин берутся оттуда (см. _vehicle_boxes).
    VEHICLE_MODEL_PATH = os.getenv("PLATE_VEHICLE_MODEL", "/app/yolov8n.pt")
    VEHICLE_CONF = _env_float("PLATE_VEHICLE_CONF", 0.35)
    # Классы COCO: 2 — car, 5 — bus, 7 — truck.
    VEHICLE_CLASSES = [2, 5, 7]
    # Запас вокруг рамки машины, доля её ширины.
    VEHICLE_PAD = 0.05
    # С какой ширины кадра включать этот режим.
    #
    # Меньшие кадры — это субпоток и кадры объектов: там номер либо уже
    # крупный относительно кадра, либо безнадёжно мал, и поиск машин только
    # тратил бы время.
    VEHICLE_MODE_MIN_WIDTH = int(os.getenv("PLATE_VEHICLE_MIN_WIDTH", "1200"))

    # Доля высоты кадра сверху и снизу, где номер искать не нужно.
    #
    # Камеры пишут поверх картинки дату и служебные строки: у OpenIPC дата
    # сверху, у клона Hikvision снизу — «Нет лицензии domofon». Такие
    # надписи похожи на номер по форме и ловятся как моделью, так и
    # морфологией. Номер не может быть вровень с подписью: надпись
    # рисуется у самого края кадра.
    OSD_TOP_FRACTION = float(os.getenv("PLATE_OSD_TOP", "0.10"))
    OSD_BOTTOM_FRACTION = 0.18

    def _looks_like_plate(self, crop: np.ndarray) -> bool:
        """Проверяет, что область светлая с тёмными символами.

        Дешёвая проверка по одному каналу яркости. Ставится ДО OCR: она
        отсекает текстуры, на которых Tesseract честно «читает» буквы и
        цифры, и тем самым экономит самый дорогой шаг разбора.
        """
        if crop.size == 0:
            return False
        gray = cv2.cvtColor(crop, cv2.COLOR_BGR2GRAY)
        bright = float((gray > self.BRIGHT_LEVEL).mean())
        dark = float((gray < self.DARK_LEVEL).mean())
        return bright >= self.MIN_BRIGHT_FRACTION and dark >= self.MIN_DARK_FRACTION

    # Целевая высота изображения номера перед подачей в OCR, в пикселях.
    #
    # Tesseract обучен на тексте с высотой символов около 30-40 пикселей.
    # Номер на кадре занимает 15-25 пикселей по высоте, и без увеличения
    # OCR читает его частично: «Е217НУ147» превращается в «2147».
    # Увеличение до 200 пикселей по высоте даёт несколько десятков точек
    # на символ и делает строку читаемой.
    OCR_TARGET_HEIGHT = 200

    # Верхняя граница увеличения.
    #
    # Крупный номер (например, машина вплотную к камере) не нужно
    # растягивать: это тратит память и время, а точность не растёт.
    OCR_MAX_SCALE = 10.0

    def _find_plate_areas(self, img: np.ndarray) -> list[tuple[int, int, int, int]]:
        """Ищет прямоугольные области, похожие на номерной знак.

        Номер — это вытянутый прямоугольник с высоким контрастом символов,
        поэтому смотрим на контуры после морфологической обработки.
        """
        # Нижнюю полосу с OSD-надписями исключаем до поиска контуров:
        # иначе подпись камеры становится кандидатом в номера.
        h_full = img.shape[0]
        search_h = int(h_full * (1.0 - self.OSD_BOTTOM_FRACTION))
        if search_h < 40:
            # Кадр слишком низкий: отсечение съело бы всё изображение.
            search_h = h_full
        work = img[:search_h]

        gray = cv2.cvtColor(work, cv2.COLOR_BGR2GRAY)
        # Сглаживание убирает шум, сохраняя края символов
        blur = cv2.bilateralFilter(gray, 11, 17, 17)
        # Градиент Собеля подчёркивает вертикальные границы символов
        sobel = cv2.Sobel(blur, cv2.CV_8U, 1, 0, ksize=3)
        _, thresh = cv2.threshold(sobel, 0, 255, cv2.THRESH_BINARY + cv2.THRESH_OTSU)

        # Закрытие объединяет отдельные символы в один прямоугольник
        kernel = cv2.getStructuringElement(cv2.MORPH_RECT, (17, 5))
        closed = cv2.morphologyEx(thresh, cv2.MORPH_CLOSE, kernel)
        closed = cv2.erode(closed, None, iterations=2)
        closed = cv2.dilate(closed, None, iterations=2)

        contours, _ = cv2.findContours(closed, cv2.RETR_EXTERNAL, cv2.CHAIN_APPROX_SIMPLE)

        # Второй источник кандидатов — сама светлая пластина номера.
        #
        # Поиск только по градиентам (Sobel) находил текстуры и пропускал
        # настоящие номера. Проверено на синтетическом кадре: нарисованный
        # номер 240×52 (белая пластина с чёрным текстом на дороге) в
        # контурах после Sobel не появлялся вовсе — зато появлялись доски
        # паллета и полоса дороги. Причина в том, что пластина даёт мало
        # вертикальных градиентов: контраст создают символы, а не края.
        #
        # Поэтому дополнительно ищем именно светлые области: у российского
        # номера фон почти белый, а у окружения (дорога, дерево, забор)
        # такой яркости нет.
        _, white = cv2.threshold(gray, self.PLATE_BG_LEVEL, 255, cv2.THRESH_BINARY)
        white = cv2.morphologyEx(white, cv2.MORPH_CLOSE,
                                 cv2.getStructuringElement(cv2.MORPH_RECT, (9, 3)))
        white_contours, _ = cv2.findContours(white, cv2.RETR_EXTERNAL,
                                             cv2.CHAIN_APPROX_SIMPLE)
        contours = list(contours) + list(white_contours)

        out: list[tuple[int, int, int, int]] = []
        img_area = work.shape[0] * work.shape[1]
        for c in contours:
            x, y, bw, bh = cv2.boundingRect(c)
            area = bw * bh
            # Нижняя граница площади снижена: номер вдали занимает немного
            # места, и прежний порог 0.05% отсекал его вместе с шумом.
            if area < img_area * 0.0002 or area > img_area * self.MAX_AREA_FRACTION:
                continue
            # Кандидат во всю ширину кадра — это фон (дорога, паллеты,
            # забор), а не номер. Такие области давали ложные распознавания.
            if bw > work.shape[1] * self.MAX_WIDTH_FRACTION:
                continue
            # Номерной знак — вытянутый. Границы расширены: стандартный
            # российский номер даёт около 4.7, но в перспективе, под углом
            # или при частичном перекрытии соотношение уходит и выше, и
            # ниже. Слишком узкие рамки отсекали настоящие номера, а
            # окончательное решение всё равно принимает OCR и проверка
            # формата — они отсеют мусор точнее, чем геометрия.
            ratio = bw / max(1, bh)
            if ratio < 1.2 or ratio > 8.0:
                continue

            # Проверка абсолютного размера.
            #
            # Площади в долях кадра недостаточно: на кадре зоны 154×614
            # порог 0.02% пропускал прямоугольники 10×4 пикселя — это шум
            # и мелкие пятна, а не номер. OCR по такой крохе возвращает
            # пустую строку, и в результате распознавание не находило
            # ничего, хотя кандидаты «были».
            #
            # Значения заданы по возможностям OCR: чтобы Tesseract прочитал
            # символы, номер должен занимать хотя бы пару десятков пикселей
            # по высоте. Более мелкие области отбрасываются без обработки.
            if bh < self.MIN_PLATE_HEIGHT or bw < self.MIN_PLATE_WIDTH:
                continue

            # Рамку оставляем как есть.
            #
            # Попытка добавить запас по краям «чтобы не срезать символы»
            # на практике ухудшила результат: лишний фон сбивает Tesseract,
            # и он читает одну букву вместо строки. Проверено на реальном
            # кадре — точный кроп 79×12 давал «E2147», тот же кроп с
            # запасом 12 пикселей по краям уже только «B».
            #
            # Проверка «светлая пластина с тёмными символами» идёт ДО
            # отбора крупнейших областей, а не после. Это важно: раньше
            # кандидаты сортировались по площади и брались два самых
            # крупных. На камере .106 крупнейшими оказывались доски
            # паллета, и настоящий номер — он гораздо меньше по площади —
            # не попадал в разбор вообще. Проверено на синтетическом кадре:
            # нарисованный номер 240×52 читался точно (уверенность 0.74),
            # но среди кандидатов его не было, пока не добавили этот фильтр
            # до сортировки.
            if not self._looks_like_plate(work[y:y + bh, x:x + bw]):
                continue
            out.append((x, y, bw, bh))

        # Берём самые крупные области: мелкие с большой вероятностью шум.
        # Ограничение по числу согласовано с OCR_BUDGET_MS: каждый кандидат
        # стоит до 0,6 с, а очередь кадров общая на все камеры.
        out.sort(key=lambda r: r[2] * r[3], reverse=True)
        return out[:self.MAX_CANDIDATES]

    @property
    def model_available(self) -> bool:
        """Загружен ли нейросетевой детектор номера."""
        return self._model is not None

    def _vehicle_boxes(self, img: np.ndarray) -> list[tuple[int, int, int, int]]:
        """Рамки машин на кадре в пикселях, крупные первыми.

        Отдельный метод, а не часть поиска номера, потому что нужен и там,
        где номера ищет не наш OCR: камера с NPU читает знак сама и
        присылает только текст, а атрибутику (марку, цвет, кузов) всё равно
        надо считать по рамке машины. У IR-детектора рамки машин берутся
        из его же прохода — но только пока он отвечает: до готовности
        пары xml+bin и при сбое инференса (None из _ov_detections)
        выручает запасной YOLOv8, как в пути .pt. Пустой же список —
        «модель прошла и машин не нашла»: гонять из-за него второй
        детектор незачем.
        """
        if self.uses_ir_model:
            dets = self._ov_detections(img)
            if dets is not None:
                return [box for box, _, _ in
                        self._ir_vehicle_rows(dets, img.shape)]
        if self._vehicle_model is None and not self._vehicle_model_tried:
            self._vehicle_model_tried = True
            path = self.VEHICLE_MODEL_PATH
            if os.path.exists(path):
                try:
                    from ultralytics import YOLO
                    self._vehicle_model = YOLO(path)
                except Exception as e:
                    logger.warning(f"детектор машин недоступен: {e}")
        if self._vehicle_model is None:
            return []

        try:
            res = self._vehicle_model.predict(
                img, conf=self.VEHICLE_CONF, classes=self.VEHICLE_CLASSES,
                device=self.device, verbose=False)
        except Exception as e:
            logger.debug(f"сбой поиска машин: {e}")
            return []

        out: list[tuple[int, int, int, int]] = []
        for b in res[0].boxes:
            vx1, vy1, vx2, vy2 = (int(v) for v in b.xyxy[0])
            # Небольшой запас: номер стоит у края машины, и при точной
            # обрезке по рамке часть знака может остаться за ней.
            # Марка считается по этому же кропу — обрезать машину
            # тоже незачем.
            pad = int((vx2 - vx1) * self.VEHICLE_PAD)
            vx1, vy1 = max(0, vx1 - pad), max(0, vy1 - pad)
            vx2 = min(img.shape[1], vx2 + pad)
            vy2 = min(img.shape[0], vy2 + pad)
            if img[vy1:vy2, vx1:vx2].size == 0:
                continue
            out.append((vx1, vy1, vx2 - vx1, vy2 - vy1))
        out.sort(key=lambda r: r[2] * r[3], reverse=True)
        return out

    def vehicle_attrs_for_frame(self, img: np.ndarray) -> "VehicleAttrs | None":
        """Атрибуты самой крупной машины в кадре.

        Нужно событиям, где номер прочитала камера: текст приходит её
        силами, а марка, модель, цвет и ракурс — только от модели. Считаем
        по рамке самой крупной машины: в кадре события обычно одна машина,
        а мелкие рамки — это машины на дальнем плане, и их атрибуты
        относились бы не к тому номеру.

        None означает «считать нечем или незачем»: движок mm2 выключен,
        машин в кадре нет, кроп не прочитался. Пустые атрибуты — не ошибка
        события, поэтому вызывающий их просто не добавляет.
        """
        if self.make_engine != "mm2" or img is None:
            return None
        # Дешёвая проверка формы кадра: у события бывает снимок в 160×120,
        # на котором марку не разобрать ничем.
        if img.shape[0] < 120 or img.shape[1] < 120:
            return None
        boxes = self._vehicle_boxes(img)
        if not boxes:
            return None
        x, y, w, h = boxes[0]
        return self._read_vehicle(img[y:y + h, x:x + w])

    def _candidates_inside_vehicles(
            self, img: np.ndarray
    ) -> list[tuple[tuple[int, int, int, int], tuple[int, int, int, int]]]:
        """Ищет номер внутри найденных машин.

        Нужно для крупных кадров: модель области номера рассчитана на
        изображения, где номер виден крупно, и на кадре целиком его
        пропускает. Машину же находит обычный детектор объектов, а внутри
        машины номер занимает уже заметную часть кадра.

        Возвращает пары (бокс номера, бокс машины) в координатах кадра:
        рамка машины нужна движку mm2 — марка считается по кропу
        машины.
        """
        out: list[tuple[tuple[int, int, int, int],
                        tuple[int, int, int, int]]] = []
        # Рамки машин считает отдельный метод: он же нужен событиям, где
        # номер прочитала камера (см. vehicle_attrs_for_frame).
        for (vx1, vy1, vw, vh) in self._vehicle_boxes(img):
            vehicle = img[vy1:vy1 + vh, vx1:vx1 + vw]
            vehicle_box = (vx1, vy1, vw, vh)
            for (px, py, pw, ph) in (self._model_candidates(vehicle) or []):
                out.append(((px + vx1, py + vy1, pw, ph), vehicle_box))
        return out

    def _model_candidates(
            self, img: np.ndarray) -> list[tuple[int, int, int, int]] | None:
        """Области, найденные моделью. None означает «модели нет».

        Возвращаемая координаты — в системе переданного кадра.
        """
        if self._model is None and time.monotonic() - self._model_tried_at > 60:
            self._model_tried_at = time.monotonic()
            if os.path.exists(self.MODEL_PATH):
                try:
                    from ultralytics import YOLO
                    self._model = YOLO(self.MODEL_PATH)
                    logger.info(f"детектор номеров: модель {self.MODEL_PATH}")
                except Exception as e:
                    logger.warning(f"не удалось загрузить детектор номеров: {e}")
            else:
                logger.info("файл модели номеров не найден — поиск морфологией")

        if self._model is None:
            return None

        # Размер входа зависит от кадра.
        #
        # Крупный кадр (вырезанная зона номеров, 1600 px) нужен целиком:
        # номер в нём ~85 px, и при сжатии до 640 модель его не находит.
        # Мелкий кадр (полный кадр детекции 800x448) сжимать некуда: номер
        # там 17 px, при 1280 это апскейл — картинки не прибавляется, а
        # инференс дорожает вчетверо, и общий цикл кадров всех камер
        # перестаёт успевать за потоком (очередь 512 и отброшенные кадры).
        imgsz = self.MODEL_IMGSZ if img.shape[1] > self.MODEL_BIG_FRAME else 640
        try:
            res = self._model.predict(
                img, conf=self.MODEL_CONF, imgsz=imgsz,
                device=self.device, verbose=False)
        except Exception as e:
            logger.debug(f"сбой модели номеров: {e}")
            return []

        out: list[tuple[int, int, int, int]] = []
        for b in res[0].boxes:
            x1, y1, x2, y2 = (int(v) for v in b.xyxy[0])
            if x2 > x1 and y2 > y1:
                out.append((x1, y1, x2 - x1, y2 - y1))
        return out

    # --- IR-детектор области номера (см. plate_detector_ov.py) --------------
    # Движок включается расширением файла модели: .xml вместо .pt. Держит
    # и номера, и машины — 9 меток одним прямым проходом.

    @property
    def uses_ir_model(self) -> bool:
        """Выбран ли детектор области номера в OpenVINO IR."""
        return self.MODEL_PATH.lower().endswith(".xml")

    def ov_state(self) -> dict[str, tuple[str, str]]:
        """{стадия: (устройство, пояснение)} по уже загруженным моделям."""
        out = {}
        for stage, reader in (("детектор", self._ov), ("OCR", self._ocr3),
                              ("mm2", self._mm2)):
            net = getattr(reader, "net", None)
            if net is not None:
                out[stage] = (net.device, net.note)
        return out

    def _ov_files_ready(self) -> bool:
        """Полный ли набор файлов IR-детектора: xml и парный bin.

        Ошибка импорта самого модуля приравнивается к «набор есть, но
        не грузится»: модуль лежит в образе, и ждать его самоисправления
        нечего.
        """
        try:
            from plate_detector_ov import files_complete
        except Exception:
            return True
        return files_complete(self.MODEL_PATH)

    def _load_once(self, attr: str, load):
        """Модель из attr; если её нет — грузит не чаще раза в минуту.

        Загрузка с пробой ускорителя бывает дольше минуты, поэтому грузит
        один поток, остальные пока идут запасным путём, а минута до
        повтора идёт от конца попытки.
        """
        lock = self._loading[attr]
        if getattr(self, attr) is None and lock.acquire(blocking=False):
            try:
                if getattr(self, attr) is None and \
                        time.monotonic() - getattr(self, f"{attr}_tried_at") > 60:
                    try:
                        load()
                    finally:
                        setattr(self, f"{attr}_tried_at", time.monotonic())
            finally:
                lock.release()
        return getattr(self, attr)

    def _load_ov(self) -> None:
        if self._ov_files_ready():
            try:
                from plate_detector_ov import OvDetector
                self._ov = OvDetector(self.MODEL_PATH,
                                      device=self.ov_device)
                logger.info(
                    f"детектор номеров: IR-модель {self.MODEL_PATH}")
            except Exception as e:
                logger.warning(
                    f"не удалось загрузить IR-детектор номеров: {e}")
        else:
            # Файлы докачивает фоновый поток: минуты молчания в
            # журнале лучше, чем поминутное «не найден».
            logger.debug("файлы IR-детектора номеров неполные")

    def _ov_detections(
            self, img: np.ndarray
    ) -> list[tuple[tuple[int, int, int, int], float, int]] | None:
        """Прямой проход IR-детектора. None — модели нет (морфология).

        Список — без рабочих порогов: их применяют отборы по меткам в
        зависимости от класса (номер, машина). None — и когда модель
        не грузится, и когда инференс сбойнул: это «ответа нет», а не
        «машин в кадре нет», и запасные пути (морфология номеров,
        YOLOv8 машин) обязаны включаться. Пустой список — честный
        «чистый ноль» работающей модели.
        """
        if self._load_once("_ov", self._load_ov) is None:
            return None
        try:
            return self._ov.detect(img)
        except Exception as e:
            # Раньше сбой молчал в DEBUG и приравнивался к пустому
            # кадру: детектор «находил ноль номеров», пока деградация
            # не вскрывалась по пустым событиям. Теперь это тот же
            # None, что и у отсутствующей модели, с видимым
            # предупреждением — сбой повторяется на каждом кадре, он
            # теперь не поминутный.
            now = time.monotonic()
            if now - self._ov_warn_at > 300:
                self._ov_warn_at = now
                logger.warning(
                    "сбой инференса IR-детектора номеров — до перезапуска "
                    f"работает морфология: {e}")
            else:
                logger.debug(f"сбой IR-детектора номеров: {e}")
            return None

    def _plate_rows(
            self, dets: list[tuple[tuple[int, int, int, int], float, int]]
    ) -> list[tuple[int, int, int, int]]:
        """Рамки номеров из прохода IR-детектора, выше порога."""
        # Метка 0 — номерной знак (см. plate_detector_ov.LABELS).
        return [(x, y, w, h)
                for (x, y, w, h), score, label in dets
                if label == 0 and score >= self.MODEL_CONF]

    def _ir_vehicle_rows(
            self, dets: list[tuple[tuple[int, int, int, int], float, int]],
            shape: tuple[int, ...]
    ) -> list[tuple[tuple[int, int, int, int], str, float]]:
        """Рамки машин из прохода IR-детектора, крупнейшие первыми.

        Запас и границы — как у пути YOLOv8 (см. _vehicle_boxes): кроп
        атрибутики по обрезанной рамке считался бы с чужого края.
        Оценка рамки пригодится типу кузова (vehicle_kind_confidence):
        она и есть его уверенность.
        """
        from plate_detector_ov import LABELS
        out: list[tuple[tuple[int, int, int, int], str, float]] = []
        for (x, y, w, h), score, label in dets:
            if label == 0 or score < self.VEHICLE_CONF:
                continue
            pad = int(w * self.VEHICLE_PAD)
            vx1, vy1 = max(0, x - pad), max(0, y - pad)
            vx2 = min(shape[1], x + w + pad)
            vy2 = min(shape[0], y + h + pad)
            if vx2 <= vx1 or vy2 <= vy1:
                continue
            out.append(((vx1, vy1, vx2 - vx1, vy2 - vy1),
                        LABELS[label], float(score)))
        out.sort(key=lambda r: r[0][2] * r[0][3], reverse=True)
        return out

    def _ir_vehicles(
            self, plates: list[tuple[int, int, int, int]],
            rows: list[tuple[tuple[int, int, int, int], str, float]]
    ) -> tuple[dict[tuple[int, int, int, int], tuple[int, int, int, int]],
               dict[tuple[int, int, int, int], str],
               dict[tuple[int, int, int, int], float]]:
        """Пары «номер → машина», тип кузова пары и его уверенность.

        Достаточно центра номера в рамке машины: кадр зоны вырезан по
        границе зоны, и машина в нём обрезана — рамка номера целиком
        внутрь не помещается, хотя номер именно этой машины. При
        пересечении нескольких машин выигрывает крупнейшая (rows идут
        по убыванию площади): разметки типов на корпусе нет, и отдать
        приоритет «более уверенной» рамке нет основания.
        """
        vehicle_of: dict[tuple[int, int, int, int],
                         tuple[int, int, int, int]] = {}
        kind_of: dict[tuple[int, int, int, int], str] = {}
        kind_conf_of: dict[tuple[int, int, int, int], float] = {}
        for box in plates:
            px = box[0] + box[2] / 2
            py = box[1] + box[3] / 2
            for (vx, vy, vw, vh), kind, score in rows:
                if vx <= px < vx + vw and vy <= py < vy + vh:
                    vehicle_of[box] = (vx, vy, vw, vh)
                    kind_of[box] = kind
                    kind_conf_of[box] = score
                    break
        return vehicle_of, kind_of, kind_conf_of

    def _outside_osd(
            self, candidates: list[tuple[int, int, int, int]],
            shape: tuple[int, ...]) -> list[tuple[int, int, int, int]]:
        """Кандидаты вне полос служебных надписей камеры.

        Дата в углу кадра похожа на номер и по форме, и по содержанию:
        модель области номера принимает её за номер, а морфология
        отрезает полосы заранее (см. _find_plate_areas и OSD_BOTTOM_FRACTION).
        """
        kept = [c for c in candidates if self._center_outside_osd(c, shape)]
        if len(kept) != len(candidates):
            logger.debug("область отклонена как надпись камеры: "
                         f"{len(candidates) - len(kept)}")
        return kept

    def _center_outside_osd(self, box: tuple[int, int, int, int],
                            shape: tuple[int, ...]) -> bool:
        """Центр области вне полос служебных надписей камеры."""
        h = shape[0]
        cy = box[1] + box[3] / 2
        return (h * self.OSD_TOP_FRACTION < cy
                < h * (1.0 - self.OSD_BOTTOM_FRACTION))

    def _neural_read_text(self, crop: np.ndarray,
                          fmt: PlateFormat | None) -> tuple[str, float] | None:
        """Читает номер нейросетью. None означает «модели нет».

        Модель принимает изображение номера и сама приводит его к нужному
        размеру и цветности, поэтому подготовка сводится к оттенкам серого.
        """
        # Движок «ocr3» читает кроп сам, путь ниже (cct) не выполняется.
        if self.ocr_engine == "ocr3":
            return self._ocr3_read_text(crop, fmt)
        if not self.ocr_model_name:
            return None
        if self._ocr_model is None and time.monotonic() - self._ocr_model_tried_at > 60:
            self._ocr_model_tried_at = time.monotonic()
            try:
                from fast_plate_ocr import LicensePlateRecognizer
                self._ocr_model = LicensePlateRecognizer(
                    hub_ocr_model=self.ocr_model_name, device=self.device)
                logger.info(f"OCR номеров: модель {self.ocr_model_name}")
            except Exception as e:
                logger.warning(f"OCR номеров недоступен, остаёмся на tesseract: {e}")
                # Больше не пробуем каждую минуту: без установленной
                # библиотеки или сети это только засоряет журнал.
                self.ocr_model_name = ""
                return None
        if self._ocr_model is None:
            return None

        try:
            # Формат входа задаёт сама модель: vit-модели обучены на серых
            # номерах, cct — на цветных. Раньше всегда подавался серый кадр,
            # и cct-модели падали с «Got invalid dimensions for input»
            # (ожидают три канала), то есть молча не работали вовсе.
            mode = getattr(getattr(self._ocr_model, "config", None),
                           "image_color_mode", "grayscale")
            if mode == "rgb":
                frame = crop if crop.ndim == 3 else cv2.cvtColor(
                    crop, cv2.COLOR_GRAY2BGR)
            else:
                frame = (cv2.cvtColor(crop, cv2.COLOR_BGR2GRAY)
                         if crop.ndim == 3 else crop)
            preds = self._ocr_model.run(frame, return_confidence=True)
        except Exception as e:
            logger.debug(f"сбой распознавания номера моделью: {e}")
            return None
        if not preds:
            return "", 0.0

        text = plate_format.normalize(preds[0].plate or "")
        if fmt is not None:
            text = plate_format.apply_confusions(text, fmt)
        probs = preds[0].char_probs
        conf = float(np.mean(probs)) if probs is not None and len(probs) else 0.5
        return text, conf

    def _ocr3_files_present(self) -> bool:
        """Полный ли набор файлов движка: xml, парный bin и шаблоны.

        Ошибка импорта самого модуля приравнивается к «набор есть, но
        не грузится»: модуль лежит в образе, и ждать его самоисправления
        нечего.
        """
        try:
            from plate_ocr3 import files_complete
        except Exception:
            return True
        return files_complete(self.OCR3_MODEL_PATH,
                              self.OCR3_PATTERNS_PATH)

    def _load_ocr3(self) -> None:
        try:
            from plate_ocr3 import Ocr3Reader
            self._ocr3 = Ocr3Reader(
                model_path=self.OCR3_MODEL_PATH,
                patterns_path=self.OCR3_PATTERNS_PATH,
                user_regions=self.ocr3_regions,
                threshold=self.ocr3_threshold,
                device=self.ov_device)
            logger.info("OCR номеров: движок ocr3, шаблоны регионов: "
                        f"{self.ocr3_regions or 'нет'}")
        except Exception as e:
            # Отключение до перезапуска — только для ошибки, которая
            # не самоисправится: полный набор файлов есть, но не
            # грузится, или файлов нет и качать их неоткуда.
            # Незавершённая закачка — другой случай: xml без парного
            # набора значит «качается», докачку донесёт фоновый
            # поток, и через минуту пробуем снова.
            if self._ocr3_files_present() or \
                    not os.getenv("PLATE_OCR3_MODEL_URL"):
                self._ocr3_disabled = True
                logger.warning(
                    f"OCR3 не загрузился, остаёмся на tesseract: {e}")

    def _ocr3_read_text(self, crop: np.ndarray,
                        fmt: PlateFormat | None) -> tuple[str, float] | None:
        """Читает номер моделью OCR3.

        None — движок недоступен (caller откатывается на tesseract);
        пустая строка — движок работает, номер не прочитан.
        """
        if self._ocr3_disabled:
            return None
        if self._load_once("_ocr3", self._load_ocr3) is None:
            return None
        try:
            def camera_ok(text: str) -> bool:
                # Правила камеры перебирают кандидаты вместе с
                # шаблонами движка: у камеры может быть свой шаблон и
                # длина, и лучший по движку кандидат может им не
                # соответствовать — тогда годен следующий.
                if fmt is None:
                    return True
                return plate_format.matches_format(
                    plate_format.normalize(text), fmt)

            text, conf = self._ocr3.read(crop, accept=camera_ok)
        except Exception as e:
            # Сбой одного кропа не валит разбор кадра — отдаём запасному пути.
            logger.debug(f"сбой распознавания номера движком ocr3: {e}")
            return None
        # OCR3 отдаёт строчные буквы — нормализуем. apply_confusions не нужен:
        # спорные пары взвешены на декодировании (plate_ocr3.AMBIGUOUS).
        return plate_format.normalize(text), conf

    def _mm2_files_present(self) -> bool:
        """Полный ли набор файлов mm2: xml, парный bin и таблица пар.

        Ошибка импорта самого модуля приравнивается к «набор есть, но
        не грузится»: модуль лежит в образе, и ждать его самоисправления
        нечего.
        """
        try:
            from vehicle_make import files_complete
        except Exception:
            return True
        return files_complete(self.MM2_MODEL_PATH, self.MM2_IDS_PATH)

    def _load_mm2(self) -> None:
        try:
            from vehicle_make import MakeModelReader
            self._mm2 = MakeModelReader(
                model_path=self.MM2_MODEL_PATH,
                ids_path=self.MM2_IDS_PATH,
                threshold=self.mm2_threshold,
                device=self.ov_device)
            logger.info("атрибутика машин: движок mm2, порог "
                        f"{self.mm2_threshold}")
        except Exception as e:
            # Попытка стартовала при полном наборе; за её время
            # набор мог смениться (файлы перезаписываются).
            # Повторная проверка отключает движок, только когда
            # провал стабилен и самоисправления ждать неоткуда.
            if self._mm2_files_present() or \
                    not os.getenv("PLATE_MM2_MODEL_URL"):
                self._mm2_disabled = True
                logger.warning(
                    f"mm2 не загрузился, атрибутика машин отключена: {e}")

    def _read_vehicle(self, crop: np.ndarray) -> "VehicleAttrs | None":
        """Атрибутика машины по кропу движком mm2, или None.

        None — движок не доступен, не загрузился или кроп не
        прочитался: атрибутика — необязательное дополнение, и без неё
        событие о номере остаётся событием о номере. Набор файлов
        проверяется до попытки загрузки, а не после её провала:
        фоновая закачка могла докупить остаток прямо между ними, и
        свежая проверка приняла бы исправившийся движок за сломанный.
        Отключение до перезапуска — только для действительно
        безнадёжного: полный набор, который не грузится, или
        неполный, когда докачивать неоткуда. Неполный при живой
        закачке — не ошибка: без попытки и без расхода слота повтора
        ждём довоза.
        """
        if self._mm2_disabled:
            return None
        if self._mm2 is None:
            if not self._mm2_files_present():
                # Незавершённый набор означает «качается», а не
                # «сломано». Но если докачивать неоткуда — ждать
                # нечего: отключаем, чтобы не проверять файлы в каждом
                # кадре.
                if not os.getenv("PLATE_MM2_MODEL_URL", ""):
                    self._mm2_disabled = True
                    logger.warning(
                        "mm2: файлы неполные, а PLATE_MM2_MODEL_URL не "
                        "задан — атрибутика машин отключена до перезапуска")
                return None
            if self._load_once("_mm2", self._load_mm2) is None:
                return None
        try:
            return self._mm2.read(crop)
        except Exception as e:
            logger.debug(f"сбой атрибутики движком mm2: {e}")
            return None

    def _read_text(self, crop: np.ndarray,
                   fmt: PlateFormat | None = None) -> tuple[str, float]:
        """Распознаёт текст в вырезанной области номера.

        Возвращает нормализованную строку (кириллица приведена к латинице,
        разделители убраны, спутанные символы исправлены) и уверенность.
        """
        if crop.size == 0:
            return "", 0.0

        gray = cv2.cvtColor(crop, cv2.COLOR_BGR2GRAY)

        # Увеличение — самый важный шаг подготовки кадра.
        #
        # Tesseract плохо читает мелкие символы: на реальном кадре номер
        # занимал 83×18 пикселей, и OCR возвращал обрывки вроде «2147»
        # вместо «Е217НУ147». При увеличении в 8 раз тот же кадр читается
        # верно.
        #
        # Масштаб считается по высоте символов, а не по ширине кадра:
        # важно, сколько точек приходится на знак. Прежняя формула
        # (300 / ширина) на широких кропах давала ровно 1.0 — то есть
        # увеличения не было вовсе, и номер оставался нечитаемым.
        target_height = self.OCR_TARGET_HEIGHT
        scale = target_height / max(1, gray.shape[0])
        # Ограничиваем сверху: при большом кропе увеличение съедает память,
        # не улучшая распознавание.
        scale = min(scale, self.OCR_MAX_SCALE)
        if scale > 1.0:
            gray = cv2.resize(gray, None, fx=scale, fy=scale,
                              interpolation=cv2.INTER_CUBIC)
            # Сглаживание убирает ступеньки от увеличения: для OCR важен
            # ровный штрих, а не резкие пиксельные границы.
            gray = cv2.GaussianBlur(gray, (3, 3), 0)

        # Порог по Otsu делает символы чёрными на белом — как ожидает OCR,
        # но на реальных кадрах с блеском и пересветом он съедает часть
        # символов: номер «Е217НУ147» превращался в «2147», а иногда и
        # вовсе в пустую строку.
        #
        # Поэтому пробуем несколько вариантов подготовки и берём тот, где
        # распознался наиболее правдоподобный номер. Распознавание одного
        # кадра занимает десятки миллисекунд, и перебор двух-трёх вариантов
        # дешевле, чем потеря события.
        variants: list[tuple[str, np.ndarray]] = [
            # Наиболее удачный вариант на реальных кадрах: небольшое
            # размытие сглаживает шум, не уничтожая штрихи символов.
            ("blur", cv2.GaussianBlur(gray, (3, 3), 0)),
            ("raw", gray),
        ]
        _, otsu = cv2.threshold(gray, 0, 255, cv2.THRESH_BINARY + cv2.THRESH_OTSU)
        variants.append(("otsu", otsu))

        best_text = ""
        best_conf = 0.0
        best_matched = False

        # Собираем уверенность по каждому варианту: Tesseract возвращает её
        # отдельно от текста, поэтому обход вариантов идёт в одном цикле.
        for variant_name, image in variants:
            text, conf = self._run_ocr(image, fmt)
            if not text:
                continue

            # Совпадение с шаблоном формата — самый надёжный критерий:
            # из нескольких прочтений одного кадра верное почти всегда то,
            # которое похоже на номер. Такой вариант запоминаем и сразу
            # возвращаем: дальнейший перебор уже не нужен.
            if fmt is not None and plate_format.matches_format(text, fmt):
                return text, max(conf, 0.5)

            if len(text) > len(best_text) or (
                    len(text) == len(best_text) and conf > best_conf):
                best_text, best_conf = text, conf

        if best_text:
            logger.debug(f"OCR номер (вариант без совпадения): {best_text!r}")
        return best_text, best_conf

    def _run_ocr(self, image: np.ndarray,
                 fmt: PlateFormat | None) -> tuple[str, float]:
        """Запускает Tesseract на подготовленном изображении.

        Возвращает нормализованную строку и уверенность. Выделено отдельно,
        потому что вызывается несколько раз с разной подготовкой кадра.
        """
        # --psm 6 — «единый блок текста».
        #
        # Раньше стоял --psm 7 («одна строка»), и на реальных кадрах он
        # регулярно возвращал пустую строку, хотя номер на кропе отлично
        # виден: режим одной строки срывается на рамке номерного знака и
        # на соседних надписях. В режиме блока Tesseract сам разбивает
        # изображение и читает содержимое: на том же кадре он стабильно
        # выдаёт «E217HY142».
        config = "--psm 6 -c tessedit_char_whitelist=ABCEHKMOPTXY0123456789"
        with self._ocr_slots:
            try:
                data = self._pytesseract.image_to_data(
                    image, config=config, output_type=self._pytesseract.Output.DICT)
            except Exception as e:
                logger.debug(f"сбой OCR номера: {e}")
                return "", 0.0

        # Склеиваем распознанные слова и собираем уверенность
        words = [w for w in data.get("text", []) if w and w.strip()]
        if not words:
            return "", 0.0

        confs = []
        for c in data.get("conf", []):
            try:
                val = float(c)
                if val >= 0:
                    confs.append(val / 100.0)
            except (TypeError, ValueError):
                continue

        raw = "".join(words).upper()
        # Служебные символы убираем ДО нормализации: Tesseract часто
        # добавляет к номеру дефисы и точки, из-за которых верно
        # прочитанный номер не проходил проверку формата.
        text = plate_format.normalize(plate_format.sanitize_ocr(raw))
        if not text:
            return "", 0.0

        # Исправляем символы, которые OCR путает: «О824ОО724» превращается
        # в «082400724». Без этого буквы «O» на месте цифр не совпадают с
        # шаблоном, и верно прочитанный номер отбрасывается как мусор.
        text = plate_format.apply_confusions(text, fmt)

        # Отрезаем лишнее, что OCR приклеил к номеру.
        #
        # В режиме --psm 6 читается весь блок изображения, поэтому к номеру
        # добавляются соседние надписи и элементы рамки: на реальном кадре
        # приходило «4E217HY142» вместо «E217HY142». Проверка формата такие
        # строки отвергала, и верно прочитанный номер терялся.
        text = plate_format.trim_to_format(text, fmt)

        # Уверенность пересчитываем: tesseract может отдать нули даже для
        # верно прочитанного текста, тогда оценка идёт по структуре строки.
        confidence = plate_format.clean_confidence(confs, text, fmt)
        return text, confidence
