"""AI Detector — YOLOv8 + NATS. Subscribes cameras.*.frame, publishes cameras.*.detection."""

import os, json, time, uuid, asyncio, signal, sys, logging, threading, base64
import urllib.request
from collections import deque

# Сколько последних кадров помним на камеру.
#
# Четыре — примерно полсекунды-секунда съёмки при обычной частоте кадров.
# Держать больше незачем: машина за это время не успевает уехать из кадра,
# а память растёт быстро — JPEG кадра 1080p занимает сотни килобайт, и на
# парк из 27 камер четыре кадра — это десятки мегабайт.
RECENT_FRAMES = 4

# Насколько старым может быть соседний кадр, чтобы его ещё можно было
# использовать для уточнения атрибутов.
#
# Полторы секунды — это про запас: бэкенд присылает снимок события сразу
# после чтения номера, то есть кадры в буфере относятся к той же машине.
# А вот старый кадр опасен: машина на 40 км/ч за полторы секунды уезжает
# на 17 метров и из кадра уходит, а на её месте оказывается другая —
# и её марка попала бы в чужое событие о номере. Пусть лучше атрибутов
# не будет, чем они будут от другой машины.
ATTR_FRAME_MAX_AGE = 1.5

# Сколько соседних кадров пробовать, когда марку машины не удалось прочитать
# по снимку события. Каждый кадр — отдельный прогон детектора машин и mm2,
# то есть доли секунды процессора; два — компромисс между шансом на удачный
# ракурс и временем ответа (бэкенд ждёт 8 секунд).
ATTR_EXTRA_FRAMES = 2

# Телеметрия ultralytics выключается ДО импорта библиотеки: признак ONLINE она
# вычисляет один раз при загрузке модуля, и позже его уже не пересчитать.
#
# Почему это обязательно. Библиотека отправляет события об использовании
# в Google Analytics (www.google-analytics.com/mp/collect) и проверяет
# обновления. На сервере, который стоит в сети без интернета, это лишние
# попытки соединений, а с интернетом — утечка данных о работе системы
# наружу. На нашем стенде выяснилось и третье: соединения не закрываются
# и копятся — 986 открытых сокетов к Google заняли лимит дескрипторов
# (1024), после чего отказало чтение звука с камер.
os.environ.setdefault("YOLO_OFFLINE", "true")

from concurrent.futures import ThreadPoolExecutor

import cv2, numpy as np
from ultralytics import YOLO
from ultralytics.trackers.byte_tracker import BYTETracker
from ultralytics.utils import IterableSimpleNamespace, yaml_load
from ultralytics.utils.checks import check_yaml
from nats.aio.client import Client as NATS
from nats.aio.errors import ErrTimeout

from detection_config import (
    DetectionConfigStore,
    EpisodeTracker,
    LineCrossingTracker,
    bbox_bottom_center,
    bbox_center,
)
from recognition import (FaceRecognizer, PlateRecognizer, face_det_size,
                         face_probe_quality, plate_ocr_engine,
                         available_ocr_models, available_plate_detectors)
from plate_format import PlateFormat
from plate_zone import has_plate_zone, zone_box
from abandoned import AbandonedTracker, abandoned_classes
from plate_confirm import PlateConfirm
from audio_pipeline import AudioPipeline
from voice_embedding import VoiceEmbedder, decode_audio, voice_registry_enabled
from speech_pipeline import SpeechPipeline
from speaker import SpeakerEmbedder, audio_metrics
from speed import VEHICLE_CLASSES, SpeedEstimator
from embeddings import crop_with_padding
from attributes import dominant_color, dominant_colors_by_parts
from snapshot_verify import (in_ignore_zone, keeps_object, pick_focus,
                             to_fraction)
import snapshot_best
import snapshot_card
import snapshot_faces
# Классы событий от движков распознавания лежат в detection_config: этот
# модуль импортируют и детектор, и тесты без загрузки тяжёлых моделей.
from detection_config import RECOGNITION_CLASSES
from detection_engines import (
    cuda_info,
    load_engines,
    onnx_device,
    report_runtime,
    resolve_device as resolve_engine_device,
)

# Уровень задаётся переменной AI_LOG_LEVEL: при разборе «почему номер не
# распознался» нужны отладочные строки (какой кадр отброшен и почему), а в
# обычной работе они только забивают журнал.
logging.basicConfig(
    level=os.getenv("AI_LOG_LEVEL", "INFO").upper(),
    format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger("ai-detector")


def resolve_device(requested: str) -> str:
    """Проверяет доступность GPU и возвращает фактическое устройство ('0' или 'cpu')."""
    if requested in ("cpu", "CPU"):
        return "cpu"
    try:
        import torch
        if torch.cuda.is_available():
            name = torch.cuda.get_device_name(0)
            cap = torch.cuda.get_device_capability(0)
            total = torch.cuda.get_device_properties(0).total_memory / 1024**3
            logger.info(f"CUDA доступна: {name} sm_{cap[0]}{cap[1]}, {total:.1f} ГБ, "
                        f"torch {torch.__version__}, CUDA runtime {torch.version.cuda}")
            return "0"
        logger.warning("torch.cuda.is_available() == False — падаю на CPU")
    except ImportError:
        logger.warning("torch не установлен — падаю на CPU")
    return "cpu"


class AIDetector:
    def __init__(self, model_path="yolov8n.pt", device="cpu", conf=0.4, iou=0.5,
                 track=True):
        self.conf, self.iou = conf, iou
        self.track_enabled = track
        self.device = resolve_device(device)
        self.model_path = model_path
        # FP16 на видеокарте — выключен по умолчанию, и это результат замера.
        #
        # Теория обещает вдвое больше FLOPS (18,7 против 9,3 TFLOPS на P100),
        # но на нашей сети выигрыша нет: замер 05.12.2026 на кадрах субпотока
        # 704×576 дал 24,7 мс в FP32 и 25,9 мс в FP16 — в пределах шума, а
        # чистая сеть на пакете из одного кадра оказалась даже медленнее
        # (11,3 против 13,1 мс). Причина в том, что yolov8n слишком мала: карта
        # не загружается, и всё упирается в накладные расходы, а не в арифметику.
        # Флаг оставлен: на крупных моделях и других картах выигрыш возможен,
        # но проверять его нужно замером (ai-detector/bench.py), а не ожиданием.
        #
        # resolve_device возвращает номер карты ("0"), а не "cuda:0", поэтому
        # проверяем «это не процессор», а не префикс строки: иначе флаг молча
        # не включался бы на видеокарте.
        self.half = (os.getenv("AI_HALF", "0").strip().lower() in ("1", "true", "yes")
                     and str(self.device).lower() not in ("cpu", "mps"))
        logger.info(f"Загружаю {model_path} на устройстве '{self.device}'"
                    f"{' (FP16)' if self.half else ' (FP32)'}...")
        self.model = YOLO(model_path)
        # Прогреваем модель на целевом устройстве, чтобы первая детекция не тормозила
        self.model(np.zeros((640, 640, 3), dtype=np.uint8), device=self.device,
                   half=self.half, verbose=False)
        # Трекер держим свой, по экземпляру на камеру.
        #
        # Раньше трекер жил внутри predictor ultralytics, и перед каждым
        # вызовом model.track мы подставляли набор нужной камеры. С пакетной
        # обработкой так нельзя: один вызов модели обрабатывает кадры разных
        # камер сразу, а трекер ведёт объекты по последовательным кадрам ОДНОЙ
        # камеры. Поэтому трекер теперь наш: BYTETracker на камеру, обновляем
        # его теми же вызовами, что делает ultralytics внутри
        # (tracker.update(boxes, img)).
        #
        # Заодно ушла хрупкость прежней схемы: подмена predictor.trackers
        # зависела от внутренних атрибутов ultralytics и однажды уже привела
        # к тому, что track_id не заполнялся вообще.
        self.trackers_by_cam: dict[str, BYTETracker] = {}
        self.last_shape: dict[str, tuple[int, int]] = {}
        self._lock = threading.Lock()

        # Декодирование JPEG — чистый CPU и ~3,4 мс на кадр субпотока
        # (замер 05.12.2026). В пакете эти кадры независимы, а cv2 отпускает
        # GIL, поэтому декодируем их параллельно: при пакете из 8 кадров
        # четыре потока снимают с кадра больше 2 мс.
        self._decode_pool = ThreadPoolExecutor(max_workers=4,
                                               thread_name_prefix="decode")

        self._tracker_args = None
        if self.track_enabled:
            cfg_path = os.path.join(os.path.dirname(os.path.abspath(__file__)),
                                    "bytetrack_nvr.yaml")
            self._tracker_args = IterableSimpleNamespace(**yaml_load(check_yaml(cfg_path)))

        logger.info(f"Модель готова ({len(self.model.names)} классов) на '{self.device}'")

    def decode(self, image_bytes):
        """Декодирует JPEG кадра в numpy-картинку (None, если кадр битый)."""
        # .copy() обязателен: np.frombuffer отдаёт read-only буфер,
        # а cv2.imdecode в OpenCV 4.11 требует writable.
        nparr = np.frombuffer(image_bytes, np.uint8).copy()
        return cv2.imdecode(nparr, cv2.IMREAD_COLOR)

    def detect(self, image_bytes, camera_id, frame_ts):
        """Возвращает (события, кадр для снапшота) по одному кадру."""
        img = self.decode(image_bytes)
        if img is None:
            return [], None

        with self._lock:
            results = self._predict([img], camera_id)
        if results is None:
            return [], img
        return self._events(camera_id, img, results[0], frame_ts), img

    def detect_batch(self, items):
        """Детекция пакета кадров ОДНИМ вызовом модели.

        items — список (camera_id, image_bytes, frame_ts). Возвращает список
        (события, кадр) в том же порядке.

        Пакет — главный резерв производительности на карте: при пакете из 8
        кадров сеть тратит 1,9 мс на кадр против 11,3 мс при пакете из
        одного (замер на P100, yolov8n, 05.12.2026). Кадры при этом берутся
        от РАЗНЫХ камер — они независимы, и это ровно то, что нужно.

        Трекинг остаётся поштучным: трекер ведёт объекты по последовательным
        кадрам одной камеры, поэтому после пакетного инференса каждый трекер
        обновляется своим кадром (см. _track).
        """
        if len(items) > 2:
            # Порядок сохраняется: map возвращает результаты в порядке items.
            decoded = list(self._decode_pool.map(
                lambda it: (it[0], it[2], self.decode(it[1])), items))
        else:
            decoded = [(cid, ts, self.decode(data)) for cid, data, ts in items]
        imgs = [img for _, _, img in decoded if img is not None]
        if not imgs:
            return [([], None) for _ in decoded]

        with self._lock:
            # Один корректный вызов модели на весь пакет: ultralytics сам
            # склеивает картинки в батч (LoadPilAndNumpy отдаёт список как
            # одну партию). Камера в _predict нужна только для сброса трекера
            # при ошибке — при пакете сбрасываем всех участников.
            results = self._predict(imgs, None)

        if results is None:
            return [([], img) for _, _, img in decoded]

        out = []
        k = 0
        for cid, ts, img in decoded:
            if img is None or k >= len(results):
                out.append(([], img))
                continue
            out.append((self._events(cid, img, results[k], ts), img))
            k += 1
        return out

    def _predict(self, imgs, camera_id):
        """Инференс без трекинга; пакет картинок за один вызов модели."""
        try:
            return self.model.predict(imgs, conf=self.conf, iou=self.iou,
                                      device=self.device, half=self.half,
                                      verbose=False)
        except Exception as e:
            where = camera_id[:8] if camera_id else "пакет"
            logger.warning(f"[{where}] ошибка инференса: {e}")
            if camera_id:
                self.trackers_by_cam.pop(camera_id, None)
                self.last_shape.pop(camera_id, None)
            return None

    def _tracker_for(self, camera_id, img):
        """Трекер камеры; при смене размера кадра начинаем заново."""
        shape = img.shape[:2]
        if self.last_shape.get(camera_id) != shape:
            # Трекер привязан к размеру кадра: оптический поток сравнивает
            # пирамиды соседних кадров одного размера.
            self.trackers_by_cam.pop(camera_id, None)
            self.last_shape[camera_id] = shape
        tracker = self.trackers_by_cam.get(camera_id)
        if tracker is None:
            tracker = BYTETracker(args=self._tracker_args, frame_rate=30)
            self.trackers_by_cam[camera_id] = tracker
        return tracker

    def _events(self, camera_id, img, result, frame_ts):
        """Превращает результат детекции в события, ведя трек камеры."""
        boxes = getattr(result, "boxes", None)
        tracked = False
        if boxes is not None and len(boxes) > 0 and self.track_enabled:
            try:
                tracks = self._tracker_for(camera_id, img).update(
                    boxes.cpu().numpy(), img)
            except Exception as e:
                # Трекер может сломаться на битом кадре — сбрасываем его
                # состояние для этой камеры и продолжаем без идентификаторов.
                logger.warning(f"[{camera_id[:8]}] сбой трекинга, сбрасываю: {e}")
                self.trackers_by_cam.pop(camera_id, None)
                self.last_shape.pop(camera_id, None)
                tracks = None
            # Строка трека: [x1, y1, x2, y2, track_id, score, cls] — порядок
            # из STrack.result. Рамки берём из трека, а не из детекций: у
            # подтверждённых треков они сглажены фильтром Калмана, и по ним
            # линия пересечения считается устойчивее.
            if tracks is not None and len(tracks) > 0:
                boxes = tracks
                tracked = True
        if boxes is None:
            return []

        # Приводим оба источника к одному виду: (x1, y1, x2, y2, track_id,
        # уверенность, класс). Иначе пришлось бы держать две ветки разбора
        # (строки numpy от трекера и объекты Boxes от модели), и они уже
        # расходились: Boxes при итерации отдаёт Box с рамкой формы (1, 4), а
        # не плоский вектор.
        if tracked:
            rows = [(float(b[0]), float(b[1]), float(b[2]), float(b[3]),
                     int(b[4]), float(b[5]), int(b[6])) for b in boxes]
        else:
            rows = [(float(x1), float(y1), float(x2), float(y2), None,
                     float(c), int(k))
                    for (x1, y1, x2, y2), c, k
                    in zip(boxes.xyxy.tolist(), boxes.conf.tolist(),
                           boxes.cls.tolist())]

        events = []
        for x1, y1, x2, y2, tid, conf, cls_id in rows:
            cls_name = self.model.names.get(cls_id, f"class_{cls_id}")
            events.append({"camera_id": camera_id, "timestamp": frame_ts,
                           "object_class": cls_name, "confidence": round(conf, 4),
                           "bbox": {"x": x1, "y": y1, "w": x2 - x1, "h": y2 - y1},
                           "track_id": tid})
        return events

    def encode_jpeg(self, img, quality: int = 80) -> bytes | None:
        """Кодирует кадр в JPEG для снапшота события."""
        if img is None:
            return None
        ok, buf = cv2.imencode(".jpg", img, [int(cv2.IMWRITE_JPEG_QUALITY), quality])
        return buf.tobytes() if ok else None

    def snapshot_has_object(self, jpeg_bytes: bytes, expected: list[dict]) -> bool:
        """Есть ли на снимке события объект, из которого оно записано.

        Возвращает True, если объект того же класса есть на снимке где угодно:
        положение не сравниваем (см. ниже).

        Снимок приходит из основного потока отдельным запросом и через
        секунды после кадра детекции — за это время машина успевает уехать,
        и в событие попадал пустой кадр. Проверяем повторной детекцией по
        самому снимку: без этого «кадр есть, объекта нет» неотличимо от
        годного снимка.

        Почему без сравнения места. Основной и субпоток камеры часто имеют
        разное соотношение сторон и угол обзора, поэтому доли кадра у одного
        и того же объекта разные. Проверка по положению валила годные снимки
        на ровном месте, и событие получало кадр субпотока вместо полного.
        Нам достаточно ответа «объект этого класса на снимке есть»: событие
        записано из-за него, и пустой кадр — единственное, что нельзя
        показывать.

        Инференс идёт БЕЗ трекера: обычный `detect` подменил бы состояние
        трекера камеры размером снимка (другое разрешение), и пересечение
        линии перестало бы считаться. Проверка — отдельный, разовый вызов.

        True возвращается и при сбое проверки (битый JPEG, ошибка модели):
        отбросить годный снимок из-за проблем самой проверки хуже, чем
        оставить его непроверенным.
        """
        if not expected:
            return True
        found = self.snapshot_objects(jpeg_bytes)
        if found is None:
            # Сбой проверки не повод терять снимок.
            return True
        return keeps_object(expected, found, ignore_position=True)

    def snapshot_objects(self, jpeg_bytes: bytes) -> list[dict] | None:
        """Объекты, найденные на самом снимке события (доли кадра).

        Возвращает None, если проверка не удалась (битый JPEG, сбой модели).
        Нужен не только ответ «есть ли объект», но и его рамка: между кадром
        детекции и снимком проходит секунда-другая, и рамка из кадра детекции
        на снимке оказывается мимо человека или машины.
        """
        try:
            # .copy() по той же причине, что и в detect: np.frombuffer отдаёт
            # read-only буфер, а cv2.imdecode в OpenCV 4.11 требует writable.
            nparr = np.frombuffer(jpeg_bytes, np.uint8).copy()
            img = cv2.imdecode(nparr, cv2.IMREAD_COLOR)
        except Exception:
            return None
        if img is None:
            return None

        h, w = img.shape[:2]
        if h <= 0 or w <= 0:
            return None

        # Тот же замок, что и у detect: predictor модели общий на все камеры.
        with self._lock:
            try:
                # Порог ниже обычного: на снимке 1920 px, уменьшенном моделью
                # до 640, объект мельче, чем на кадре субпотока, и с рабочим
                # порогом мог бы не найтись. Ложное срабатывание здесь дешевле
                # пропуска: пропуск отбросил бы годный снимок.
                results = self.model.predict(
                    img, conf=max(0.1, self.conf * 0.5), iou=self.iou,
                    device=self.device, half=self.half, verbose=False)
            except Exception as e:
                logger.warning(f"проверка снимка события не удалась: {e}")
                return None

        found = []
        if results and results[0].boxes:
            boxes = results[0].boxes
            for i in range(len(boxes)):
                cls_id = int(boxes.cls[i].item())
                name = self.model.names.get(cls_id, f"class_{cls_id}")
                x1, y1, x2, y2 = boxes.xyxy[i].tolist()
                found.append({
                    "object_class": name,
                    "bbox": {"x": x1 / w, "y": y1 / h,
                             "w": (x2 - x1) / w, "h": (y2 - y1) / h},
                })
        return found

def build_plate_format(cfg) -> PlateFormat:
    """Собирает правила проверки номера из настроек камеры.

    Формат задаётся на камеру: у разных въездов могут быть разные страны,
    а на тестовой камере фильтр иногда нужно отключить совсем.

    Пустой шаблон означает «проверять только длину». Если и длины не заданы,
    проверка вырождается в «непустая строка», поэтому дополнительно
    отсекаем слова-надписи (см. looks_like_word в plate_format).
    """
    return PlateFormat(
        min_length=getattr(cfg, "plate_min_length", 8) or 1,
        max_length=getattr(cfg, "plate_max_length", 12) or 20,
        pattern=getattr(cfg, "plate_pattern", "") or "",
    )


# Сколько кадров зоны подряд должен продержаться один и тот же номер.
#
# Значение 2 — компромисс: машина видна в зоне 1-3 секунды, а кадры идут
# 2,5 раза в секунду, то есть настоящий номер успевает подтвердиться с
# запасом. Одиночные срабатывания на текстурах не проходят.
PLATE_CONFIRM_FRAMES = int(os.getenv("PLATE_CONFIRM_FRAMES", "2"))

# Сколько решений по объектам кадра отдавать в журнал за один проход.
#
# Ограничение нужно, чтобы канал решений не превратился во второй поток
# кадров: на шумной камере модель находит десятки рамок, и без предела
# сообщения стали бы больше самих кадров. Отказы идут первыми — они и есть
# то, ради чего журнал нужен.
MAX_DECISIONS_PER_FRAME = int(os.getenv("DECISIONS_PER_FRAME", "12"))

# Голоса по камерам: похожие чтения складываются в группы, см.
# plate_confirm.py. Группа хранит лучшее чтение и требует увидеть
# номер в нескольких кадрах ПОДРЯД — так отбрасываются одиночные
# срабатывания на текстурах.
plate_confirm = PlateConfirm(confirm_frames=PLATE_CONFIRM_FRAMES)


def face_shot_objects(snapshot_b64, probes, face_rec):
    """Объекты карточки для лиц события — по самому снимку.

    Возвращает список по зондам: готовые объекты для snapshot_card.compose
    либо None — тогда карточка строится прежним путём (по объектам,
    найденным на снимке, то есть по человеку).

    Почему не рамка из кадра детекции. Она приходит из субпотока
    (704×576), а снимок — кадр основного потока: у потоков разное
    соотношение сторон и угол обзора, и доли кадра не переносятся.
    31.12.2026 на «домофоне» рамка «лицо» висела на заборе рядом с
    человеком. Лицо ищется заново на снимке тем же детектором, из
    найденных берётся то, чей вектор ближе всего к вектору события.
    """
    probes = list(probes or [])
    if not probes:
        return []
    none = [None] * len(probes)
    if not snapshot_b64 or face_rec is None:
        return none
    try:
        raw = base64.b64decode(snapshot_b64)
    except Exception:
        return none
    faces = snapshot_faces.faces_on_snapshot(raw, face_rec)
    if not faces:
        return none

    idx = snapshot_faces.match_faces(
        [getattr(p, "embedding", None) for p in probes], faces)
    out = []
    for fi in idx:
        if fi is None:
            out.append(None)
            continue
        # Все лица снимка: совпавшее — фокусное (по нему и вырез), остальные
        # — для обстановки: видно, что человек был не один.
        out.append([
            {"bbox": face["bbox"],
             "label": snapshot_card.object_label("face"),
             "focus": i == fi}
            for i, face in enumerate(faces)
        ])
    return out


def card_snapshot(snapshot_b64, objects, lines, frame_size=None):
    """Снимок события с карточкой: рамки, увеличенный вырез, подписи.

    Оформление — надстройка: кадр не разобрался или упал шрифт — остаётся
    исходный снимок. Событие важнее красоты.
    """
    if not snapshot_b64:
        return None
    try:
        out = snapshot_card.compose(
            base64.b64decode(snapshot_b64),
            frame_size=frame_size,
            objects=objects,
            lines=lines,
        )
        if out:
            return base64.b64encode(out).decode("ascii")
    except Exception as e:
        logger.debug(f"карточка снимка: {e}")
    return snapshot_b64


def ensure_plate_model() -> None:
    """Скачивает веса детектора номеров, если их ещё нет.

    Модель нужна, чтобы отличать номер от текстуры: морфологический поиск
    принимал доски паллета и забор за номерной знак, а настоящий номер
    находил редко. Файл лежит в томе и переживает пересборку образа.
    Сети может не быть — тогда детектор просто работает без модели, и
    запуск из-за этого падать не должен.
    """
    # IR-модель детектора (.xml) качает свой модуль: два файла, повторы
    # и сверка sha256 не умещаются в один urlretrieve. Импорт внутри
    # функции, как у mm2: тесты не должны тянуть openvino.
    path = os.getenv("PLATE_DETECTOR_MODEL", "/app/models/plate_yolov8n.pt")
    if path.lower().endswith(".xml"):
        # Ссылка на .pt — настройка старой установки, дотянувшая до
        # IR-дефолта апгрейдом. IR-закачка дописывает имена файлов к
        # базовому URL, и прямая ссылка на чекпоинт означала бы
        # вечные 404 и морфологию: молчать об этом нельзя.
        old_url = os.getenv("PLATE_MODEL_URL", "")
        if old_url.lower().endswith(".pt"):
            logger.warning(
                "PLATE_MODEL_URL указывает на .pt-файл, а детектор "
                "выбран IR (.xml): паре xml+bin нужен базовый URL "
                "релиза (например, https://github.com/OpenIPC/models/"
                "releases/download/plate-yolox-multi), не прямая "
                "ссылка на чекпоинт — уберите устаревший override "
                "или верните .pt в AI_PLATE_DETECTOR_MODEL")
            return
        import plate_detector_ov

        plate_detector_ov.ensure_model()
        return
    url = os.getenv("PLATE_MODEL_URL", "")
    if not url or os.path.exists(path):
        return
    try:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        urllib.request.urlretrieve(url, path)
        logger.info(f"веса детектора номеров загружены: {path}")
    except Exception as e:
        logger.warning(f"не удалось скачать веса детектора номеров: {e}")


class DeferredModel:
    """Модель, которая загружается в фоне и подключается по готовности.

    Зачем так. Загрузка весов распознавания лиц занимает сотни мегабайт и идёт
    из интернета: на медленном канале это десятки минут, а в сети без интернета
    — бесконечное ожидание. При обычной загрузке (в конструкторе) этот
    ожидание останавливает ВСЁ: детекция объектов к моделям лиц отношения не
    имеет, но стартует после них и ждёт их вместе с ними. Наблюдали живьём:
    поднятый контейнер пять минут не давал ни одного события, потому что
    качал веса лиц.

    Поэтому загрузка уходит в отдельный поток, а конвейер работает сразу.
    Лица просто не распознаются до тех пор, пока модель не будет готова.
    """

    def __init__(self, factory):
        self._factory = factory
        self._model = None
        self._loaded = False

    def start(self):
        threading.Thread(target=self._load, daemon=True,
                         name="model-loader").start()

    def _load(self):
        try:
            self._model = self._factory()
        except Exception as e:
            logger.warning(f"модель не загружена: {e}")
        finally:
            self._loaded = True

    def get(self):
        """Готовая модель или None, если она ещё грузится (или не загрузилась)."""
        return self._model

    @property
    def loaded(self) -> bool:
        return self._loaded


def load_embedder(device):
    """Создаёт и загружает модель поиска по смыслу.

    Отдельная функция — чтобы открыть импорт внутри DeferredModel: без
    установленной библиотеки контейнер должен подняться и работать без
    поиска по картинкам, а не падать при старте.

    Модель выбирается переменными окружения: у разных установок разное
    железо, и менять код ради смены весов неправильно. Векторы разных
    моделей в базе не смешиваются — они подписаны именем модели.
    """
    from embeddings import ClipEmbedder

    model_name = os.getenv("EMBED_MODEL", "ViT-B-32")
    pretrained = os.getenv("EMBED_PRETRAINED", "laion2b_s34b_b79k")
    embedder = ClipEmbedder(model_name=model_name, pretrained=pretrained, device=device)
    embedder.load()
    return embedder


def start_backfill_when_ready(holder, db_url: str):
    """Ждёт готовности модели и запускает досчёт векторов по старым событиям.

    Векторы появляются только у новых событий, а архив за прошлые дни
    остался бы без них — и поиск по смыслу не нашёл бы ничего. Досчёт
    идёт порциями и завершается сам, когда необработанных событий нет.
    """
    deadline = time.time() + 300
    while time.time() < deadline and holder.get() is None:
        time.sleep(2)

    embedder = holder.get()
    if embedder is None or not db_url:
        return

    from embedding_backfill import run_backfill, run_color_backfill, run_vector_upgrade

    try:
        # Сначала переносим уже посчитанные векторы в pgvector: иначе поиск
        # по старой части архива шёл бы без индекса и только по памяти.
        run_vector_upgrade(db_url)
        run_backfill(db_url, embedder, embedder.label,
                     limit=int(os.getenv("EMBED_BACKFILL_LIMIT", "2000")))
        # Цвет объектов в старых событиях: без него поиск «красная машина»
        # не нашёл бы ничего, хотя снимки на диске лежат.
        run_color_backfill(db_url, limit=int(os.getenv("COLOR_BACKFILL_LIMIT", "2000")))
    except Exception as e:  # noqa: BLE001 — досчёт не должен ронять детектор
        logger.warning(f"досчёт не удался: {e}")


async def main():
    nats_url = os.getenv("NATS_URL", "nats://localhost:4222")
    db_url = os.getenv("DATABASE_URL", "")
    model_path = os.getenv("MODEL_PATH", "yolov8n.pt")
    device = os.getenv("DEVICE", "cpu")
    conf = float(os.getenv("CONFIDENCE", "0.4"))
    track = os.getenv("TRACK", "true").strip().lower() not in ("0", "false", "no", "off")
    # Отправлять ли JPEG кадра вместе с событием (бэкенд сохранит его как снимок).
    send_snapshot = os.getenv("SEND_SNAPSHOT", "true").strip().lower() not in ("0", "false", "no", "off")
    # Распознавание лиц и номеров. По умолчанию включено: если модель
    # недоступна, модуль сам себя отключит с предупреждением.
    enable_faces = os.getenv("ENABLE_FACE_RECOGNITION", "true").strip().lower() not in ("0", "false", "no", "off")
    enable_plates = os.getenv("ENABLE_PLATE_RECOGNITION", "true").strip().lower() not in ("0", "false", "no", "off")
    plate_region = os.getenv("PLATE_REGION", "ru")
    # Детекция звука (YAMNet). Модель небольшая, но требует ai-edge-litert;
    # при его отсутствии конвейер сам отключится с предупреждением.
    enable_audio = os.getenv("ENABLE_AUDIO_DETECTION", "true").strip().lower() not in ("0", "false", "no", "off")
    # Адрес медиасервера для приёма звука. go2rtc работает в host-сети,
    # поэтому из bridge-контейнера он виден только по адресу хоста; пароль
    # в адресе нужен потому, что go2rtc не требует его только с localhost.
    # Переменная окружения называется GO2RTC_RTSP; имя прежнего параметра
    # (MEDIAMTX_RTSP) больше не читается.
    go2rtc_host = os.getenv("GO2RTC_RTSP", "viewer:viewer@host.docker.internal:8554")

    # Движки видеоаналитики: настройки страницы «Детекция» важнее значений
    # установки. Переменные окружения остаются запасным вариантом — ими
    # работает установка, где настройки ещё не сохраняли, и работа продолжается,
    # если база при старте недоступна.
    engines = load_engines(db_url)
    cuda_ok, cuda_name = cuda_info()
    objects_device, objects_note = resolve_engine_device(engines.objects_device, cuda_ok)
    faces_device, faces_note = resolve_engine_device(engines.faces_device, cuda_ok)
    plates_device, plates_note = resolve_engine_device(engines.plates_device, cuda_ok)
    # Что выйдет на самом деле для моделей onnxruntime (лица и OCR номеров):
    # их провайдер свой, и CUDA в нём появляется только со сборкой onnxruntime-gpu.
    faces_real, faces_real_note = onnx_device(faces_device)
    # Распознавание номеров — две стадии в разных рантаймах: детектор
    # — torch с YOLOv8 (.pt) или OpenVINO (IR, .xml), OCR —
    # OpenVINO (ocr3), onnxruntime (fast-plate-ocr) или tesseract.
    # Общего устройства у них нет, поэтому отчёт внизу (report_runtime)
    # собирает устройство каждой стадии отдельно и не выдаёт наличие
    # CUDA за доказательство, что какая-то из них считает на карте.

    if engines.source == "настройки сервера":
        model_path = engines.model_path or model_path
        conf = engines.confidence
        track = engines.tracking
        enable_faces = engines.faces_enabled
        enable_plates = engines.plates_enabled
        plate_region = engines.plate_region
        enable_audio = engines.audio_enabled
        # Сколько кадров подряд номер должен продержаться до события.
        # Настройка со страницы «Детекция» раньше до конвейера не доходила
        # (разбирался только interval), и оператор мог ставить любое число —
        # работало всегда значение PLATE_CONFIRM_FRAMES.
        plate_confirm.confirm_frames = max(1, engines.plates_confirm_frames)

    # Объекты — основа остальных движков: лицо ищется у человека, номер —
    # у машины, и без детекции объектов эти движки работать не могут.
    # Поэтому выключенные объекты выключают и их, а причина уходит в отчёт.
    objects_enabled = engines.enabled and engines.objects_enabled
    if not objects_enabled and (enable_faces or enable_plates):
        logger.warning(
            "детекция объектов выключена — лица и номера работать не будут"
        )
        enable_faces = False
        enable_plates = False

    logger.info(
        f"Движки: объекты={objects_enabled}({objects_device}), лица={enable_faces}({faces_device}), "
        f"номера={enable_plates}({plates_device}), звук={enable_audio}; источник: {engines.source}"
    )

    # Детектор объектов поднимаем только когда он включён: веса занимают
    # память (в том числе видеопамять), и грузить их ради выключенного
    # движка незачем. При выключенном детекторе конвейер кадров не стартует.
    detector = None
    if objects_enabled:
        detector = AIDetector(model_path=model_path, device=objects_device, conf=conf, track=track)
    else:
        logger.info("детекция объектов выключена в настройках")

    # Распознавание лиц и номеров. Модели тяжёлые, поэтому грузятся один раз,
    # но не при старте: пока они грузятся, конвейер уже работает (см.
    # DeferredModel — иначе скачивание весов блокировало всю детекцию).
    face_holder = DeferredModel(
        lambda: FaceRecognizer(device=faces_device, det_size=face_det_size())
    ) if enable_faces else None
    plate_holder = DeferredModel(lambda: PlateRecognizer(
        region=plate_region, device=plates_device,
        ocr_engine=engines.plate_ocr_engine,
        detector_model=engines.plate_detector_model,
        ov_device=engines.plates_device,
    )) if enable_plates else None

    # CLIP для поиска по архиву «по смыслу»: кадр события и текстовый
    # запрос попадают в одно векторное пространство.
    #
    # Модель грузится в фоне и не мешает детекции. Если она не поднялась
    # (нет библиотеки, нет интернета для весов), события сохраняются как
    # раньше — без вектора, а поиск по смыслу честно сообщает, что модель
    # недоступна.
    enable_embeddings = os.getenv("ENABLE_EMBEDDINGS", "true").strip().lower() \
        not in ("0", "false", "no", "off")
    embedder_holder = None
    if enable_embeddings:
        embed_device = None if objects_device == "cpu" else objects_device
        embedder_holder = DeferredModel(lambda: load_embedder(embed_device))    # Веса детектора номеров качаем в фоне: без них детектор работает
    # морфологией, и это не должно задерживать приём кадров.
    if enable_plates:
        threading.Thread(target=ensure_plate_model, daemon=True).start()
        # Файлы OCR3 (~8 МБ) качает движок ocr3 — он теперь базовый
        # (см. plate_ocr_engine); явный выбор другого движка закачку
        # отключает: контейнеру без ocr3 эти файлы не нужны.
        if plate_ocr_engine() == "ocr3":
            # Закачка с повторами живёт в plate_ocr3, вместе с
            # контрактом файлов движка; импорт не нужен установкам
            # без движка.
            from plate_ocr3 import ensure_ocr3_model
            threading.Thread(target=ensure_ocr3_model,
                             daemon=True).start()
        # Файлы mm2 (~22 МБ веса и таблица пар) — только при включённом
        # движке марки: остальным контейнерам они не нужны. Импорт —
        # под страховкой: слом vehicle_make не должен забирать с
        # собой весь номерной стек, атрибутика — необязательное
        # дополнение.
        if os.getenv("PLATE_VEHICLE_MAKE", "") == "mm2":
            try:
                from vehicle_make import ensure_mm2_model
                threading.Thread(target=ensure_mm2_model,
                                 daemon=True).start()
            except Exception as e:
                logger.warning(f"mm2-закачка не стартовала, "
                               f"атрибутика машин недоступна: {e}")
    for holder in (face_holder, plate_holder, embedder_holder):
        if holder is not None:
            holder.start()

    # Досчёт векторов по событиям, записанным до включения поиска по смыслу.
    # В отдельном потоке: он читает снимки с диска и считает CLIP, и держать
    # на этом старт детекции нельзя.
    if embedder_holder is not None and os.getenv("EMBED_BACKFILL", "true").strip().lower() \
            not in ("0", "false", "no", "off"):
        threading.Thread(target=start_backfill_when_ready,
                         args=(embedder_holder, db_url), daemon=True,
                         name="embedding-backfill").start()
    # Настройки детекции читаем из БД — без них непонятно, что и где искать.
    config_store = None
    if db_url:
        config_store = DetectionConfigStore(db_url)
        try:
            config_store._maybe_reload()
        except Exception as e:
            logger.warning(f"настройки детекции недоступны при старте: {e}")
    else:
        logger.warning("DATABASE_URL не задан — фильтрация по настройкам отключена")

    crossings = LineCrossingTracker()
    # Скорость машин по двум рубежам (см. speed.py). Состояние — по треку
    # на камеру: без него нельзя связать пересечение первого рубежа со
    # вторым.
    speeds = SpeedEstimator()
    # Эпизоды: пока объект в кадре, повторных событий не пишем — иначе одна
    # машина у подъезда дает десятки записей за вечер (см. EpisodeTracker).
    episodes = EpisodeTracker(float(os.getenv("EPISODE_GAP_SEC", "60")))
    # Забытые и пропавшие предметы: считаются по неподвижности предмета без
    # человека рядом (см. abandoned.py). Состояние живёт в памяти — после
    # перезапуска предмет, который уже лежит в кадре, отсчитывается заново.
    abandoned_tracker = AbandonedTracker()
    # Время последнего предупреждения «линия не считается» по камерам
    line_warn_at: dict[str, float] = {}
    # Последний кадр основного потока по камере.
    #
    # Нужен для снимков событий: распознавание номеров идёт по вырезанной
    # зоне, и снимок из неё — обрезок, по которому не видно ни машины, ни
    # обстановки. Полный кадр идёт с частотой в секунду, поэтому берём
    # последний доступный.
    last_frame: dict[str, np.ndarray] = {}

    nc = NATS()
    # Переподключение без ограничения попыток.
    #
    # Брокер перезапускается штатно: при обновлении стека, при правке его
    # конфигурации. По умолчанию nats-py сдаётся через 60 попыток (около
    # двух минут), и дальше детектор живёт с закрытым соединением: подписки
    # на кадры и на распознавание речи исчезают, а снаружи это выглядит как
    # «детекция встала» без единой ошибки в журнале. Ждать брокер можно
    # сколько угодно — без него работать всё равно не с чем.
    await nc.connect(
        nats_url,
        max_reconnect_attempts=-1,
        reconnect_time_wait=2,
    )
    logger.info(f"Connected to NATS at {nats_url}")

    sub = await nc.subscribe("cameras.*.frame")
    logger.info("Subscribed to cameras.*.frame")

    # Снимки событий из основного потока «по запросу».
    #
    # Кадры детекции идут из субпотока (704×576) — так дешевле, но снимок
    # из такого кадра мыльный. Поэтому на время события кадр основного
    # потока запрашивается у публикатора: он берёт один кадр 1920 px и
    # присылает его в теме cameras.<id>.snapshot. Постоянной нагрузки нет —
    # кадр берётся только тогда, когда событие уже случилось.
    snapshot_waiters: dict[str, asyncio.Future] = {}
    snapshot_from_publisher = os.getenv("SNAPSHOT_FROM_PUBLISHER", "1").strip().lower() \
        not in ("0", "false", "no", "off")
    snapshot_timeout = float(os.getenv("SNAPSHOT_TIMEOUT", "6"))
    # Сколько снимков основного потока брать на одно событие и из них выбирать
    # самый резкий. Снимок делается через ~секунду после кадра детекции, и
    # движущийся объект на нём часто смазан: замер по записи 21.12.2026 показал,
    # что резкость области машины между соседними кадрами отличается в 2–5 раз
    # (60–4600 по дисперсии лапласиана). Несколько HTTP-снимков подряд на
    # OpenIPC занимают 0,05–0,2 с каждый, поэтому выбор почти бесплатен.
    snapshot_shots = max(1, int(os.getenv("SNAPSHOT_SHOTS", "3")))
    # Бюджет времени на выбор, сек. У части камер HTTP-снимок занимает до
    # секунды: лучше один кадр вовремя, чем три и опоздание событию.
    snapshot_best_budget = float(os.getenv("SNAPSHOT_BEST_BUDGET", "1.2"))
    # Проверять ли снимок события на наличие объекта. Умолчание — проверять:
    # без этого в события попадали кадры, где объект уже ушёл. Флаг нужен,
    # чтобы отключить лишний инференс на слабом процессоре без правки кода.
    snapshot_verify = os.getenv("SNAPSHOT_VERIFY", "1").strip().lower() \
        not in ("0", "false", "no", "off")

    async def handle_snapshot(msg):
        """Отдаёт ожидающему адресату полученный снимок."""
        try:
            data = json.loads(msg.data.decode("utf-8"))
        except Exception:
            return
        req_id = str(data.get("req_id") or "")
        fut = snapshot_waiters.get(req_id)
        if fut is not None and not fut.done():
            # jpeg == None означает, что кадр получить не удалось: это не
            # ошибка, а повод взять кадр детекции — он уже есть под рукой.
            fut.set_result(data.get("jpeg") or None)

    snapshot_sub = await nc.subscribe("cameras.*.snapshot", cb=handle_snapshot)
    logger.info("Subscribed to cameras.*.snapshot")

    # Запросы «дай вектор для текста» от бэкенда.
    #
    # Поиск по смыслу разделён по ответственности: текст в вектор переводит
    # тот, у кого есть модель (детектор), а поиск по базе делает бэкенд —
    # у него есть права доступа и фильтры камер. Поэтому здесь только
    # преобразование запроса в вектор.
    async def handle_embed_text(msg):
        embedder = embedder_holder.get() if embedder_holder else None
        if embedder is None:
            await msg.respond(json.dumps(
                {"error": "embedding model is not ready"}).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            text = str(payload.get("text") or "")
        except Exception:
            text = msg.data.decode("utf-8", errors="ignore")

        if not text.strip():
            await msg.respond(json.dumps({"error": "empty query"}).encode())
            return

        # Счёт в отдельном потоке: на процессоре вектор текста считается
        # десятки миллисекунд, но цикл кадров на это время стоять не должен.
        vector = await asyncio.get_running_loop().run_in_executor(
            None, embedder.embed_text, text)
        if vector is None:
            await msg.respond(json.dumps(
                {"error": "failed to embed query"}).encode())
            return

        # scale/bias нужны бэкенду, чтобы перевести косинус в вероятность:
        # у SigLIP шкала косинуса не такая, как у CLIP, и общий порог для
        # них не работает.
        scale, bias = embedder.logit_params()
        await msg.respond(json.dumps({
            "model": embedder.label,
            "dim": len(vector),
            "vector": vector,
            "scale": scale,
            "bias": bias,
        }).encode())

    await nc.subscribe("ai.embed.text", cb=handle_embed_text)
    logger.info("Subscribed to ai.embed.text")

    async def handle_face_embed(msg):
        """Считает вектор лица по снимку, присланному бэкендом.

        Нужно, чтобы назвать лицо задним числом: событие в архиве есть,
        а вектора в базе нет. Снимок события — это весь кадр, поэтому
        берём самое крупное лицо: оператор называет того, кого видно.
        """
        recognizer = face_holder.get() if face_holder is not None else None
        if recognizer is None or not getattr(recognizer, "available", False):
            await msg.respond(json.dumps(
                {"error": "face recognition is not ready"}).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("image") or "")
        except Exception:
            await msg.respond(json.dumps({"error": "bad request"}).encode())
            return

        if not raw:
            await msg.respond(json.dumps({"found": False}).encode())
            return

        # Декодирование и прогон модели — в отдельном потоке: цикл кадров
        # стоять на этом не должен.
        def work():
            nparr = np.frombuffer(raw, np.uint8).copy()
            img = cv2.imdecode(nparr, cv2.IMREAD_COLOR)
            if img is None:
                return None, b""
            probes = recognizer.detect(img)
            if not probes:
                return None, b""
            # Самое крупное лицо: на общем кадре мелкие — фон.
            probe = max(probes, key=lambda p: p.bbox["w"] * p.bbox["h"])
            # Кроп с запасом — эталонный снимок в справочнике вместо
            # кадра целиком: на кадре с камеры лица бывает 20–100 пикселей.
            return probe, recognizer.crop_face(img, probe)

        probe, crop = await asyncio.get_running_loop().run_in_executor(None, work)
        if probe is None:
            await msg.respond(json.dumps({"found": False}).encode())
            return
        await msg.respond(json.dumps({
            "found": True,
            "dim": len(probe.embedding),
            "vector": probe.embedding,
            # JPEG лица с запасом в base64; пустая строка — не вырезалось
            # (старый ответ без кропа тоже допустим — там поля нет).
            "crop": base64.b64encode(crop).decode("ascii") if crop else "",
        }).encode())

    await nc.subscribe("ai.face.embed", cb=handle_face_embed)
    logger.info("Subscribed to ai.face.embed")

    async def handle_face_analyze(msg):
        """Анализ присланного кадра: все лица с качеством и векторами.

        Отличаем «лица нет» от «модель не готова»: первый случай — пустой
        список при available=true, второй — отдельный ответ с error.
        Слияние превращает сбой модели в тихую пустую комнату, которую
        вызывающий сервис не может отличить от отсутствия человека.
        """
        recognizer = face_holder.get() if face_holder is not None else None
        if recognizer is None or not getattr(recognizer, "available", False):
            await msg.respond(json.dumps({
                "available": False, "faces": [],
                "error": "face recognition is not ready",
            }).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("image") or "")
        except Exception:
            await msg.respond(json.dumps({
                "available": True, "faces": [], "error": "bad request",
            }).encode())
            return
        if not raw:
            await msg.respond(json.dumps({
                "available": True, "faces": [], "error": "empty image",
            }).encode())
            return

        def work():
            nparr = np.frombuffer(raw, np.uint8).copy()
            img = cv2.imdecode(nparr, cv2.IMREAD_COLOR)
            if img is None:
                return None
            # strict: сбой модели обязан стать ошибкой, а не пустым списком
            # лиц. Иначе вызывающий сервис запишет «никого нет» навсегда.
            try:
                probes = recognizer.detect(img, strict=True)
            except Exception as e:
                return {"error": f"face inference failed: {e}"}
            out = []
            for probe in probes:
                b = probe.bbox
                x1, y1 = int(b["x"]), int(b["y"])
                x2, y2 = int(b["x"] + b["w"]), int(b["y"] + b["h"])
                blur, brightness = face_probe_quality(img, b)
                out.append({
                    "embedding": probe.embedding,
                    "bbox": [x1, y1, x2, y2],
                    "det_score": probe.det_score,
                    "face_size": min(int(b["w"]), int(b["h"])),
                    "blur_score": blur,
                    "brightness": brightness,
                })
            return out

        faces = await asyncio.get_running_loop().run_in_executor(None, work)
        if isinstance(faces, dict):
            await msg.respond(json.dumps({
                "available": True, "faces": [], "error": faces["error"],
            }).encode())
            return
        if faces is None:
            await msg.respond(json.dumps({
                "available": True, "faces": [], "error": "bad image",
            }).encode())
            return
        await msg.respond(json.dumps({
            "available": True, "faces": faces,
        }).encode())

    await nc.subscribe("ai.face.analyze", cb=handle_face_analyze)
    logger.info("Subscribed to ai.face.analyze")

    # Последние кадры камер — для уточнения атрибутов машины по нескольким
    # кадрам. Наполняется в handle_frame, читается в handle_vehicle_attrs:
    # кадры уже пришли по шине и лежат в памяти, поэтому дополнительные
    # попытки не стоят ни запроса к камере, ни ожидания потока.
    recent_frames: dict[str, deque[tuple[float, bytes]]] = {}

    async def handle_vehicle_attrs(msg):
        """Атрибуты машины по снимку события, присланному бэкендом.

        Зачем. На части камер номер читает сама камера (NPU на борту), и
        событие приходит в журнал готовым текстом без картинки-разбора.
        Марка, модель, кузов, цвет и ракурс при этом не считаются вовсе —
        а оператору нужен именно текст в описании, чтобы искать в архиве
        «белая камри». Здесь по снимку события находим самую крупную машину
        и считаем её атрибуты тем же движком mm2, что и на серверном пути.

        Текст номера не пересчитываем: он уже есть от камеры, и второй OCR
        мог бы дать другой вариант того же знака.
        """
        responder = plate_holder.get() if plate_holder is not None else None
        if responder is None:
            await msg.respond(json.dumps(
                {"error": "plate recognition is not ready"}).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("image") or "")
            camera_id = str(payload.get("camera_id") or "")
        except Exception:
            await msg.respond(json.dumps({"error": "bad request"}).encode())
            return

        if not raw:
            await msg.respond(json.dumps({"found": False}).encode())
            return

        from vehicle_make import better_vehicle

        # Декодирование и инференс — в отдельном потоке: общий цикл кадров
        # стоять на этом не должен.
        def work(candidates: list[bytes]):
            attrs = None
            for data in candidates:
                nparr = np.frombuffer(data, np.uint8).copy()
                img = cv2.imdecode(nparr, cv2.IMREAD_COLOR)
                if img is None:
                    continue
                found = responder.vehicle_attrs_for_frame(img)
                if better_vehicle(attrs, found):
                    attrs = found
                # Марка найдена — дальше смотреть незачем: остальные
                # признаки этого же кадра согласованы с ней, а лишний
                # инференс занимает процессор у общего цикла кадров.
                if attrs is not None and attrs.make:
                    break
            return attrs

        # Порядок кадров: сначала снимок события (он уже есть), затем
        # последние кадры камеры от новых к старым. Марку модель читает
        # неустойчиво, и на соседнем кадре машина бывает ровнее — именно
        # ради этого случая кадры и копятся (см. handle_frame).
        candidates = [raw]
        if camera_id:
            recent = recent_frames.get(camera_id)
            if recent:
                # Только свежие кадры: см. ATTR_FRAME_MAX_AGE.
                limit = time.time() - ATTR_FRAME_MAX_AGE
                fresh = [data for (ts, data) in list(recent)[::-1][:ATTR_EXTRA_FRAMES]
                         if ts >= limit]
                candidates += fresh

        attrs = await asyncio.get_running_loop().run_in_executor(
            None, work, candidates)
        if len(candidates) > 1:
            # В журнал по отладке: видно, помог ли соседний кадр и сколько
            # попыток на него ушло. Без этой строки «марка не определилась»
            # неотличимо от «соседние кадры вообще не смотрели».
            logger.debug(
                f"атрибуты машины: камера {camera_id[:8]}, кадров просмотрено "
                f"{len(candidates)}, "
                f"марка {'есть' if attrs and attrs.make else 'не найдена'}")
        if attrs is None:
            await msg.respond(json.dumps({"found": False}).encode())
            return
        await msg.respond(json.dumps({
            "found": True,
            "attributes": attrs.metadata(),
        }).encode())

    await nc.subscribe("ai.vehicle.attrs", cb=handle_vehicle_attrs)
    logger.info("Subscribed to ai.vehicle.attrs")

    # Распознавание речи из голосовых сообщений.
    #
    # Нужно Telegram-боту: оператор наговаривает вопрос («что происходит на
    # камере у калитки»), бот отправляет ему звук сюда и получает текст.
    # Модель живёт в детекторе по той же причине, что и остальные: здесь
    # уже есть torch, видеокарта и кэш моделей.
    asr = None
    if os.getenv("ENABLE_ASR", "true").strip().lower() not in ("0", "false", "no", "off"):
        from asr import SpeechRecognizer
        asr = SpeechRecognizer(
            model_name=os.getenv("ASR_MODEL", "small"),
            device=os.getenv("ASR_DEVICE", "auto"),
            compute_type=os.getenv("ASR_COMPUTE", "auto"),
            language=os.getenv("ASR_LANGUAGE", "ru"),
            cache_dir=os.getenv("ASR_CACHE_DIR", "/app/models/whisper"),
        )
        # Загрузка в фоне: первый старт читает веса с диска и не должен
        # задерживать приём кадров.
        threading.Thread(target=asr.load, daemon=True).start()

    # Голосовые отпечатки (кто сказал): модель CAM++ через sherpa-onnx.
    # Нужна и конвейеру речи (имя говорящего у фразы), и запросу «загрузили
    # эталонный звук → вектор» (ai.speaker.embed), поэтому создаётся здесь,
    # а не только при включённом распознавании речи. Выключается отдельно —
    # на слабом процессоре модель можно не грузить.
    speaker_embedder = None
    if os.getenv("ENABLE_SPEAKER_PRINTS", "true").strip().lower() \
            not in ("0", "false", "no", "off"):
        speaker_embedder = SpeakerEmbedder()
        threading.Thread(target=speaker_embedder.load, daemon=True).start()

    async def handle_speaker_embed(msg):
        """Звук в любом формате (ogg, mp3, wav) → вектор говорящего.

        Нужен, чтобы записать эталон голоса из загруженного файла, а не
        только из уже случившейся фразы: файл декодируется ffmpeg'ом, вектор
        считает та же модель, что и на фразах с камер.
        """
        if speaker_embedder is None:
            await msg.respond(json.dumps(
                {"error": "speaker prints are disabled"}).encode())
            return
        if not speaker_embedder.available:
            await msg.respond(json.dumps({
                "error": "speaker model is not ready",
                "detail": speaker_embedder.error or "",
            }, ensure_ascii=False).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("audio") or "")
        except Exception:
            await msg.respond(json.dumps({"error": "bad request"}).encode())
            return
        if not raw:
            await msg.respond(json.dumps({"error": "empty audio"}).encode())
            return

        def work():
            from asr import decode_to_pcm

            pcm, dur = decode_to_pcm(raw)
            # Метрики считаются по тем же сэмплам, что уходят в модель:
            # backend по ним решает, годится ли запись в эталоны.
            return dur, speaker_embedder.embed(pcm), audio_metrics(pcm)

        try:
            duration, vector, metrics = await asyncio.get_running_loop().run_in_executor(None, work)
        except Exception as e:
            logger.warning(f"не удалось посчитать отпечаток голоса: {e}")
            await msg.respond(json.dumps(
                {"error": str(e)}, ensure_ascii=False).encode())
            return

        if not vector:
            await msg.respond(json.dumps({
                "error": "запись слишком короткая для отпечатка голоса",
                "duration": duration,
            }, ensure_ascii=False).encode())
            return

        await msg.respond(json.dumps({
            "embedding": vector,
            "duration": duration,
            "duration_sec": metrics["duration_sec"],
            "peak": metrics["peak"],
            "rms": metrics["rms"],
            "clip_frac": metrics["clip_frac"],
            "model": speaker_embedder.label,
        }, ensure_ascii=False).encode())

    await nc.subscribe("ai.speaker.embed", cb=handle_speaker_embed)
    logger.info("Subscribed to ai.speaker.embed")

    async def handle_asr(msg):
        """Голосовое сообщение → текст."""
        if asr is None:
            await msg.respond(json.dumps(
                {"error": "speech recognition is disabled"}).encode())
            return
        if not asr.available:
            await msg.respond(json.dumps({
                "error": "speech recognition is not ready",
                "detail": asr.error or "",
            }, ensure_ascii=False).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("audio") or "")
            language = str(payload.get("language") or "") or None
        except Exception:
            await msg.respond(json.dumps({"error": "bad request"}).encode())
            return

        if not raw:
            await msg.respond(json.dumps(
                {"error": "empty audio"}).encode())
            return

        # Декодирование и прогон модели — в отдельном потоке: цикл кадров
        # стоять на этом не должен.
        try:
            result = await asyncio.get_running_loop().run_in_executor(
                None, asr.transcribe, raw, language)
        except Exception as e:
            logger.warning(f"не удалось распознать речь: {e}")
            await msg.respond(json.dumps(
                {"error": str(e)}, ensure_ascii=False).encode())
            return

        result["model"] = asr.label
        await msg.respond(json.dumps(result, ensure_ascii=False).encode())

    await nc.subscribe("ai.asr.transcribe", cb=handle_asr)
    logger.info("Subscribed to ai.asr.transcribe")

    # Синтез речи: ответ системы голосом в Telegram.
    #
    # Модель живёт здесь по той же причине, что и распознавание: torch,
    # видеокарта и кэш моделей уже есть. Голоса офлайновые (Silero), чтобы
    # установка в закрытой сети не зависела от внешнего сервиса озвучки.
    tts = None
    if os.getenv("ENABLE_TTS", "true").strip().lower() not in ("0", "false", "no", "off"):
        from tts import SpeechSynthesizer
        tts = SpeechSynthesizer(
            language=os.getenv("TTS_LANGUAGE", "ru"),
            speaker=os.getenv("TTS_SPEAKER", "v4_ru"),
            voice=os.getenv("TTS_VOICE", "aidar"),
            sample_rate=int(os.getenv("TTS_SAMPLE_RATE", "48000")),
            cache_dir=os.getenv("TTS_CACHE_DIR", "/app/models/torch"),
        )
        threading.Thread(target=tts.load, daemon=True).start()

    async def handle_tts(msg):
        """Текст → голосовое (OGG/Opus)."""
        if tts is None:
            await msg.respond(json.dumps(
                {"error": "speech synthesis is disabled"}).encode())
            return
        if not tts.available:
            await msg.respond(json.dumps({
                "error": "speech synthesis is not ready",
                "detail": tts.error or "",
            }, ensure_ascii=False).encode())
            return

        try:
            payload = json.loads(msg.data.decode("utf-8"))
            text = str(payload.get("text") or "")
            voice = str(payload.get("voice") or "") or None
        except Exception:
            await msg.respond(json.dumps({"error": "bad request"}).encode())
            return

        if not text.strip():
            await msg.respond(json.dumps({"error": "empty text"}).encode())
            return

        # Синтез блокирующий: цикл кадров на нём стоять не должен.
        try:
            audio, duration = await asyncio.get_running_loop().run_in_executor(
                None, tts.synthesize, text, voice)
        except Exception as e:
            logger.warning(f"не удалось озвучить ответ: {e}")
            await msg.respond(json.dumps(
                {"error": str(e)}, ensure_ascii=False).encode())
            return

        await msg.respond(json.dumps({
            "audio": base64.b64encode(audio).decode(),
            "format": "ogg",
            "duration": round(duration, 2),
            "model": tts.label,
        }, ensure_ascii=False).encode())

    await nc.subscribe("ai.tts.speak", cb=handle_tts)
    logger.info("Subscribed to ai.tts.speak")

    # Голосовой эмбеддинг картотеки: тот же CAMPPlus, что был в speaker-id.
    #
    # Модель живёт здесь, потому что вектор нужен и API картотеки (приёмка
    # сэмплов, идентификация уттеранса), и аудио-конвейеру (непрерывная
    # идентификация речи). Отдельный сервис означал бы второй экземпляр
    # модели на видеокарте и сетевой хоп на каждый фрагмент.
    # Глобальный выключатель: та же переменная, что и у backend. Выключено --
    # модель не грузится вовсе, и детектор ведёт себя как апстрим.
    voice_enabled = voice_registry_enabled()
    voice_embedder = VoiceEmbedder() if voice_enabled else None
    if voice_embedder is not None:
        threading.Thread(target=voice_embedder.load, daemon=True).start()

    async def handle_voice_embed(msg):
        """Звук -> вектор 512. Ошибка модели не маскируется пустым вектором."""
        if voice_embedder is None or not voice_embedder.available:
            error = ("voice registry is disabled" if voice_embedder is None
                     else (voice_embedder.error or "голосовая модель не готова"))
            await msg.respond(json.dumps({
                "available": False, "error": error,
            }, ensure_ascii=False).encode())
            return
        try:
            payload = json.loads(msg.data.decode("utf-8"))
            raw = base64.b64decode(payload.get("audio") or "")
            pcm16 = bool(payload.get("pcm16"))
            rate = int(payload.get("sample_rate") or 16000)
        except Exception:
            await msg.respond(json.dumps({
                "available": True, "error": "bad request",
            }, ensure_ascii=False).encode())
            return
        if not raw:
            await msg.respond(json.dumps({
                "available": True, "error": "empty audio",
            }, ensure_ascii=False).encode())
            return

        def work():
            if pcm16:
                pcm = np.frombuffer(raw, dtype=np.int16)
                fs = rate
            else:
                pcm, fs = decode_audio(raw)
            vector = voice_embedder.embed_pcm16(pcm, fs)
            # Качество меряем на том же PCM, из которого посчитан вектор:
            # приёмка сэмплов отбрасывает тихие и клипованные записи, и
            # бэкенду нужны честные числа, а не оценка по длине файла.
            level = pcm.astype(np.float32)
            duration = len(level) / float(fs)
            peak = int(np.max(np.abs(level))) if len(level) else 0
            rms = float(np.sqrt(np.mean(level.astype(np.float64) ** 2))) if len(level) else 0.0
            clip = float(np.mean(np.abs(level) >= 32700)) if len(level) else 0.0
            return vector, duration, peak, rms, clip

        try:
            vector, duration, peak, rms, clip = await asyncio.get_running_loop().run_in_executor(None, work)
        except Exception as e:
            logger.warning(f"не удалось посчитать голосовой вектор: {e}")
            await msg.respond(json.dumps({
                "available": True, "error": str(e),
            }, ensure_ascii=False).encode())
            return
        await msg.respond(json.dumps({
            "available": True,
            "vector": [round(float(x), 6) for x in vector],
            "dim": int(len(vector)),
            "duration_sec": round(duration, 3),
            "peak": peak,
            "rms": round(rms, 1),
            "clip_frac": round(clip, 4),
        }).encode())

    await nc.subscribe("ai.voice.embed", cb=handle_voice_embed)
    logger.info("Subscribed to ai.voice.embed")

    # Сколько событий одновременно ждут снимок. Публикатор отдаёт не больше
    # нескольких снимков сразу, поэтому ждущие задачи ограничиваем: иначе
    # всплеск событий наплодил бы сотни задач, каждая со своим таймаутом.
    snapshot_jobs = asyncio.Semaphore(int(os.getenv("SNAPSHOT_JOBS", "8")))

    async def request_snapshot(camera_id: str, timeout: float | None = None) -> str | None:
        """Просит у публикатора снимок основного потока (base64 JPEG).

        None — публикатор недоступен, ответ не пришёл вовремя или кадр не
        снялся. Вызывающий код в этом случае берёт кадр своей детекции:
        событие должно сохраниться даже без качественного снимка.
        """
        if not snapshot_from_publisher:
            return None
        req_id = uuid.uuid4().hex
        fut = asyncio.get_running_loop().create_future()
        snapshot_waiters[req_id] = fut
        try:
            await nc.publish(
                f"cameras.{camera_id}.snapshot_req",
                json.dumps({"camera_id": camera_id, "req_id": req_id}).encode(),
            )
            return await asyncio.wait_for(fut, timeout or snapshot_timeout)
        except Exception:
            return None
        finally:
            snapshot_waiters.pop(req_id, None)

    async def request_snapshots(camera_id: str) -> list[str]:
        """Несколько снимков основного потока подряд (base64 JPEG).

        Зачем не один. Снимок берётся не в тот же миг, когда был кадр детекции,
        а через ~секунду (пакетная детекция, запрос к камере), и машина за это
        время успевает смазаться. Соседний кадр через 0.1–0.2 с часто резче
        предыдущего, поэтому берём несколько и потом выбираем лучший.
        """
        shots: list[str] = []
        started = time.monotonic()
        for i in range(snapshot_shots):
            budget_left = snapshot_best_budget - (time.monotonic() - started)
            if i > 0 and budget_left <= 0.2:
                break
            # Первый снимок ждём сколько даёт общий таймаут: именно он раньше
            # всех доходит до события. Последующие — только пока есть бюджет.
            wait = snapshot_timeout if i == 0 else max(0.3, min(snapshot_timeout, budget_left))
            shot = await request_snapshot(camera_id, wait)
            if not shot:
                # Публикатор не ответил или кадра нет: следующие попытки ничего
                # не изменят, а только задержат публикацию события.
                break
            shots.append(shot)
        return shots

    async def choose_snapshot(camera_id: str, shots: list[str],
                              expected: list[dict],
                              zones=()) -> tuple[str | None, list[dict]]:
        """Самый резкий снимок среди тех, где объект ещё в кадре.

        Проверка идёт по КАЖДОМУ кадру серии, а не по одному: снимок делается
        через ~секунду после кадра детекции, и на части серии машина уже
        уехала. Раньше (с одним снимком) провал проверки сразу означал откат на
        кадр субпотока 704×576 — из-за этого 16% снимков за неделю были из
        субпотока. С серией достаточно, чтобы объект был хотя бы на одном
        кадре, и из таких выбирается самый чёткий.

        zones — чёрные зоны камеры: объект в них нашим событием не является,
        и подтверждать им снимок нельзя. Без этого события «машина» получали
        снимок с припаркованной машиной в зоне игнорирования: она есть на
        кадре, значит объект «нашёлся».
        """
        started = time.monotonic()
        total = len(shots)
        # Объекты, найденные на каждом кадре серии: по ним же строится
        # карточка события — рамка тогда лежит ровно на объекте.
        found_for: dict[str, list[dict]] = {}
        if snapshot_verify and detector is not None and expected:
            left: list[str] = []
            # Кадры, где объект нашёлся НА СВОЁМ месте (по рамке), а не просто
            # «где-то есть объект того же класса»: вторая проверка пропускала
            # снимок, где наша машина уже уехала, а в кадре осталась чужая —
            # припаркованная в чёрной зоне.
            at_place: list[str] = []
            for shot in shots:
                found = None
                try:
                    raw = base64.b64decode(shot)
                    found = await asyncio.to_thread(detector.snapshot_objects, raw)
                except Exception:
                    # Сбой проверки не повод терять снимок.
                    found = None
                if found is None:
                    keep = True
                else:
                    # Объекты в чёрных зонах — не наши: припаркованная машина
                    # там есть всегда, и подтверждать ею снимок — то же самое,
                    # что не проверять ничего.
                    found = [item for item in found
                             if not in_ignore_zone(item.get("bbox"), zones)]
                    keep = keeps_object(expected, found, ignore_position=True)
                    if keep:
                        found_for[shot] = found
                        if keeps_object(expected, found):
                            at_place.append(shot)
                if keep:
                    left.append(shot)
            # Есть кадры с объектом на своём месте — выбираем из них (самый
            # резкий), остальные — только если таких нет вовсе: угол обзора у
            # потоков камеры может отличаться, и тогда место не совпадёт на
            # ровном месте.
            shots = at_place or left
        if not shots:
            return None, []
        region = snapshot_best.largest_region(expected)
        # Оценка резкости — декодирование JPEG в отдельном потоке: 4K-кадр
        # разбирается десятки миллисекунд, и в общем цикле кадров это
        # заметная задержка.
        best = await asyncio.to_thread(snapshot_best.pick_sharpest, shots, region)
        if best:
            score = await asyncio.to_thread(snapshot_best.sharpness, best, region)
            logger.debug(
                f"[{camera_id[:8]}] снимок: кадров {total}, с объектом {len(shots)}, "
                f"резкость {score:.0f}, всего {(time.monotonic() - started) * 1000:.0f} мс")
        return best, found_for.get(best, [])

    async def refine_vehicle_attrs(camera_id: str, probes: list, plate_rec) -> None:
        """Досчитывает марку машины по соседним кадрам, если с одного не вышло.

        Зачем. Марку модель читает неустойчиво: на одном кадре машина смазана
        или повёрнута, и уверенность не дотягивает до порога. Замер 12.12.2026
        по архиву: из 39 событий о номере за сутки марка нашлась у одного —
        то есть оператор почти никогда не получает ответ на вопрос «что за
        машина проехала». Соседние кадры уже копятся для другого пути (см.
        handle_vehicle_attrs), здесь тот же приём применяется к серверному
        чтению номеров и к кадрам зоны.

        Правило выбора — better_vehicle: приоритет у марки, а признаки одного
        кадра согласованы между собой, поэтому атрибуты не смешиваются из
        разных кадров, а берётся лучший кадр целиком.

        Считается только когда марки нет: если она уже есть, лишний инференс
        отнимал бы процессор у общего цикла кадров.
        """
        if not probes or plate_rec is None:
            return
        if all(getattr(getattr(p, "vehicle", None), "make", "") for p in probes):
            return

        frames = []
        recent = recent_frames.get(camera_id)
        if recent:
            # Только свежие кадры: машина могла уехать, и марка с кадра
            # полуторасекундной давности относилась бы уже к другой машине.
            limit = time.time() - ATTR_FRAME_MAX_AGE
            for ts, data in list(recent)[::-1][:ATTR_EXTRA_FRAMES]:
                if ts < limit:
                    continue
                img = cv2.imdecode(np.frombuffer(data, np.uint8).copy(),
                                   cv2.IMREAD_COLOR)
                if img is not None:
                    frames.append(img)
        if not frames:
            return

        from vehicle_make import better_vehicle

        def work():
            best = None
            for img in frames:
                found = plate_rec.vehicle_attrs_for_frame(img)
                if better_vehicle(best, found):
                    best = found
                if best is not None and best.make:
                    # Марка найдена — остальные кадры не нужны: признаки
                    # этого кадра согласованы с ней, а инференс стоит времени.
                    break
            return best

        best = await asyncio.to_thread(work)
        if best is None:
            return
        for p in probes:
            if better_vehicle(getattr(p, "vehicle", None), best):
                p.vehicle = best
        logger.debug(f"[{camera_id[:8]}] атрибуты машины: кадров просмотрено "
                     f"{len(frames)}, марка "
                     f"{'есть' if best.make else 'не найдена'}")

    async def publish_recognition(nc, camera_id, kind, probes, snapshots,
                                  frame=None, plate_directions=None):
        """Публикует события распознавания лиц или номеров.

        Детектор не сравнивает со справочником сам: он отправляет «сырые»
        данные (эмбеддинг лица или текст номера), а сопоставление делает
        бэкенд, у которого есть доступ к справочнику.

        frame — размер кадра, в координатах которого заданы рамки. Нужен
        интерфейсу, чтобы нарисовать рамку поверх видео: без него неизвестно,
        от какого изображения отсчитывать пиксели (кадр детекции — ресайз
        шириной 960, а не поток камеры). Для кадров зоны номеров он не
        передаётся: там координаты — это вырезанная зона, и наложить её на
        полный кадр без знания зоны нельзя. Номер показывается текстом.
        """
        if not probes:
            return

        for index, probe in enumerate(probes):
            # Снимок у каждой пробы свой: карточка события строится вокруг
            # её номера или лица. Один снимок на всех — запасной путь для
            # вызовов, где карточку не собирали.
            if isinstance(snapshots, (list, tuple)):
                snapshot_b64 = snapshots[index] if index < len(snapshots) else None
            else:
                snapshot_b64 = snapshots
            ev = {
                "camera_id": camera_id,
                "timestamp": time.time(),
                "object_class": kind,
                # У лиц — уверенность детекции, у номеров — уверенность OCR.
                # Поля называются по-разному, поэтому берём через getattr.
                "confidence": getattr(probe, "det_score", None) or probe.confidence,
                "bbox": probe.bbox,
            }
            if snapshot_b64:
                ev["snapshot_jpeg"] = snapshot_b64

            # Размер кадра — в метаданные, рядом с рамкой: интерфейс считает
            # по ним доли кадра и рисует наложение поверх видео.
            if frame is not None:
                frame_w, frame_h = frame
                meta_frame = {"frame_w": frame_w, "frame_h": frame_h}
            else:
                meta_frame = {}

            if kind == "face":
                ev["recognize_face"] = {"embedding": probe.embedding}
                # Рамку лица и уверенность кладём в метаданные — по ним
                # в интерфейсе можно показать, где именно найдено лицо.
                ev["metadata"] = {
                    "det_score": round(probe.det_score, 4),
                    "bbox": probe.bbox,
                    **meta_frame,
                }
            else:
                ev["recognize_plate"] = {
                    "text": probe.text,
                    "confidence": probe.confidence,
                }
                # Текст номера дублируем в метаданные: он остаётся в событии,
                # даже если запись в справочнике не найдена.
                ev["metadata"] = {
                    "plate_text": probe.text,
                    "confidence": round(probe.confidence, 4),
                    "bbox": probe.bbox,
                }
                # Атрибуты машины идут в метаданные события; бэкенд
                # хранит их как есть, без отдельной схемы.
                if probe.vehicle is not None:
                    ev["metadata"].update(probe.vehicle.metadata())
                # Грубый тип кузова (sedan, bus, ...) даёт IR-детектор
                # номеров тем же проходом; getattr — распознаватели,
                # которые поле не заполняют (NPU-камера), не должны
                # ломать публикацию. Уверенность — оценка той же рамки
                # машины: бэкенд хранит тип и оценку одной группой,
                # без неё приём не отличит уверенный тип от находки
                # наугад.
                if getattr(probe, "vehicle_kind", None):
                    ev["metadata"]["vehicle_kind"] = probe.vehicle_kind
                    kind_conf = getattr(
                        probe, "vehicle_kind_confidence", None)
                    if kind_conf is not None:
                        ev["metadata"]["vehicle_kind_confidence"] = \
                            round(float(kind_conf), 4)
                # Направление движения номера в кадре — само по себе,
                # не путать с vehicle_direction (ракурс машины).
                if plate_directions and probe.text in plate_directions:
                    d = plate_directions[probe.text]
                    if d is not None:
                        ev["metadata"]["plate_direction"] = d
                logger.info(f"[{camera_id[:8]}] номер: {probe.text} "
                            f"(уверенность {probe.confidence:.2f})")

            await nc.publish(f"cameras.{camera_id}.detection", json.dumps(ev).encode())

        logger.info(f"[{camera_id[:8]}] распознано {kind}: {len(probes)}")

    async def publish_decisions(nc, camera_id, decisions, frame_size):
        """Публикует решения по объектам кадра с причинами.

        Зачем отдельный канал. В журнале событий видно только то, что
        прошло фильтры. Оператор смотрит в кадр, видит машину и не
        понимает, почему события нет: порог? зона? кулдаун? Раньше ответ
        был только в журнале контейнера детектора, то есть недоступен из
        интерфейса.

        Тема: cameras.<id>.decisions. Payload — JSON, по решению на объект.
        """
        payload = {
            "camera_id": camera_id,
            "frame_w": frame_size[0] if frame_size else 0,
            "frame_h": frame_size[1] if frame_size else 0,
            "ts": round(time.time(), 3),
            "decisions": decisions,
        }
        try:
            await nc.publish(f"cameras.{camera_id}.decisions",
                             json.dumps(payload).encode())
        except Exception as e:
            logger.debug(f"[{camera_id[:8]}] публикация решений: {e}")

    async def publish_tracks(nc, camera_id, raw_events, face_probes,
                             plate_probes, frame_size):
        """Публикует все рамки текущего кадра отдельным каналом.

        Зачем отдельно от событий. События пишутся эпизодами: один раз на
        появление объекта (иначе стоящий человек давал бы событие четыре
        раза в секунду). Из-за этого наложение поверх видео по событиям
        показывало рамку один раз за весь проход человека через кадр — то
        есть почти никогда, а если и показывало, то с опозданием на
        сохранение события.

        Здесь же уходят все рамки, которые есть в кадре сейчас: объекты
        трекера, найденные лица и номера. Это и есть несколько триггеров
        в одном кадре — человек и его лицо, машина и её номер показываются
        одновременно, а не вытесняют друг друга по приоритету.
        """
        if frame_size is None:
            return

        boxes = []
        for ev in raw_events or []:
            bbox = ev.get("bbox")
            if not bbox:
                continue
            boxes.append({
                "class": ev.get("object_class"),
                "track_id": ev.get("track_id"),
                "conf": round(float(ev.get("confidence") or 0.0), 3),
                "bbox": bbox,
            })
        for probe in face_probes or []:
            bbox = getattr(probe, "bbox", None)
            if not bbox:
                continue
            boxes.append({
                "class": "face",
                "conf": round(float(getattr(probe, "det_score", 0.0) or 0.0), 3),
                "bbox": bbox,
            })
        for probe in plate_probes or []:
            # Рамка номера, прочитанного по вырезанной зоне, задана в
            # координатах этой зоны и на полный кадр не переносится.
            # Такие номера идут отдельным конвейером (cameras.*.plate_frame)
            # и в этот список не попадают.
            bbox = getattr(probe, "bbox", None)
            if not bbox:
                continue
            boxes.append({
                "class": "plate",
                "conf": round(float(getattr(probe, "confidence", 0.0) or 0.0), 3),
                "bbox": bbox,
                "text": getattr(probe, "text", "") or "",
            })

        if not boxes:
            # Пустой кадр не публикуем: клиент гасит рамки сам по устареванию,
            # а поток пустых сообщений только занимал бы сеть.
            return

        payload = {
            "camera_id": camera_id,
            "timestamp": time.time(),
            "frame_w": frame_size[0],
            "frame_h": frame_size[1],
            "boxes": boxes,
        }
        await nc.publish(f"cameras.{camera_id}.tracks",
                         json.dumps(payload).encode())

    # Очередь пакетной обработки и её настройки.
    #
    # BATCH_SIZE=1 по умолчанию: поведение прежнее, кадр за кадром. Пакет
    # включается переменной окружения AI_BATCH и требует замера — выигрыш
    # зависит от того, сколько кадров реально успевает накопиться.
    batch_size = max(1, int(os.getenv("AI_BATCH", "1")))
    batch_window = max(0.0, float(os.getenv("AI_BATCH_WINDOW_MS", "300")) / 1000.0)
    # Очередь не бесконечна: если карта не успевает, лучше отбросить самые
    # старые кадры, чем копить задержку и память. 512 кадров — это 19 с при
    # 27 камерах с интервалом 1 с.
    frame_queue: asyncio.Queue = asyncio.Queue(maxsize=512)
    queue_drops = 0
    # Счётчики для журнала: кадры, пакеты и суммарное время инференса.
    batch_frames = batch_batches = 0
    batch_ms = 0.0
    frames_in = frames_skipped = 0

    async def handle_frame(msg):
        """Принимает кадр и кладёт его в очередь пакета.

        Сама детекция идёт в batch_worker: один вызов модели на несколько
        кадров разных камер дешевле, чем отдельный вызов на каждый кадр.
        """
        nonlocal queue_drops, frames_in, frames_skipped
        payload = msg.data
        if len(payload) < 40:
            return
        camera_id = payload[:36].decode("ascii", errors="ignore").strip()
        frame_data = payload[36:]

        # Камеру без включённой детекции пропускаем, не тратя GPU.
        cfg = config_store.get(camera_id) if config_store else None
        if config_store and cfg is None:
            frames_skipped += 1
            return
        frames_in += 1

        # Последние кадры держим в памяти ради атрибутов машины. Марку
        # модель читает неустойчиво: на одном кадре фура в бликах фар, на
        # следующем — ближе и ровнее. Кадры уже пришли по шине, поэтому
        # копить их байты дешевле, чем потом тянуть новый кадр у потока:
        # go2rtc отдаёт кадр за 3–8 секунд — на это время отчёт о событии
        # уже не успеть.
        recent = recent_frames.get(camera_id)
        if recent is None:
            recent = deque(maxlen=RECENT_FRAMES)
            recent_frames[camera_id] = recent
        recent.append((time.time(), frame_data))

        try:
            frame_queue.put_nowait((camera_id, cfg, frame_data, time.time()))
        except asyncio.QueueFull:
            # Карта не успевает: выбрасываем самый старый кадр, новый кладём.
            try:
                frame_queue.get_nowait()
                frame_queue.put_nowait((camera_id, cfg, frame_data, time.time()))
                queue_drops += 1
                if queue_drops % 100 == 1:
                    logger.warning(f"очередь кадров переполнена, отброшено {queue_drops}")
            except (asyncio.QueueEmpty, asyncio.QueueFull):
                pass

    async def batch_stats():
        """Раз в минуту пишет в журнал, как идёт пакетная обработка.

        Без этой строки включённый пакет нечем проверить: кадры идут молча,
        а «стало быстрее» видно только по нагрузке на карту. Здесь же видно
        и обратное — что пакеты набираются по одному кадру, то есть
        настройка ничего не даёт.
        """
        nonlocal batch_frames, batch_batches, batch_ms, frames_in, frames_skipped
        while True:
            await asyncio.sleep(60)
            if batch_frames:
                logger.info(
                    f"пакет: кадров {batch_frames} за {batch_batches} пакетов "
                    f"(в среднем {batch_frames / batch_batches:.1f}), "
                    f"{batch_ms / batch_frames:.1f} мс на кадр; "
                    f"принято {frames_in + frames_skipped}, из них без "
                    f"настроек детекции {frames_skipped}; "
                    f"в очереди {frame_queue.qsize()}"
                    + (f", отброшено {queue_drops}" if queue_drops else ""))
            elif frames_in or frames_skipped:
                logger.info(f"пакет: кадров нет; принято "
                            f"{frames_in + frames_skipped}, из них без настроек "
                            f"детекции {frames_skipped}")
            frames_in = frames_skipped = 0
            batch_frames = batch_batches = 0
            batch_ms = 0.0

    async def batch_worker():
        """Копит кадры в пакет и обрабатывает их одним вызовом модели.

        Пакет собирается по времени, а не только по размеру: кадры приходят от
        камер по одному, и при 27 камерах с интервалом 1 с между ними проходит
        около 37 мс. Чтобы набрать пакет из 8 кадров, нужно подождать примерно
        300 мс — это и есть BATCH_WINDOW_MS. Плата за пакет — задержка событий
        на сотые доли секунды, и она незаметна: событие всё равно описывает
        момент времени кадра, а не момент публикации.

        При BATCH_SIZE=1 цикл вырождается в прежнюю схему «кадр за кадром»,
        поэтому значение по умолчанию безопасно.
        """
        while True:
            try:
                first = await frame_queue.get()
                items = [first]
                deadline = time.monotonic() + batch_window
                while len(items) < batch_size:
                    left = deadline - time.monotonic()
                    if left <= 0:
                        break
                    try:
                        items.append(await asyncio.wait_for(
                            frame_queue.get(), timeout=left))
                    except asyncio.TimeoutError:
                        break

                t0 = time.perf_counter()
                # Инференс синхронный и блокирующий, в отдельном потоке он не
                # останавливает приём кадров с остальных камер.
                results = await asyncio.to_thread(
                    detector.detect_batch,
                    [(cid, data, ts) for cid, _, data, ts in items])
                elapsed = (time.perf_counter() - t0) * 1000
                nonlocal batch_frames, batch_batches, batch_ms
                batch_frames += len(items)
                batch_batches += 1
                batch_ms += elapsed

                # dt_ms внутри process_frame считается от переданного t0,
                # а t0 в пакете общий. Подставляем момент, отстоящий на долю
                # кадра, иначе в журнале время кадра выросло бы в 8 раз без
                # всякой причины.
                share = (time.perf_counter() - t0) / max(1, len(items))
                for (cid, cfg, _, _), (raw_events, img) in zip(items, results):
                    try:
                        await process_frame(cid, cfg, raw_events, img,
                                            time.perf_counter() - share)
                    except Exception as e:
                        logger.error(f"[{cid[:8]}] ошибка обработки кадра: {e}")
            except Exception as e:
                logger.error(f"Ошибка пакетной обработки: {e}")
                await asyncio.sleep(0.5)

    async def process_frame(camera_id, cfg, raw_events, img, t0):
        # Размер кадра детекции. Рамки объектов заданы в его пикселях, и без
        # этого размера интерфейс не может перевести их в доли кадра: кадр
        # детекции — это ресайз (FRAME_WIDTH, по умолчанию 960), а не поток
        # камеры. Из-за этого рамки нельзя было нарисовать поверх видео.
        frame_size = (img.shape[1], img.shape[0]) if img is not None else None

        # Запоминаем последний кадр основного потока: из него делаются
        # снимки событий. События по номерам считаются по вырезанной зоне,
        # и снимок только из неё — обрезок без машины и обстановки.
        if img is not None:
            last_frame[camera_id] = img

        # Применяем настройки камеры: классы, порог, зона, форма рамки,
        # неподвижность и пауза между событиями.
        events = []
        # Решения этого кадра: что прошло, что отброшено и почему.
        #
        # Без них «камера видит машину, а события нет» неотличимо от
        # поломки: оператору остаётся гадать, дело в пороге, зоне или
        # кулдауне. Публикуем отдельным каналом, а не в журнал контейнера:
        # решение, которое никто не читает в реальном времени, бесполезно.
        decisions = []

        def note(ev, decision, reason=""):
            """Записывает решение по объекту кадра."""
            if len(decisions) >= MAX_DECISIONS_PER_FRAME:
                return
            decisions.append({
                "class": ev.get("object_class"),
                "track_id": ev.get("track_id"),
                "conf": round(float(ev.get("confidence") or 0.0), 3),
                "decision": decision,
                "reason": reason,
            })

        if cfg is not None and img is not None:
            h, w = img.shape[:2]

            # Пересечение линии считаем ПЕРВЫМ, до фильтров событий.
            #
            # Раньше проверка стояла после фильтров паузы и неподвижности,
            # поэтому сторона трека от линии обновлялась только у тех
            # объектов, которые и без того решено показывать. При паузе
            # между событиями 30 с линия «видела» объект раз в 30 кадров, а
            # момент пересечения между ними пропускался целиком.
            crossed: list[str | None] = [None] * len(raw_events)
            missing_track = 0
            if cfg.wants_line:
                for i, ev in enumerate(raw_events):
                    # Лица и номера приходят в том же кадре, что и объекты, но
                    # track_id у них нет и быть не может: трекер ведёт только
                    # рамки объектов. Если считать их «объектами без трека»,
                    # журнал каждые 10 минут сообщает об отказе трекера, хотя
                    # машины и люди получают идентификаторы исправно, а
                    # настоящий отказ трекера утонул бы в этом шуме.
                    if ev.get("object_class") in RECOGNITION_CLASSES:
                        continue
                    # Класс вне настроек камеры в пересечении не участвует.
                    # Проверка стоит здесь, а не только в фильтрах ниже:
                    # иначе посторонний класс (на камере .11 нашёлся `toilet`)
                    # попадает в счётчик «объектов без трека» и поднимает
                    # ложное предупреждение об отказе трекера.
                    if cfg.object_classes and \
                            ev.get("object_class") not in cfg.object_classes:
                        continue
                    track_id = ev.get("track_id")
                    if track_id is None:
                        # Считаем только те классы, которые камера ищет и
                        # которые ведёт трекер. Раньше счётчик собирался из
                        # всех событий кадра, и посторонний класс (`toilet` на
                        # камере .11) поднимал ложное предупреждение об отказе
                        # трекера, хотя все машины и люди получали id.
                        missing_track += 1
                        continue
                    center = bbox_center(ev["bbox"], w, h)
                    crossed[i] = crossings.check(camera_id, track_id, center,
                                                 cfg.line, cfg.line_direction)
                if missing_track and not any(c is not None for c in crossed):
                    # Линия включена, а идентификаторов треков нет: тогда
                    # пересечение не считается ВООБЩЕ, и внешне это ничем не
                    # отличается от «никто не проходил». Именно такое молчание
                    # месяц скрывало отказ трекера. Сообщаем, но не чаще раза
                    # в 10 минут, чтобы не забивать журнал.
                    now = time.monotonic()
                    if now - line_warn_at.get(camera_id, 0.0) > 600:
                        line_warn_at[camera_id] = now
                        logger.warning(
                            f"[{camera_id[:8]}] пересечение линии не считается: "
                            f"у {missing_track} объектов нет track_id "
                            f"(трекер не даёт идентификаторов)")

            # Скорость машин по двум рубежам (см. speed.py). Считаем здесь
            # же, ДО фильтров: кадры, на которых машина шла между рубежами,
            # нельзя отбрасывать паузой или эпизодом. Иначе момент
            # пересечения второго рубежа теряется, и замера нет вовсе — а
            # внешне это выглядит как «калибровка неправильная», хотя дело
            # в фильтрах.
            speed_hits: list[dict | None] = [None] * len(raw_events)
            if cfg.wants_speed:
                for i, ev in enumerate(raw_events):
                    if ev.get("object_class") in RECOGNITION_CLASSES:
                        continue
                    # Скорость меряется только у машин: у человека и
                    # собаки она никому не нужна, а события — лишние.
                    if ev.get("object_class") not in VEHICLE_CLASSES:
                        continue
                    track_id = ev.get("track_id")
                    if track_id is None:
                        # Без трека нет истории: одна рамка не говорит, куда
                        # и как быстро едет машина.
                        continue
                    point = bbox_bottom_center(ev["bbox"], w, h)
                    # Время берём из кадра, а не из часов: интервал между
                    # рубежами должен считаться по видеокадрам, а не по
                    # скорости разбора.
                    frame_ts = float(ev.get("timestamp") or time.time())
                    hit = speeds.update(camera_id, track_id, point, frame_ts,
                                        cfg.speed, w, h)
                    if hit is not None:
                        speed_hits[i] = hit.to_metadata()

            for i, ev in enumerate(raw_events):
                direction = crossed[i]
                if direction is not None:
                    # Пересечение — событие само по себе, поэтому его не
                    # касаются ни пауза между событиями, ни проверка
                    # неподвижности: объект, пересёкший линию, только что
                    # двигался, а вторая машина за 30 с — это второе событие,
                    # а не повтор первого. Фильтры «это вообще объект»
                    # остаются: класс, порог, размер, форма, зона.
                    line_reason = config_store.object_filter_reason(
                        cfg, ev["object_class"], ev["confidence"], ev["bbox"], w, h)
                    if line_reason:
                        note(ev, "rejected", f"line:{line_reason}")
                        continue
                    ev["metadata"] = {"crossing": direction}
                    note(ev, "accepted", f"line:{direction}")
                    events.append(ev)
                    # Пересечение — редкое и важное событие, поэтому пишем
                    # его отдельной строкой. Без неё работу линии можно было
                    # проверить только запросом к базе, и в журнале пересечение
                    # выглядело обычной детекцией объекта.
                    logger.info(
                        f"[{camera_id[:8]}] пересечение линии: "
                        f"{direction} ({ev['object_class']}, трек {ev['track_id']})")
                    continue

                # Скорость машины: трек прошёл оба рубежа. Событие — такое
                # же самостоятельное, как пересечение линии: пауза и эпизод
                # его не гасят, фильтры «это объект» остаются.
                speed_meta = speed_hits[i] if i < len(speed_hits) else None
                if speed_meta is not None:
                    speed_reason = config_store.object_filter_reason(
                        cfg, ev["object_class"], ev["confidence"], ev["bbox"], w, h)
                    if speed_reason:
                        note(ev, "rejected", f"speed:{speed_reason}")
                        continue
                    ev["metadata"] = speed_meta
                    note(ev, "accepted", f"speed:{speed_meta['speed_kmh']:.0f}")
                    events.append(ev)
                    logger.info(
                        f"[{camera_id[:8]}] скорость "
                        f"{speed_meta['speed_kmh']:.0f} км/ч ({ev['object_class']}, "
                        f"трек {ev['track_id']}, {speed_meta['speed_dir']}, "
                        f"рубежи {cfg.speed.distance_m:g} м, "
                        f"кадров {speed_meta['speed_frames']})")
                    continue

                # Лица и номера не участвуют в пересечении линии: они
                # приходят от отдельного движка распознавания, их рамка не
                # связана с треком машины или человека, а track_id у них нет.
                # Раньше они проходили дальше и через эпизоды превращались в
                # обычные события объектов — в базе появлялись записи
                # object_class=plate/face без трека, хотя такие события
                # публикуются отдельным каналом распознавания.
                if ev.get("object_class") in RECOGNITION_CLASSES:
                    # Лица и номера идут отдельным каналом распознавания:
                    # это не отказ, а другой путь обработки.
                    note(ev, "skipped", "recognition_channel")
                    continue
                report_reason = config_store.should_report_reason(
                    cfg, ev["object_class"], ev["confidence"], ev["bbox"], w, h)
                if report_reason:
                    note(ev, "rejected", report_reason)
                    continue
                # Неподвижный объект перестаём показывать: стул или тень не
                # должны давать событие каждые несколько секунд.
                if config_store.is_static(cfg, camera_id, ev["object_class"],
                                          ev["bbox"], w, h):
                    note(ev, "rejected", "static")
                    continue
                # Пауза камеры остаётся как жёсткий нижний предел: трекер
                # иногда перевыдаёт track_id на каждом кадре, и тогда ключ
                # эпизода меняется — без этой проверки событий стало бы
                # больше, чем до эпизодов.
                if config_store.in_cooldown(camera_id, ev["object_class"], cfg):
                    note(ev, "rejected", f"cooldown:{cfg.cooldown_sec}s")
                    continue
                # Эпизод вместо кадрового события: событие пишется только
                # когда объект появился (или вернулся после долгого
                # отсутствия).
                if not episodes.begin(camera_id, ev.get("track_id"),
                                      ev["object_class"], cfg.cooldown_sec,
                                      time.monotonic()):
                    # Объект уже в эпизоде: событие по нему не пишется
                    # повторно, пока он не ушёл из кадра.
                    note(ev, "skipped", "episode_active")
                    continue
                note(ev, "accepted", "episode_new")
                events.append(ev)

            # Забытые и пропавшие предметы считаем по всем объектам кадра, а не
            # по `events`: неподвижный предмет как раз отсеивается фильтром
            # «static» выше, а здесь он и нужен.
            if cfg.abandoned_seconds > 0:
                try:
                    abandoned_events = abandoned_tracker.update(
                        camera_id, raw_events, w, h, time.time(),
                        abandoned_classes(cfg, cfg.object_classes),
                        float(cfg.abandoned_seconds),
                    )
                except Exception as e:
                    logger.debug(f"[{camera_id[:8]}] забытые предметы: {e}")
                    abandoned_events = []
                for aev in abandoned_events:
                    reason = "abandoned" if aev["metadata"].get("abandoned") else "removed"
                    note(aev, "accepted", reason)
                    print_abandoned = (
                        f"забытый предмет: {aev['object_class']} "
                        f"(трек {aev.get('track_id')}, {aev['metadata'].get('static_sec', 0)} с)"
                        if reason == "abandoned" else
                        f"предмет пропал: {aev['object_class']} (трек {aev.get('track_id')})"
                    )
                    logger.info(f"[{camera_id[:8]}] {print_abandoned}")
                    events.append(aev)

        # dt_ms — это только детекция объектов (YOLO). Распознавание лиц и
        # номеров идёт ниже и меряется отдельно, иначе цифра в журнале
        # выглядела бы как полное время кадра, не будучи им.
        dt_ms = (time.perf_counter() - t0) * 1000

        # Распознавание лиц и номеров. Оно запускается, только если камера
        # включена в настройках детекции, иначе смысла в этом нет.
        face_probes = []
        plate_probes = []
        # Время распознавания меряем отдельно от детекции. Кадры всех камер
        # обрабатываются одним последовательным циклом, поэтому именно полное
        # время кадра, а не время YOLO, определяет, успевает ли конвейер за
        # потоком: распознавание лиц на процессоре умеет оказаться дольше
        # самой детекции, и по общему числу «за 43 мс» этого не было видно.
        face_ms = 0.0
        plate_ms = 0.0
        if cfg is not None and img is not None:
            # Лица ищем только там, где уверенно найден человек: иначе модель
            # находит «лица» в текстурах и даёт больше событий, чем людей.
            face_rec = face_holder.get() if face_holder is not None else None
            if face_rec is not None and config_store.should_recognize_faces(cfg, events):
                try:
                    t_face = time.perf_counter()
                    face_probes = await asyncio.to_thread(face_rec.detect, img)
                    face_ms = (time.perf_counter() - t_face) * 1000
                except Exception as e:
                    logger.debug(f"[{camera_id[:8]}] сбой распознавания лиц: {e}")
            plate_rec = plate_holder.get() if plate_holder is not None else None
            # Номера на полном кадре ищем только у камер, для которых быстрый
            # конвейер зоны не работает. Если зона задана, номера читаются по
            # вырезанной зоне пять раз в секунду (cameras.*.plate_frame), и
            # повторная работа по полному кадру была не просто лишней: она
            # занимала общий цикл кадров ВСЕХ камер. Замер на живой камере —
            # 6 секунд на кадр, потому что распознавание ждало очереди за
            # кадрами зоны.
            if plate_rec is not None and cfg.wants_plates \
                    and not has_plate_zone(cfg.plate_zone):
                try:
                    # Зона и формат берутся из настроек камеры: зона отсекает
                    # OSD-меню камеры, формат — мусор вроде «COMOTO».
                    fmt = build_plate_format(cfg)
                    t_plate = time.perf_counter()
                    plate_probes = await asyncio.to_thread(
                        plate_rec.detect, img, cfg.plate_zone, fmt,
                        # Атрибуты машины — только если их включили в
                        # карточке детекции этой камеры: mm2 занимает
                        # процессор на каждом кадре с номером, и на камере,
                        # где марку всё равно не разобрать, это отнимает
                        # кадры у детекции объектов.
                        cfg.vehicle_attributes)
                    plate_ms = (time.perf_counter() - t_plate) * 1000
                except Exception as e:
                    logger.debug(f"[{camera_id[:8]}] сбой распознавания номеров: {e}")

            # Марка машины с одного кадра читается редко, и событие о номере
            # оставалось без ответа «что за машина». Догоняем по соседним
            # кадрам, но только когда марки нет.
            if plate_probes and cfg.vehicle_attributes:
                try:
                    await refine_vehicle_attrs(camera_id, plate_probes, plate_rec)
                except Exception as e:
                    logger.debug(f"[{camera_id[:8]}] уточнение атрибутов: {e}")

        # Снимок события и публикация вынесены в отдельную функцию, потому
        # что снимок полного кадра приходит от публикатора через доли
        # секунды. В общем цикле кадров ожидание остановило бы разбор
        # кадров ВСЕХ камер: цикл последовательный.
        need_snapshot = bool(events or face_probes or plate_probes)
        want_snapshot = need_snapshot and send_snapshot and (cfg is None or cfg.save_snapshots)

        def expected_on_snapshot() -> list[dict]:
            """Рамки объектов события в долях кадра — для проверки снимка.

            Собираются из того же кадра, на котором сработала детекция:
            события объектов, лица и номера. У лица и номера на снимке
            ищется родительский класс (человек/машина), это учитывает
            snapshot_verify.
            """
            if frame_size is None:
                return []
            items = [(ev.get("object_class"), ev.get("bbox")) for ev in events]
            items += [("face", getattr(p, "bbox", None)) for p in face_probes]
            items += [("plate", getattr(p, "bbox", None)) for p in plate_probes]
            out = []
            for object_class, bbox in items:
                box = to_fraction(bbox, frame_size)
                if object_class and box is not None:
                    out.append({"object_class": str(object_class), "bbox": box})
            return out

        async def emit(with_snapshot: bool):
            snapshot_b64 = None            # Откуда взят снимок: "full" — основной поток, "detection" —
            # кадр детекции. Пишется в метаданные события, чтобы после
            # обновления было видно, как часто срабатывает откат.
            snapshot_source = None
            # Объекты, найденные на выбранном снимке (проверкой снимка): из них
            # строятся рамки на карточке события.
            snapshot_found: list[dict] = []
            if with_snapshot:
                # Сначала просим полный кадр основного потока: кадр детекции
                # приходит из субпотока, а его 704×576 для снимка события
                # мало. Не дождались — берём кадр детекции: событие важнее
                # качества снимка.
                #
                # Берём сразу несколько снимков подряд: объект движется, и на
                # одном кадре он смазан, а на соседнем через 0.1–0.2 с — чёток.
                # Из серии выбирается самый резкий среди тех кадров, где объект
                # ещё в кадре (см. choose_snapshot). Проверка «объект на
                # снимке» по каждому кадру серии сокращает откат на субпоток:
                # раньше снимок был один, и если объект успевал уйти, событие
                # оставалось с кадром детекции 704×576.
                expected = expected_on_snapshot()
                async with snapshot_jobs:
                    shots = await request_snapshots(camera_id)
                snapshot_b64 = None
                if shots:
                    snapshot_b64, snapshot_found = await choose_snapshot(
                        camera_id, shots, expected,
                        cfg.ignore_zones if cfg is not None else ())
                    if snapshot_b64:
                        snapshot_source = "full"
                    elif snapshot_verify and expected and detector is not None:
                        # Объект не нашёлся ни на одном кадре серии. Это значит,
                        # что между кадром детекции и запросом снимка прошло
                        # больше времени, чем объект стоит в кадре, либо камера
                        # отдала снимок от другого момента. Оставлять такой
                        # снимок нельзя — в интерфейсе появлялись события
                        # «машина», где машины нет, — поэтому берём кадр
                        # детекции: объект на нём есть по определению.
                        logger.info(
                            f"[{camera_id[:8]}] объекта нет на полном кадре — "
                            f"беру кадр детекции")

                if snapshot_b64 is None and detector is not None and img is not None:
                    # Полный кадр не пришёл (камера не ответила, таймаут):
                    # остаётся кадр детекции. Он из субпотока и мельче,
                    # но лучше, чем событие без снимка вообще.
                    jpeg = detector.encode_jpeg(img)
                    if jpeg:
                        snapshot_b64 = base64.b64encode(jpeg).decode("ascii")
                        snapshot_source = "detection"
                        if not shots:
                            logger.info(
                                f"[{camera_id[:8]}] снимок основного потока не "
                                f"получен — беру кадр детекции")

            # Живые рамки кадра — своим каналом, не через события.
            # События пишутся эпизодами (раз на появление объекта), и
            # наложение по ним показывало рамку один раз за проход
            # человека через кадр — почти никогда.
            await publish_tracks(nc, camera_id, raw_events, face_probes,
                                 plate_probes, frame_size)
            # Решения по объектам кадра: что прошло и что отклонено, с
            # причиной. Публикуем только когда есть что сказать.
            if decisions:
                await publish_decisions(nc, camera_id, decisions, frame_size)

            if events:
                # Векторы кадров для поиска по смыслу. Считаем пакетом:
                # один проход модели на все объекты кадра дешевле, чем
                # отдельный вызов на каждый.
                embedder = embedder_holder.get() if embedder_holder else None
                if embedder is not None and img is not None:
                    pairs = []
                    for ev in events:
                        crop = crop_with_padding(img, ev.get("bbox"))
                        if crop is not None:
                            pairs.append((ev, crop))
                    if pairs:
                        vectors = await asyncio.get_running_loop().run_in_executor(
                            None, embedder.embed_images, [c for _, c in pairs])
                        for (ev, _), vector in zip(pairs, vectors or []):
                            if vector:
                                ev["embedding"] = vector
                                ev["embedding_model"] = embedder.label

                # Признаки объекта: цвет и доля площади кадра. Считаются по
                # тому же вырезу, что и вектор, — это доли миллисекунды и
                # даёт точный фильтр «красная машина» в дополнение к
                # приблизительному «похоже на машину» от CLIP.
                if img is not None:
                    for ev in events:
                        color, color_hex, area = dominant_color(img, ev.get("bbox"))
                        if color:
                            meta = dict(ev.get("metadata") or {})
                            meta["color"] = color
                            meta["color_hex"] = color_hex
                            meta["area"] = area
                            ev["metadata"] = meta

                        # Цвет по половинам: у человека это одежда сверху и
                        # снизу, у машины — крыша и кузов. Без этого «красное
                        # платье» находилось только когда красного было
                        # больше половины всего выреза.
                        top_color, bottom_color = dominant_colors_by_parts(img, ev.get("bbox"))
                        if top_color or bottom_color:
                            meta = dict(ev.get("metadata") or {})
                            if top_color:
                                meta["color_top"] = top_color
                            if bottom_color:
                                meta["color_bottom"] = bottom_color
                            ev["metadata"] = meta

                # Карточка события: рамка объекта, увеличенный вырез и
                # подписи. Рамки берём у всех объектов кадра — по снимку
                # должно быть видно не только «виновника», но и обстановку.
                frame_objects = []
                for item in events:
                    frame_objects.append({
                        "bbox": item.get("bbox"),
                        "label": snapshot_card.object_label(item.get("object_class")),
                    })
                for probe in face_probes:
                    frame_objects.append({"bbox": getattr(probe, "bbox", None),
                                          "label": "лицо"})
                for probe in plate_probes:
                    frame_objects.append({"bbox": getattr(probe, "bbox", None),
                                          "label": probe.text})

                def decorated(focus_bbox, lines, by_shot=False, shot_objects=None,
                              object_class=None):
                    """Снимок события с рамкой, вырезом и подписями.

                    by_shot — рамки берутся по самому снимку (их нашла проверка
                    снимка). Между кадром детекции и снимком объект успевает
                    сдвинуться, и рамка из кадра детекции на снимке оказывается
                    мимо человека или машины.

                    shot_objects — готовые объекты по снимку (доли кадра): так
                    строится карточка лица, где рамку даёт детектор лиц на
                    снимке, а не пересчёт из субпотока.

                    object_class — класс объекта события: по нему (и по месту
                    рамки) из найденных на снимке выбирается тот, вокруг
                    которого рисовать вырез. Без этого фокус брался по размеру
                    рамки, и на кадре с припаркованной машиной в чёрной зоне
                    карточка показывала её вместо машины события.

                    Оформление — надстройка: не разобрался кадр или упал
                    шрифт, остаётся исходный снимок. Событие важнее красоты.
                    """
                    if not snapshot_b64:
                        return None
                    if shot_objects:
                        return card_snapshot(snapshot_b64, shot_objects, lines, (1, 1))
                    if by_shot and snapshot_found:
                        # Чёрные зоны: объект в них событием не является, и
                        # рамка на нём вводит оператора в заблуждение —
                        # припаркованная машина в зоне игнорирования
                        # обводилась вместо той, из-за которой записано
                        # событие.
                        zones = cfg.ignore_zones if cfg is not None else ()
                        visible = [item for item in snapshot_found
                                   if not in_ignore_zone(item.get("bbox"), zones)]
                        expected_bbox = to_fraction(focus_bbox, frame_size)
                        focus_at = pick_focus(object_class, expected_bbox,
                                              visible)
                        if focus_at is None:
                            # Не понятно, какой из объектов снимка — наш:
                            # лучше без рамок, чем рамка на чужой машине.
                            visible = []
                        objects = []
                        for idx, item in enumerate(visible):
                            objects.append({
                                "bbox": item["bbox"],
                                "label": snapshot_card.object_label(
                                    item.get("object_class")),
                                "focus": idx == focus_at,
                            })
                        return card_snapshot(snapshot_b64, objects, lines, (1, 1))
                    objects = []
                    for obj in frame_objects:
                        marked = dict(obj)
                        marked["focus"] = obj.get("bbox") == focus_bbox
                        objects.append(marked)
                    return card_snapshot(snapshot_b64, objects, lines, frame_size)

                for ev in events:
                    if snapshot_b64:
                        ev["snapshot_jpeg"] = decorated(
                            ev.get("bbox"), snapshot_card.object_caption(ev),
                            by_shot=True, object_class=ev.get("object_class"))
                    if snapshot_source:
                        # Источник снимка виден в событии: по нему проверяется
                        # на живом стенде, что откат на кадр детекции работает.
                        meta = dict(ev.get("metadata") or {})
                        meta["snapshot_source"] = snapshot_source
                        ev["metadata"] = meta
                    if frame_size is not None:
                        # Размер кадра добавляем к уже собранным метаданным,
                        # не заменяя их: там может лежать признак пересечения
                        # линии.
                        meta = dict(ev.get("metadata") or {})
                        meta["frame_w"], meta["frame_h"] = frame_size
                        ev["metadata"] = meta
                    await nc.publish(f"cameras.{camera_id}.detection",
                                     json.dumps(ev).encode())

                classes = [e["object_class"] for e in events]
                # Разбивку по этапам печатаем только когда распознавание
                # реально шло: иначе строка журнала обрастает нулями на
                # каждом кадре.
                cost = ""
                if face_ms:
                    cost += f", лица {face_ms:.0f} мс"
                if plate_ms:
                    cost += f", номера {plate_ms:.0f} мс"
                logger.info(f"[{camera_id[:8]}] {len(events)} объектов {classes} "
                            f"за {dt_ms:.0f} мс{cost}")

            # Лица и номера отправляются отдельными событиями: они не привязаны
            # к объектам YOLO и живут по своим правилам (порог, справочник).
            #
            # Номера дополнительно проходят проверку повторов: камеры без
            # зоны читают номер с каждого кадра потока, и без неё стоящая
            # машина давала бы событие несколько раз в секунду.
            #
            # Отдельная переменная, а не переприсваивание plate_probes: этот
            # блок — внутри вложенной функции, и присваивание превратило бы
            # внешнюю переменную в локальную, сломав чтение (проверено на
            # живом запуске: воркер падал с «cannot access local variable»).
            plate_to_send = plate_probes
            if plate_to_send and cfg is not None:
                # Сначала отмечаем видимость (см. mark_plate_seen), потом уже
                # решаем, выдавать ли событие.
                for p in plate_to_send:
                    config_store.mark_plate_seen(camera_id, p.text, cfg)
                plate_to_send = [
                    p for p in plate_to_send
                    if not config_store.plate_reported_recently(camera_id, p.text, cfg)
                ]
            # Рамки лиц на карточке — по самому снимку: рамка из кадра
            # детекции (субпоток) на снимке основного потока уезжает мимо
            # лица. Не нашлось лицо на снимке — карточка строится по
            # объектам снимка (человек), а не по чужой рамке.
            face_cards = await asyncio.to_thread(
                face_shot_objects, snapshot_b64, face_probes,
                face_holder.get() if face_holder is not None else None)
            await publish_recognition(
                nc, camera_id, "face", face_probes,
                [decorated(getattr(p, "bbox", None), snapshot_card.face_caption(p),
                            by_shot=True, shot_objects=face_cards[i])
                 for i, p in enumerate(face_probes)],
                frame_size)
            await publish_recognition(
                nc, camera_id, "plate", plate_to_send,
                [decorated(getattr(p, "bbox", None), snapshot_card.plate_caption(p))
                 for p in plate_to_send],
                frame_size)

        if want_snapshot:
            asyncio.create_task(emit(True))
        else:
            await emit(False)

    async def worker():
        while True:
            try:
                msg = await sub.next_msg(timeout=1)
                if msg:
                    await handle_frame(msg)
            except asyncio.TimeoutError:
                # Пустой интервал ожидания кадров — это норма, а не ошибка
                continue
            except Exception as e:
                # ErrTimeout из nats-py не наследуется от asyncio.TimeoutError,
                # поэтому отличаем его по имени типа
                if type(e).__name__ in ("ErrTimeout", "TimeoutError"):
                    continue
                logger.error(f"Worker error: {e}")
                await asyncio.sleep(1)

    worker_task = asyncio.create_task(worker()) if detector is not None else None
    batch_task = asyncio.create_task(batch_worker()) if detector is not None else None
    if detector is not None:
        asyncio.create_task(batch_stats())

    async def report_episodes():
        """Пишет в журнал, сколько событий свернулось в эпизоды.

        Без этой строки эффект от эпизодов нечем проверить: по журналу видно
        только отдельные события, и непонятно, экономит ли схема записи или
        молча гасит нужное.
        """
        while True:
            await asyncio.sleep(600)
            stats = episodes.stats()
            logger.info(
                f"эпизоды: начато {stats['episodes']}, "
                f"повторов подавлено {stats['suppressed']}, "
                f"объектов в памяти {stats['keys']}")

    episode_task = asyncio.create_task(report_episodes())

    # Быстрый поток кадров зоны номера.
    #
    # Публикуется отдельной темой: кадры идут 5 раз в секунду и содержат
    # только зону поиска номера. Здесь запускается ТОЛЬКО распознавание
    # номеров — детекция объектов для этих кадров не нужна, поэтому
    # обработчик отдельный и дешёвый.
    plate_sub = await nc.subscribe("cameras.*.plate_frame")
    logger.info("Subscribed to cameras.*.plate_frame")

    # Пауза между распознаваниями одной камеры на кадрах зоны, секунды.
    #
    # Кадры зоны идут 5 раз в секунду на каждую камеру с включёнными номерами.
    # Одно распознавание стоит по замеру около 0,2 с, а с несколькими
    # вариантами подготовки и несколькими кандидатами — до 0,6 с. Четыре
    # камеры давали 20 кадров в секунду при пропускной способности около
    # двух, очередь не разбиралась, и NATS выбрасывал кадры: в журнале это
    # выглядело как 800 сообщений «slow consumer» за три минуты.
    #
    # Пропускать соседние кадры не вредно: номер виден на нескольких кадрах
    # подряд, и прочитать самый свежий достаточно. Так очередь не растёт,
    # а свежесть кадра (по ней и читается номер) не теряется. Значение можно
    # поднять, если распознавание перестанет успевать, и опустить, если
    # быстрые машины стали проскакивать между попытками.
    plate_interval = float(os.getenv("PLATE_OCR_INTERVAL", "0.5"))
    # Частота распознавания тоже задаётся со страницы «Детекция»: раньше
    # значение из базы разбиралось, но здесь бралось только из окружения.
    if engines.source == "настройки сервера" and engines.plate_interval > 0:
        plate_interval = engines.plate_interval
    # Печатаем действующие значения: без этого при разборе «номер не
    # распознаётся» не видно, какое число кадров подтверждения и какая пауза
    # реально применяются (раньше настройки со страницы не доходили вовсе).
    logger.info(
        f"номера: подтверждение по {plate_confirm.confirm_frames} кадр(ам), "
        f"пауза распознавания {plate_interval:.2f} с")
    plate_last_try: dict[str, float] = {}

    async def handle_plate_frame(payload: bytes, now: float):
        if len(payload) < 40:
            return
        camera_id = payload[:36].decode("ascii", errors="ignore").strip()
        cfg = config_store.get(camera_id) if config_store else None
        plate_rec = plate_holder.get() if plate_holder is not None else None
        if cfg is None or not cfg.wants_plates or plate_rec is None:
            return

        # Проверка паузы идёт до разбора картинки: отброшенный кадр не должен
        # стоить даже декодирования JPEG. Проверка и запись времени идут без
        # ожиданий подряд, поэтому гонки между воркерами не возникает —
        # до первого await обработчик работает целиком.
        now = time.monotonic()
        if now - plate_last_try.get(camera_id, 0.0) < plate_interval:
            return
        plate_last_try[camera_id] = now

        img = cv2.imdecode(np.frombuffer(payload[36:], np.uint8), cv2.IMREAD_COLOR)
        if img is None:
            return

        try:
            fmt = build_plate_format(cfg)
            # Зона уже вырезана публикатором, повторно не обрезаем.
            # Атрибутику машины не спрашиваем: кадр обрезан границей
            # зоны, и движок читал бы машину с обрезка — атрибуты
            # вышли бы правдоподобной выдумкой.
            t_detect = time.perf_counter()
            probes = await asyncio.to_thread(
                plate_rec.detect, img, [], fmt, vehicle_attrs=False)
            # Сколько кадр зоны стоил и что на нём нашлось — в журнал по
            # отладке: без этих чисел «номер пропустили» неотличимо от
            # «кадр зоны вообще не успел разобраться».
            logger.debug(
                f"[{camera_id[:8]}] зона номера: {(time.perf_counter() - t_detect) * 1000:.0f} мс, "
                f"найдено {len(probes)}")
        except Exception as e:
            logger.debug(f"[{camera_id[:8]}] сбой распознавания номера: {e}")
            return

        if not probes:
            # Пустой кадр — тоже наблюдение: он гасит группы камеры.
            # Иначе сильное чтение пережидало бы неопределённо долгую
            # паузу (машина уехала, камера встала) и «дотягивалось» до
            # следующего похожего номера уже другой машины.
            plate_confirm.feed(camera_id, [], now)
            return

        # Отмечаем видимость номера ещё до подтверждения по кадрам: пока
        # машина в кадре, запись не должна устаревать по паузе — иначе тот же
        # стоящий во дворе номер приносит событие заново (см. mark_plate_seen).
        for p in probes:
            config_store.mark_plate_seen(camera_id, p.text, cfg)

        # Номер должен прочитаться на нескольких кадрах подряд.
        #
        # Кадры зоны идут 2,5 раза в секунду, машина стоит в кадре
        # несколько секунд — настоящий номер даёт одну и ту же строку
        # подряд. Текстура (доски, забор) тоже может «прочитаться», но
        # соседние кадры дают разные строки: например на паллете подряд
        # выходили '77452', '38', '09'. Без этого требования одиночное
        # срабатывание сразу становилось событием и запускало запись
        # видео, в которой никакой машины нет.
        confirmed = plate_confirm.feed(camera_id, probes, now)
        if not confirmed:
            logger.debug(f"[{camera_id[:8]}] номер не подтверждён кадрами: "
                         f"{[p.text for p in probes]}")
            return
        # Группа отдаёт лучшее чтение с его уверенностью; рамка и
        # атрибуты — от зонда текущего кадра. Направление движения
        # номера пойдёт в метаданные события отдельно.
        probes = [cp.probe for cp in confirmed]
        plate_directions = {cp.probe.text: cp.direction for cp in confirmed}

        # Один номер — одно событие, пока машина не уехала.
        #
        # Именно здесь, а не в момент отправки: снимок события берётся из
        # основного потока запросом к публикатору, и делать его для события,
        # которое не будет отправлено, — лишняя работа на ровном месте.
        probes = [p for p in probes
                  if not config_store.plate_reported_recently(camera_id, p.text, cfg)]
        if not probes:
            return

        # Кадр зоны вырезан по границе зоны, и атрибутику машины с него не
        # считают (см. detect выше). Берём признаки с полных кадров камеры:
        # они копятся для детекции объектов, и машина на них целиком.
        if cfg.vehicle_attributes:
            try:
                await refine_vehicle_attrs(camera_id, probes, plate_rec)
            except Exception as e:
                logger.debug(f"[{camera_id[:8]}] уточнение атрибутов: {e}")

        snapshot_b64 = None
        # Полный кадр и место, куда вставлен кадр зоны: нужны и после блока
        # съёмки — по ним пересчитываются координаты рамки для карточки.
        full = None
        patch_rect = None
        if send_snapshot and cfg.save_snapshots:
            # Снимок делаем с ПОЛНОГО кадра основного потока, а не с кадра
            # зоны: зона — это вырезка, по ней не видно ни машины целиком,
            # ни обстановки. Свежий кадр зоны вставляем в сохранённый
            # полный кадр — так на снимке и весь кадр, и номер на месте.
            #
            # Полный кадр приходит по запросу к публикатору: кадр детекции
            # берётся из субпотока и для снимка мелок. Если запрос не
            # удался, берём последний кадр детекции — номер в событии
            # важнее качества снимка.
            # Ждём снимок под общим ограничением и с коротким таймаутом:
            # пока задача ждёт, она занимает место разбора кадра зоны, а
            # кадры зоны идут 2,5 раза в секунду и не должны копиться.
            async with snapshot_jobs:
                full_b64 = await request_snapshot(camera_id, 3.0)
            if full_b64:
                try:
                    raw = base64.b64decode(full_b64)
                    full = cv2.imdecode(np.frombuffer(raw, dtype=np.uint8),
                                        cv2.IMREAD_COLOR)
                except Exception:
                    full = None
            if full is None:
                full = last_frame.get(camera_id)
            snapshot_frame = full if full is not None else img
            if full is not None:
                box = zone_box(cfg.plate_zone or [])
                if box:
                    fh, fw = full.shape[:2]
                    x1, y1 = max(0, int(box[0] * fw)), max(0, int(box[1] * fh))
                    x2, y2 = min(fw, int(box[2] * fw)), min(fh, int(box[3] * fh))
                    if x2 > x1 and y2 > y1:
                        patch = cv2.resize(img, (x2 - x1, y2 - y1))
                        snapshot_frame = full.copy()
                        snapshot_frame[y1:y2, x1:x2] = patch
                        patch_rect = (x1, y1, x2, y2)
            jpeg = detector.encode_jpeg(snapshot_frame)
            if jpeg:
                snapshot_b64 = base64.b64encode(jpeg).decode("ascii")

        # Карточка события: рамка номера, увеличенный вырез и подписи.
        # Рамка пришла из кадра зоны, а снимок — полный кадр (в него вставлен
        # тот же кадр зоны), поэтому её координаты пересчитываются под снимок.
        snapshots = None
        if snapshot_b64:
            snapshots = []
            for p in probes:
                bbox = getattr(p, "bbox", None)
                shot_bbox = bbox
                size_for_bbox = None
                if patch_rect is not None:
                    zx1, zy1, zx2, zy2 = patch_rect
                    iw, ih = img.shape[1], img.shape[0]
                    sx = (zx2 - zx1) / iw if iw else 1.0
                    sy = (zy2 - zy1) / ih if ih else 1.0
                    if isinstance(bbox, dict) and bbox:
                        shot_bbox = {
                            "x": zx1 + float(bbox.get("x", 0.0)) * sx,
                            "y": zy1 + float(bbox.get("y", 0.0)) * sy,
                            "w": float(bbox.get("w", 0.0)) * sx,
                            "h": float(bbox.get("h", 0.0)) * sy,
                        }
                elif full is None:
                    # Снимок — сам кадр зоны: его координаты и есть координаты
                    # рамки.
                    size_for_bbox = (img.shape[1], img.shape[0])
                snapshots.append(card_snapshot(
                    snapshot_b64,
                    [{"bbox": shot_bbox, "label": p.text, "focus": True}],
                    snapshot_card.plate_caption(p),
                    size_for_bbox,
                ))
        await publish_recognition(nc, camera_id, "plate", probes, snapshots,
                                  plate_directions=plate_directions)

    async def plate_worker(worker_id: int):
        """Забирает кадры зоны из очереди и передаёт их на разбор.
        Воркер намеренно НЕ занимается распознаванием сам. Пока он ждёт
        Tesseract, он не вызывает next_msg, очередь подписки растёт, и NATS
        начинает выбрасывать кадры с ошибкой slow consumer — так терялись
        кадры, когда воркеров было три, а распознавание занимало секунды.
        Здесь воркер только забирает сообщение и сразу возвращается к
        очереди: это дёшево и не зависит от того, сколько стоит разбор.
        """
        nonlocal plate_in_flight
        while True:
            try:
                msg = await plate_sub.next_msg(timeout=1)
                if msg is None:
                    continue
                if plate_in_flight >= plate_parse_limit:
                    # Все места заняты разбором: кадр отбрасываем, не
                    # занимая воркер. Так очередь не растёт, а следующий
                    # кадр придёт через десятые доли секунды — номер виден
                    # на нескольких кадрах подряд (см. PLATE_OCR_INTERVAL).
                    # Счётчик отброшенных нужен при разборе «номер
                    # пропустили»: без него по журналу не видно, что кадры
                    # зоны не доходили до распознавания.
                    plate_dropped[0] += 1
                    if plate_dropped[0] % 100 == 1:
                        logger.debug(
                            f"кадры зоны не разобраны: все {plate_parse_limit} "
                            f"мест заняты, отброшено {plate_dropped[0]}")
                    continue
                plate_in_flight += 1
                # Время приёма кадра задаёт его порядок в памяти
                # подтверждения: разбор идёт параллельно и заканчивается
                # не по порядку, а направление движения номера считается
                # по порядку камеры, а не по порядку окончания OCR.
                asyncio.create_task(
                    parse_plate_frame(msg.data, time.monotonic()))
            except asyncio.TimeoutError:
                continue
            except Exception as e:
                if type(e).__name__ in ("ErrTimeout", "TimeoutError"):
                    continue
                logger.error(f"Plate worker {worker_id} error: {e}")
                await asyncio.sleep(1)

    async def parse_plate_frame(payload: bytes, now: float):
        """Разбор одного кадра зоны: счётчик занятости ведётся здесь."""
        nonlocal plate_in_flight
        try:
            await handle_plate_frame(payload, now)
        except Exception as e:
            logger.error(f"разбор кадра зоны: {e}")
        finally:
            plate_in_flight -= 1

    # Сколько кадров зоны разбирается одновременно.
    #
    # Это предел не для красоты, а из замеров: кадр с кандидатами стоит до
    # 1 с, а кадры идут 2,5 раза в секунду с каждой камеры. Разбирать все
    # кадры невозможно, поэтому лишние отбрасываются сразу. Ограничение
    # выше числа слотов OCR (OCR_PARALLEL = 4), чтобы ожидающие задачи не
    # занимали воркеров зря.
    plate_parse_limit = int(os.getenv("PLATE_PARSE_LIMIT", "6"))
    plate_in_flight = 0
    # Сколько кадров зоны отброшено из-за занятых мест (см. plate_worker).
    plate_dropped = [0]

    # Воркеров больше, чем кадров в разборе: пока часть занята, остальные
    # успевают забирать кадры из очереди. Меньшее число воркеров и было
    # причиной выбрасывания кадров.
    plate_workers = int(os.getenv("PLATE_WORKERS", "6"))
    # Воркеры зоны нужны, только когда распознавание номеров включено:
    # иначе они ждали бы кадров, которые никто не читает.
    plate_tasks = (
        [asyncio.create_task(plate_worker(i)) for i in range(plate_workers)]
        if enable_plates else []
    )
    logger.info(f"Запущено воркеров распознавания номеров: {plate_workers}")

    # Конвейер детекции звука. Работает параллельно видео-аналитике:
    # у него свои настройки, своя частота и свои подписки на потоки.
    # Отсутствие модели не мешает основной детекции — пайплайн
    # просто завершится с предупреждением.
    audio_task = None
    if config_store is not None and enable_audio:
        pipeline = AudioPipeline(
            nats_client=nc,
            config_store=config_store,
            go2rtc_host=go2rtc_host,
            model_path=os.getenv("AUDIO_MODEL_PATH", ""),
            voice_embedder=voice_embedder,
            # Класс «Речь» от YAMNet уступает место настоящим фразам
            # Whisper — но только пока распознаватель жив.
            speech_ready=lambda: asr is not None and asr.available,
        )
        audio_task = asyncio.create_task(pipeline.run())

    # Конвейер распознавания речи. Отдельный от детекции звука: свой флаг
    # в настройках камеры (detect_speech), свой распознаватель (Whisper —
    # тот же, что у голосовых в Telegram) и своя цена, поэтому он включён
    # только там, где микрофон рядом с говорящим.
    speech_task = None
    if (config_store is not None and asr is not None
            and os.getenv("ENABLE_SPEECH", "true").strip().lower()
            not in ("0", "false", "no", "off")):
        # Эмбеддер голоса создан выше (он же обслуживает ai.speaker.embed):
        # конвейер речи берёт его, чтобы подписывать фразы говорящим.
        speech_pipeline = SpeechPipeline(
            nats_client=nc,
            config_store=config_store,
            recognizer=asr,
            go2rtc_host=go2rtc_host,
            language=os.getenv("SPEECH_LANGUAGE", ""),
            embedder=speaker_embedder,
        )
        speech_task = asyncio.create_task(speech_pipeline.run())

    def plates_report() -> tuple[str, str, list[str]]:
        """Устройства, модели и замечания по номерам на текущий момент."""
        if plate_holder is None:
            return "", "", []
        detector_path = (engines.plate_detector_model or os.getenv(
            "PLATE_DETECTOR_MODEL", "/app/models/plate_yolov8n.pt"))
        ocr_name = engines.plate_ocr_engine or plate_ocr_engine()
        # Стадии считают в разных рантаймах, поэтому устройство у каждой своё.
        stages = {}
        if not detector_path.lower().endswith(".xml"):
            stages["детектор"] = (plates_device, plates_note)
        if ocr_name != "ocr3":
            stages["OCR"] = onnx_device(plates_device)
        recognizer = plate_holder.get()
        if recognizer is not None:
            stages.update(recognizer.ov_state())
        devices = ", ".join(f"{d} ({stage})" for stage, (d, _) in stages.items())
        notes = [f"номера, {stage}: {note}" for stage, (_, note) in stages.items() if note]
        return (devices or "модели ещё не загружены",
                f"{os.path.basename(detector_path)} + {ocr_name}", notes)

    # Отчёт о том, что удалось поднять на самом деле. Пишем в базу: страница
    # «Детекция» показывает его рядом с выбором оператора, чтобы настройка
    # «считать на видеокарте» не выглядела исполненной, когда исполнить её
    # не удалось — нет драйвера, не хватило памяти, нет провайдера в образе.
    def send_report(plates):
        plates_dev, plates_model, plates_notes = plates
        return report_runtime(db_url, {
            "cuda_available": cuda_ok,
            "cuda_name": cuda_name,
            "engines": {
                "objects": {
                    "enabled": detector is not None,
                    "device": objects_device if detector is not None else "",
                    "model": model_path,
                    "detail": objects_note or "",
                },
                "faces": {
                    "enabled": face_holder is not None,
                    # Устройство берём фактическое: лица считает onnxruntime, а
                    # его провайдер не тот же, что у torch (см. onnx_device).
                    "device": faces_real if face_holder is not None else "",
                    "model": "buffalo_l",
                    "detail": (faces_real_note or faces_note
                               or ("" if face_holder is not None else "выключено в настройках")),
                },
                "plates": {
                    "enabled": plate_holder is not None,
                    "device": plates_dev,
                    "model": plates_model,
                    "detail": ("; ".join(plates_notes)
                               or ("" if plate_holder is not None
                                   else "выключено в настройках")),
                    # Что можно выбрать в интерфейсе: только то, что есть на
                    # диске у детектора (он один видит свои каталоги моделей).
                    "ocr_models": available_ocr_models(),
                    "detector_models": available_plate_detectors(),
                },
                "audio": {
                    "enabled": audio_task is not None,
                    # TFLite считает только на процессоре: показывать выбор
                    # устройства здесь было бы обманом.
                    "device": "cpu",
                    "model": "yamnet",
                    "detail": "" if audio_task is not None else "выключено в настройках",
                },
            },
            "warnings": [n for n in (objects_note, faces_note, *plates_notes) if n],
        })

    async def watch_report():
        # Модели номеров грузятся на первом кадре и могут сменить устройство
        # уже в работе, поэтому одного отчёта при старте мало.
        sent = None
        while True:
            plates = plates_report()
            if plates != sent and await asyncio.to_thread(send_report, plates):
                sent = plates
            await asyncio.sleep(15)

    report_task = asyncio.create_task(watch_report())

    logger.info("AI Detector running. Ctrl+C to stop.")
    try:
        if worker_task is not None:
            await worker_task
        else:
            # Все движки выключены: конвейер кадров не запущен, но процесс
            # должен жить — иначе контейнер перезапускался бы по кругу.
            # Настройки вступят в силу после перезапуска (кнопка на странице).
            await asyncio.Event().wait()
    except asyncio.CancelledError:
        pass
    finally:
        for task in plate_tasks:
            task.cancel()
        episode_task.cancel()
        report_task.cancel()
        if audio_task is not None:
            audio_task.cancel()
        if speech_task is not None:
            speech_task.cancel()
        await nc.close()
        logger.info("AI Detector stopped")


if __name__ == "__main__":
    signal.signal(signal.SIGINT, lambda s, f: sys.exit(0))
    signal.signal(signal.SIGTERM, lambda s, f: sys.exit(0))
    asyncio.run(main())
