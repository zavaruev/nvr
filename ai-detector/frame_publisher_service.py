"""
Frame Publisher — сервис публикации кадров для AI-детектора.

Берёт список камер из PostgreSQL, раз в N секунд вытаскивает по одному кадру
из RTSP-субпотока через ffmpeg и публикует его в NATS (тема cameras.<id>.frame).

Формат сообщения: camera_id (36 байт, дополнен пробелами) + JPEG.
Такой же формат читает ai-detector/main.py.

Переменные окружения:
  DATABASE_URL   — строка подключения к PostgreSQL (обязательно)
  NATS_URL       — адрес NATS (по умолчанию nats://nats:4222)
  FRAME_INTERVAL — период опроса камеры в секундах (по умолчанию 1.0)
  FRAME_WIDTH    — ширина кадра для детекции (по умолчанию 960, 0 = без ресайза)
  CAMERA_RELOAD  — период перечитывания списка камер, сек (по умолчанию 60)
  FFMPEG_TIMEOUT — таймаут одного захвата кадра, сек (по умолчанию 10)
"""

import asyncio
import base64
import json
import logging
import os
import re
import select
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from urllib.parse import quote, urlsplit, urlunsplit

import psycopg2
from nats.aio.client import Client as NATS

# Прямоугольник зоны номеров считает общий модуль: то же условие нужно
# детектору, чтобы решить, искать ли номера на полном кадре. Разошедшиеся
# условия дали бы молчаливый отказ распознавания (см. plate_zone.py).
#
# Импорт необязательный: без него видна только часть сервиса, но проверить
# разбор готового потока ffmpeg (split_rtsp_frames) можно и в другом образе.
try:
    from plate_zone import zone_box
except ImportError:  # pragma: no cover — при отладке вне образа публикатора
    zone_box = None

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger("frame-publisher")

# Периодические ошибки одной камеры не должны засорять лог: жалуемся редко
FAILURE_LOG_EVERY = 30
# Сколько неудач подряд считать признаком нерабочего субпотока. Кадры идут
# раз в секунду, поэтому пять — это около пяти секунд ожидания.
FALLBACK_AFTER = 5

# Частота кадров для камер, за которыми включено PTZ-слежение.
#
# При редких кадрах трекер узнаёт о смещении цели с задержкой, а за это
# время человек уходит с края кадра — ведение срывается в поиск.
#
# Значение 4, а не 5: субпоток Vivotek SD9364 (`live4.sdp`) отдаёт ровно
# 5 кадров/с (замер 07.12.2026, ffmpeg: 30 кадров за 6 с), и запрос ровно 5
# приводил к регулярным «кадр не получен» с уходом на основной поток 1080p
# при 60 к/с. Один кадр в секунду оставляем как запас на дрожание сети.
PTZ_DETECT_FPS = 4.0


def internal_stream_url(cam: dict, sub: bool) -> str:
    """Адрес потока внутри go2rtc вместо прямого подключения к камере.

    Зачем это нужно. Камеры ограничивают число одновременных RTSP-сессий,
    и OpenIPC отвечает `453 Live memory budget is full`, когда лимит
    исчерпан. До этой правки publisher открывал СВОИ сессии к камере:
    отдельно на кадры детекции, отдельно на быстрый поток номеров и
    отдельно на снимки. Вместе с записью архива и просмотром в браузере
    это упиралось в лимит камеры, и новый зритель не мог подключиться —
    поток «долго грузился» или не запускался вовсе.

    go2rtc уже держит поток камеры и умеет раздавать его многим
    потребителям. Поэтому publisher читает его внутренний поток:
    сессий к камере больше не прибавляется.

    Пустой GO2RTC_RTSP означает «работать напрямую»: так остаётся
    работоспособной установка без медиасервера (например, при отладке).
    """
    base = os.getenv("GO2RTC_RTSP", "").strip()
    if not base:
        return ""
    base = base.removeprefix("rtsp://").rstrip("/")
    name = cam["id"] if not sub else f"{cam['id']}_sub"
    return f"rtsp://{base}/{name}"


def build_rtsp_url(stream_url: str, username: str, password: str) -> str:
    """Подставляет логин/пароль в RTSP-URL, если их там ещё нет.

    У части камер учётные данные уже вшиты в URL — тогда ничего не меняем.
    Пароль кодируется через quote, т.к. может содержать @, : и другие символы.
    """
    if not username or not password:
        return stream_url

    parts = urlsplit(stream_url)
    if parts.username:  # креды уже есть в URL
        return stream_url

    host = parts.hostname or ""
    if parts.port:
        host = f"{host}:{parts.port}"
    netloc = f"{quote(username, safe='')}:{quote(password, safe='')}@{host}"

    return urlunsplit((parts.scheme, netloc, parts.path, parts.query, parts.fragment))


def split_rtsp_frames(data: bytes) -> list[bytes]:
    """Делит вывод ffmpeg на отдельные JPEG по маркерам начала и конца.

    Зачем: при разборе готового файла (в отличие от однокадрового захвата)
    ffmpeg может отдать несколько кадров за запуск — при накопленном буфере
    go2rtc после переключения на основной поток. Недописанный последний кадр
    отбрасывается: без маркера FFD9 его размер неизвестен.
    """
    frames = []
    pos = 0
    while True:
        start = data.find(b"\xff\xd8", pos)
        if start < 0:
            break
        end = data.find(b"\xff\xd9", start)
        if end < 0:
            break
        frames.append(data[start:end + 2])
        pos = end + 2
    return frames


def grab_frame(url: str, width: int, timeout: float,
               crop: tuple[int, int, int, int] | None = None) -> bytes | None:
    """Забирает один кадр из RTSP и возвращает JPEG-байты.

    crop — прямоугольник в долях кадра (x1, y1, x2, y2 от 0 до 1).
    Применяется для быстрого потока распознавания номеров: кадрируем зону
    до масштабирования, чтобы ffmpeg не тратил время на лишние пиксели,
    а номер занимал в кадре больше места.
    """
    filters = []
    if crop is not None:
        # crop=w:h:x:y — размеры и смещение в пикселях. Точные размеры кадра
        # заранее неизвестны, поэтому задаём через выражения iw/ih.
        x1, y1, x2, y2 = crop
        w_expr = f"iw*{x2 - x1:.6f}"
        h_expr = f"ih*{y2 - y1:.6f}"
        x_expr = f"iw*{x1:.6f}"
        y_expr = f"ih*{y1:.6f}"
        filters.append(f"crop={w_expr}:{h_expr}:{x_expr}:{y_expr}")
    if width:
        filters.append(f"scale={width}:-2")

    cmd = [
        "ffmpeg",
        "-rtsp_transport", "tcp",
        # Принудительно TCP: при UDP потеря пакетов даёт артефакты кадра,
        # а при обрыве сети поток молча ждёт до общего таймаута subprocess.
        "-rtsp_flags", "prefer_tcp",
        # Не буферизовать поток: нужен первый кадр как можно раньше.
        # Снимок берётся в момент события, и каждая лишняя секунда сдвигает
        # объект или убирает его из кадра.
        #
        # ВАЖНО: -probesize и -analyzeduration здесь не задавать. Проверено
        # на живых камерах: с `-probesize 32768 -analyzeduration 0` ffmpeg
        # не отдаёт ни одного кадра (0 байт) и снимок события теряется —
        # остаётся только кадр детекции из субпотока.
        "-fflags", "nobuffer",
        "-flags", "low_delay",
        "-i", url,
        "-frames:v", "1",
    ]
    if filters:
        cmd += ["-vf", ",".join(filters)]
    cmd += [
        # q:v 2 — максимальное качество JPEG (шкала 2..31, меньше — лучше).
        # Было 4: снимок события выглядел мягким, хотя камера отдаёт
        # детали. Размер кадра растёт, но снимки делаются только на
        # события, а не на каждый кадр.
        "-q:v", "2",
        "-f", "image2",
        "-vcodec", "mjpeg",
        "-an",
        "-loglevel", "error",
        "pipe:1",
    ]
    try:
        proc = subprocess.run(cmd, capture_output=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        return None

    data = proc.stdout
    # Закрываем кадр по границе маркера, а не по последнему байту вывода.
    #
    # При переключении на основной поток go2rtc отдаёт уже накопленный буфер
    # 4К: ffmpeg успевает записать в трубу следующий кадр, и data больше не
    # заканчивается на FFD9. Раньше такой набор отбрасывался (а если он был
    # больше лимита NATS — в журнал уходило «maximum payload exceeded»),
    # хотя поток исправен и первый кадр в наборе целый.
    start = data.find(b"\xff\xd8")
    if start < 0:
        return None
    end = data.find(b"\xff\xd9", start)
    if end < 0:
        return None
    return data[start:end + 2]


# Адреса HTTP-снимка у разных прошивок. Порядок — по распространённости
# в этом парке: OpenIPC (Majestic) отдаёт /image.jpg, дальше Dahua,
# Hikvision и Vivotek.
SNAPSHOT_PATHS = (
    "/image.jpg",
    "/cgi-bin/snapshot.cgi",
    "/ISAPI/Streaming/channels/101/picture",
    "/cgi-bin/viewer/video.jpg",
)


# Какой адрес снимка сработал у камеры: ip -> путь.
#
# Порядок путей в SNAPSHOT_PATHS общий, а у Hikvision рабочий адрес
# последний: без этой памяти каждый снимок тратил бы два лишних запроса с
# 404, а снимок нужен через секунду после события.
_SNAPSHOT_PATH_CACHE: dict[str, str] = {}


def _digest_opener(user: str, password: str, host: str):
    """Открыватель urllib с Digest-авторизацией.

    Часть прошивок (Hikvision 192.168.1.55) на Basic отвечает 401 и просит
    Digest. Проверено на живом оборудовании 21.12.2026: на тот же адрес
    `/ISAPI/Streaming/channels/101/picture` с Digest приходит 200 и 227 КБ
    JPEG, а с Basic — 401.
    """
    manager = urllib.request.HTTPPasswordMgrWithDefaultRealm()
    manager.add_password(None, f"http://{host}", user, password)
    return urllib.request.build_opener(
        urllib.request.HTTPDigestAuthHandler(manager),
        urllib.request.HTTPBasicAuthHandler(manager),
    )


def http_snapshot(cam: dict, timeout: float = 3.0) -> bytes | None:
    """Снимок одним HTTP-запросом к камере.

    Зачем не RTSP. Замер 09.12.2026 на живых камерах: готовый JPEG камера
    отдаёт за 0,1 с и в полном разрешении, а тот же кадр через RTSP
    ждётся 8 с — go2rtc и ffmpeg ждут ключевой кадр, а GOP у камер
    большой. Все снимки событий упирались в таймаут 6 с и подменялись
    кадром детекции из субпотока.

    Ошибка или не-JPEG ответ — это норма: у части прошивок такого
    адреса нет, тогда остаются RTSP-пути.
    """
    ip = str(cam.get("ip") or "").strip()
    if not ip:
        return None
    user = str(cam.get("username") or "")
    password = str(cam.get("password") or "")
    auth = base64.b64encode(f"{user}:{password}".encode()).decode()
    digest_opener = None
    cached = _SNAPSHOT_PATH_CACHE.get(ip)
    paths = [cached] + [p for p in SNAPSHOT_PATHS if p != cached] if cached \
        else list(SNAPSHOT_PATHS)

    for path in paths:
        url = f"http://{ip}{path}"
        try:
            req = urllib.request.Request(url, headers={"Authorization": "Basic " + auth})
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                if resp.status != 200:
                    continue
                data = resp.read(8 << 20)
        except urllib.error.HTTPError as e:
            if e.code != 401:
                continue
            # Камера просит Digest-авторизацию: повторяем запрос через
            # открыватель, который умеет её вести (без этого Hikvision .55
            # оставался без быстрого снимка вообще).
            try:
                if digest_opener is None:
                    digest_opener = _digest_opener(user, password, ip)
                with digest_opener.open(url, timeout=timeout) as resp:
                    if resp.status != 200:
                        continue
                    data = resp.read(8 << 20)
            except Exception:
                continue
        except Exception:
            continue
        if data[:2] == b"\xff\xd8":
            # Запоминаем рабочий адрес, чтобы следующий снимок начать с него.
            _SNAPSHOT_PATH_CACHE[ip] = path
            return data
    return None


class FFmpegStream:
    """Непрерывный поток кадров из RTSP одной командой ffmpeg.

    Зачем не grab_frame: каждое подключение к RTSP занимает около 1,5 секунды
    (рукопожатие, выбор профиля, буферизация). При частых кадрах это
    становится узким местом — замер на живой камере показал 0,7 кадра в
    секунду вместо ожидаемых пяти.

    Здесь ffmpeg подключается ОДИН раз и пишет кадры подряд в трубу, а мы
    читаем их потоком. Замер на той же камере: 4,4 кадра в секунду, то есть
    в шесть раз быстрее.
    """

    # Размер JPEG не превышает долей мегабайта; ограничение защищает от
    # накопления памяти, если ffmpeg отдаст мусор вместо картинки.
    MAX_FRAME_BYTES = 4 << 20

    # Сколько секунд разрешено разбирать накопленную очередь кадров за один
    # вызов, сек. Две секунды — это десятки кадров при обычной частоте, и
    # при этом поток не держит остальные камеры: чтение идёт в общем пуле.
    DRAIN_MAX_SEC = 2.0

    def __init__(self, url: str, width: int,
                 crop: tuple[float, float, float, float] | None,
                 fps: float, reconnect_delay: float = 2.0,
                 timeout: float = 10.0):
        self.url = url
        self.width = width
        self.crop = crop
        self.fps = fps
        self.reconnect_delay = reconnect_delay
        # Таймаут открытия потока и чтения сокета, сек. Потолок для кадра
        # зоны номера — 10 с: первый кадр на 4К декодируется небыстро, но
        # дольше ждать бессмысленно, поток всё равно будет перезапущен.
        self.timeout = timeout
        self._proc: subprocess.Popen | None = None
        self._buffer = bytearray()
        self._restarts = 0
        # Счётчик выброшенных устаревших кадров: по нему видно в журнале,
        # что поток отставал и очередь сбрасывалась.
        self._stale_skipped = 0
        self._last_skip_log = 0.0
        # Адрес без пароля — только он попадает в журнал.
        self._safe_url = re.sub(r"//[^@/]+@", "//***@", url)

    def _build_cmd(self) -> list[str]:
        filters = []
        # Частоту задаём первым фильтром: ffmpeg сам отбрасывает лишние кадры,
        # поэтому нагрузка не зависит от частоты потока камеры.
        filters.append(f"fps={self.fps}")
        if self.crop is not None:
            x1, y1, x2, y2 = self.crop
            filters.append(
                f"crop=iw*{x2 - x1:.6f}:ih*{y2 - y1:.6f}:iw*{x1:.6f}:ih*{y1:.6f}"
            )
        if self.width:
            filters.append(f"scale={self.width}:-2")
        return [
            "ffmpeg",
            # Потоки декодера. По умолчанию ffmpeg берёт их по числу ядер —
            # на 40-ядерной машине это 40 потоков и 190–680 МБ памяти на
            # процесс (замер 05.12.2026). С двумя потоками тот же поток
            # занимает 96 МБ, а картинка 704×576 декодируется с запасом.
            "-threads", "2",
            "-rtsp_transport", "tcp",
            # Принудительно TCP: при UDP потеря пакетов даёт артефакты, а
            # при обрыве сети поток молча ждёт до общего таймаута.
            "-rtsp_flags", "prefer_tcp",
            # Не буферизовать: кадры нужны сразу, а не пачкой на выходе.
            "-fflags", "nobuffer",
            "-flags", "low_delay",
            "-i", self.url,
            "-vf", ",".join(filters),
            "-q:v", "4",
            "-f", "image2pipe",
            "-vcodec", "mjpeg",
            "-an",
            "-loglevel", "error",
            "pipe:1",
        ]

    def start(self):
        """Запускает ffmpeg, если он ещё не работает."""
        if self._proc is not None and self._proc.poll() is None:
            return
        self._buffer.clear()
        # bufsize=-1 (буферизация по умолчанию) нужен, чтобы stdout был
        # BufferedReader с методом read1. При bufsize=0 Python отдаёт
        # FileIO без read1, и чтение кадра падает с AttributeError.
        self._proc = subprocess.Popen(
            self._build_cmd(),
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )

    def restart(self):
        """Перезапускает ffmpeg: поток мог оборваться на стороне камеры."""
        self.stop()
        self._restarts += 1
        time.sleep(self.reconnect_delay)
        self.start()

    def stop(self):
        """Останавливает ffmpeg. Безопасно вызывать повторно."""
        if self._proc is None:
            return
        try:
            self._proc.kill()
            self._proc.wait(timeout=3)
        except Exception:
            pass
        self._proc = None

    def read_frame(self, timeout: float = 10.0) -> bytes | None:
        """Читает один JPEG-кадр из потока — самый свежий из готовых.

        Возвращает None, если ffmpeg завершился или не отдал кадр за отведённое
        время — вызывающий код перезапускает поток.
        """
        frame = self._read_one(timeout)
        if frame is None:
            return None
        return self._drain_to_newest(frame)

    def _drain_to_newest(self, newest: bytes) -> bytes:
        """Забирает из трубы всё, что уже готово, и отдаёт последний кадр.

        Зачем. У постоянного потока нет предела по задержке: труба копит
        кадры, и если читатель отстал хоть раз (перезапуск камеры, пауза
        публикации, загрузка машины), отставание остаётся НАВСЕГДА — ffmpeg
        продолжает писать впереди, а мы читаем ту же очередь. Замер
        12.12.2026 на живом стенде: кадр камеры 192.168.1.8 приходил в
        детектор на 86 секунд позже реальности при полностью исправном
        потоке (свежий кадр от go2rtc — 2 с), а на другой камере — 8 с.
        Именно это и выглядит как «рамка появляется с задержкой и стоит не
        там, где объект».

        Дозабор «что готово прямо сейчас» сбрасывает очередь: лишние кадры
        выбрасываются, дальше в детектор идёт свежий. Ограничение по времени
        нужно, чтобы разбор большой очереди не задерживал остальные камеры:
        остаток доберётся следующим вызовом.
        """
        stdout = self._proc.stdout if self._proc is not None else None
        if stdout is None:
            return newest

        dropped = 0
        deadline = time.monotonic() + self.DRAIN_MAX_SEC
        while time.monotonic() < deadline:
            try:
                ready, _, _ = select.select([stdout], [], [], 0)
            except (OSError, ValueError):
                break
            if not ready:
                break
            chunk = stdout.read1(65536)
            if not chunk:
                break
            self._buffer.extend(chunk)
            while True:
                end = self._buffer.find(b"\xff\xd9")
                if end < 0:
                    break
                candidate = bytes(self._buffer[: end + 2])
                del self._buffer[: end + 2]
                start = candidate.find(b"\xff\xd8")
                if start >= 0:
                    newest = candidate[start:]
                    dropped += 1

        if dropped > 1:
            self._stale_skipped += dropped - 1
            # Пишем не на каждый кадр: при большой очереди строк было бы
            # столько же, сколько выброшенных кадров.
            now = time.monotonic()
            if now - self._last_skip_log > 30:
                self._last_skip_log = now
                logger.warning(
                    f"{self._safe_url}: очередь кадров сброшена, "
                    f"пропущено {dropped - 1} устаревших кадров "
                    f"(всего {self._stale_skipped})")
        return newest

    def _read_one(self, timeout: float = 10.0) -> bytes | None:
        """Читает один JPEG-кадр из потока, не заглядывая дальше него."""
        if self._proc is None or self._proc.poll() is not None:
            return None
        stdout = self._proc.stdout
        if stdout is None:
            return None

        deadline = time.monotonic() + timeout
        while True:
            if len(self._buffer) > self.MAX_FRAME_BYTES:
                # Мусор вместо JPEG: сбрасываем буфер и начинаем заново.
                self._buffer.clear()
                return None

            # Ищем маркер конца JPEG (FFD9) и отдаём всё до него включительно.
            end = self._buffer.find(b"\xff\xd9")
            if end >= 0:
                frame = bytes(self._buffer[: end + 2])
                del self._buffer[: end + 2]
                # Кадр должен начинаться с FFD8: иначе потеряли синхронизацию
                # и отдали бы обрезанную картинку.
                start = frame.find(b"\xff\xd8")
                if start < 0:
                    continue
                return frame[start:]

            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None

            # Ждём данные небольшими порциями, чтобы не задерживать
            # обработку остальных камер.
            try:
                ready, _, _ = select.select([stdout], [], [], min(remaining, 0.5))
            except (OSError, ValueError):
                return None
            if not ready:
                continue
            chunk = stdout.read1(65536)
            if not chunk:
                return None
            self._buffer.extend(chunk)

    @property
    def restarts(self) -> int:
        return self._restarts


def load_cameras(db_url: str) -> list[dict]:
    """Читает камеры с заполненным субпотоком (для детекции берём именно его).

    Вместе с камерой забираем зону поиска номеров: для камер с включённым
    распознаванием номеров кадры публикуются чаще и только по этой зоне.
    """
    with psycopg2.connect(db_url) as conn:
        with conn.cursor() as cur:
            cur.execute("""
                SELECT c.id::text, c.name,
                       COALESCE(NULLIF(c.sub_stream, ''), NULLIF(c.main_stream, ''), c.rtsp_url) AS stream,
                       COALESCE(NULLIF(c.main_stream, ''), c.rtsp_url) AS main_stream,
                       COALESCE(c.settings->>'username', '') AS username,
                       COALESCE(c.settings->>'password', '') AS password,
                       -- IP нужен для HTTP-снимка: камера отдаёт готовый
                       -- JPEG одним запросом за десятые доли секунды,
                       -- без ожидания ключевого кадра в RTSP.
                       COALESCE(c.ip, '') AS ip,
                       -- Зона номеров нужна для быстрого потока кадров.
                       COALESCE(d.plate_zone, '[]'::jsonb) AS plate_zone,
                       COALESCE(d.plate_zone, '[]'::jsonb) <> '[]'::jsonb
                           AND 'plate' = ANY(COALESCE(d.detect_types, ARRAY[]::text[]))
                           AND COALESCE(d.enabled, false) AS wants_plates,
                       -- Детекция включена для камеры. Кадры нужны только
                       -- ей: подписчик cameras.*.frame один — детектор,
                       -- и камеры без настроек он всё равно выбрасывает.
                       COALESCE(d.enabled, false) AS wants_detection,
                       -- Включено ли PTZ-слежение: таким камерам нужен
                       -- более частый поток кадров.
                       COALESCE((c.settings->'ptz_track'->>'enabled')::boolean, false)
                           AS wants_tracking,
                       -- Из какого потока брать кадры детекции. Решается
                       -- для каждой камеры отдельно: субпоток дешевле, но
                       -- на нём не всякую цель разобрать.
                       COALESCE(d.detect_source, 'auto') AS detect_source
                FROM cameras c
                LEFT JOIN detection_settings d ON d.camera_id = c.id
                WHERE COALESCE(NULLIF(c.sub_stream, ''), NULLIF(c.main_stream, ''), c.rtsp_url) IS NOT NULL
                  -- Выключенные камеры не публикуются: для них не запускается
                  -- ни одного процесса ffmpeg, то есть снята и нагрузка на
                  -- камеру, и работа декодирования на процессоре.
                  AND c.enabled
                ORDER BY c.created_at
            """)
            return [
                {"id": r[0], "name": r[1], "stream": r[2], "main_stream": r[3],
                 "username": r[4], "password": r[5], "ip": r[6],
                 "plate_zone": r[7], "wants_plates": r[8],
                 "wants_detection": r[9], "wants_tracking": r[10],
                 "detect_source": r[11]}
                for r in cur.fetchall()
            ]


class FramePublisher:
    def __init__(self, db_url: str, nats_url: str, interval: float,
                 width: int, reload_every: float, ffmpeg_timeout: float,
                 plate_interval: float = 0.2, plate_width: int = 640,
                 plate_main_width: int = 0, snapshot_width: int = 1920,
                 snapshot_parallel: int = 3, snapshot_timeout: float = 6.0,
                 frame_parallel: int = 8):
        self.db_url = db_url
        self.nats_url = nats_url
        self.interval = interval
        self.width = width
        self.reload_every = reload_every
        # Последний применённый источник кадров по камере. Нужен, чтобы
        # смена настройки в карточке применялась без перезапуска сервиса:
        # задача камеры пересоздаётся, когда источник меняется.
        self.sources: dict[str, str] = {}
        # Применённая зона номеров по камерам: по ней видно, что оператор
        # перерисовал зону и поток вырезки надо пересоздать. Без этого новая
        # зона действовала только после перезапуска сервиса — и выглядело
        # это как «поправил зону, а номера не читаются».
        self.plate_zones: dict[str, tuple[float, float, float, float] | None] = {}
        self.ffmpeg_timeout = ffmpeg_timeout
        # Снимки событий «по запросу»: детектор просит кадр основного
        # потока, а мы отдаём его отдельным сообщением.
        #
        # Так сделано из-за противоречия между качеством снимка и расходом
        # процессора. Кадры для детекции выгодно брать из субпотока
        # (704×576 вместо 4К — декодирование дешевле на порядок), но
        # снимок события из субпотока получается мыльным. Поэтому кадр
        # основного потока берётся не постоянно для каждой камеры, а
        # только тогда, когда событие действительно произошло.
        self.snapshot_width = snapshot_width
        # Предел одновременных снимков. Событие — редкое явление, но при
        # всплеске (машина и группа людей сразу) десяток одновременных
        # декодирований 4К снова загрузил бы процессор: очередь разбирается
        # по мере освобождения мест, а детектор при ожидании получает
        # старый кадр своей детекции.
        self.snapshot_parallel = max(1, snapshot_parallel)
        self.snapshot_timeout = snapshot_timeout
        # Семафор создаётся при старте: до первого запуска цикла событий
        # asyncio.Semaphore() не привязан к loop.
        self.snapshot_sem: asyncio.Semaphore | None = None
        # Сколько чтений кадров может идти одновременно.
        #
        # Раньше это был предел одновременных захватов: кадр брался
        # запуском отдельного ffmpeg, и 24 процесса разом съедали память
        # контейнера. Теперь у каждой камеры один постоянный ffmpeg (см.
        # _camera_loop), и величина задаёт размер пула чтения.
        self.frame_parallel = max(1, frame_parallel)
        # Пул чтения кадров из постоянных потоков.
        #
        # Чтение кадра — это select по трубе ffmpeg в отдельном потоке, и
        # таких чтений столько же, сколько камер. Общий пул asyncio
        # (32 потока) делят с ними ещё снимки событий и кадры зоны номеров,
        # а ожидание там длинное; отдельный пул не даёт камерам встать в
        # очередь за снимком 4К.
        self.read_pool = ThreadPoolExecutor(max_workers=max(8, frame_parallel * 4),
                                            thread_name_prefix="frames")
        # Быстрый поток для распознавания номеров: чаще и по зоне.
        self.plate_interval = plate_interval
        self.plate_width = plate_width
        # Ширина кадра номеров, когда он берётся из основного потока.
        # 0 — отдавать без уменьшения: на удалении номер должен занимать
        # не меньше сотни пикселей по ширине, иначе OCR читать нечего.
        self.plate_main_width = plate_main_width
        # Частота кадров зоны. Отдельно от интервала: интервал задаёт
        # таймаут чтения, а fps — частоту съёма внутри ffmpeg.
        self.plate_fps = max(1.0, 1.0 / plate_interval if plate_interval > 0 else 5.0)
        # Таймаут чтения одного кадра зоны. Первому кадру нужно время на
        # подключение к камере (около 1,5 с), а последующим — не больше
        # интервала; берём с запасом, чтобы поток не перезапускался зря.
        #
        # Для кадров из основного потока запас увеличен: 4К декодируется
        # небыстро, и прежние 5 секунд приводили к перезапуску потока
        # примерно раз в минуту.
        self.plate_read_timeout = max(10.0, plate_interval * 10)

        self.nc: NATS | None = None
        self.cameras: list[dict] = []
        self.tasks: dict[str, asyncio.Task] = {}
        # Счётчики для сдержанного логирования: id -> (сбоев, последняя ошибка)
        self.failures: dict[str, int] = {}
        self.last_error: dict[str, str] = {}
        self.published: dict[str, int] = {}

    async def start(self):
        self.nc = NATS()
        await self.nc.connect(self.nats_url, max_reconnect_attempts=-1)
        logger.info(f"подключился к NATS: {self.nats_url}")

        self.snapshot_sem = asyncio.Semaphore(self.snapshot_parallel)
        snapshots = asyncio.create_task(self._snapshot_loop())

        await self.refresh_cameras()

        reloader = asyncio.create_task(self._reload_loop())
        monitor = asyncio.create_task(self._stats_loop())
        try:
            await asyncio.gather(reloader, monitor)
        finally:
            snapshots.cancel()
            for t in self.tasks.values():
                t.cancel()

    async def _snapshot_loop(self):
        """Отдаёт кадр основного потока по запросу детектора.

        Детектор шлёт cameras.<id>.snapshot_req, а получает кадр в теме
        cameras.<id>.snapshot. Отдельная тема, а не общая cameras.<id>.frame:
        кадры детекции продолжают идти своим чередом, и событие не может
        «потерять» свой снимок в общем потоке.
        """
        sub = await self.nc.subscribe("cameras.*.snapshot_req")
        logger.info("Subscribed to cameras.*.snapshot_req")
        while True:
            try:
                msg = await sub.next_msg(timeout=1)
            except Exception as e:
                if type(e).__name__ in ("TimeoutError", "ErrTimeout"):
                    continue
                logger.error(f"приём запроса снимка: {e}")
                await asyncio.sleep(1)
                continue
            if msg is None:
                continue
            asyncio.create_task(self._handle_snapshot_req(msg))

    async def _handle_snapshot_req(self, msg):
        """Один запрос снимка: взять кадр основного потока и ответить."""
        try:
            req = json.loads(msg.data.decode("utf-8"))
        except Exception:
            return
        cam_id = str(req.get("camera_id") or "").strip()
        req_id = str(req.get("req_id") or "").strip()
        if not cam_id or not req_id:
            return

        cam = next((c for c in self.cameras if c["id"] == cam_id), None)
        if cam is None:
            await self._publish_snapshot(cam_id, req_id, None)
            return

        # Основной поток: если его нет в базе, берём основной адрес камеры —
        # для событий лучше подойдёт любой поток, чем отсутствие снимка.
        #
        # Порядок источников важен. Замер на живых камерах (09.12.2026):
        # кадр через go2rtc приходит за 8,5 с — он отдаёт клиенту картинку
        # только после ключевого кадра, — а напрямую с камеры за 1,4 с.
        # Таймаут запроса 6 с, поэтому снимок через go2rtc успевал только
        # изредка, а в остальных случаях детектор брал кадр субпотока
        # (704 px). При этом лимит RTSP-сессий у камер общий, поэтому
        # прямой адрес пробуем первым только на время снимка и сразу
        # закрываем соединение; если не вышло — идём через go2rtc.
        urls = []
        direct = build_rtsp_url(cam.get("main_stream") or cam.get("stream"),
                               cam["username"], cam["password"])
        if direct:
            urls.append(direct)
        internal = internal_stream_url(cam, sub=False)
        if internal and internal != direct:
            urls.append(internal)
        if not urls:
            await self._publish_snapshot(cam_id, req_id, None)
            return
        width = self.snapshot_width if self.snapshot_width else 0

        jpeg = None
        if self.snapshot_sem is not None:
            async with self.snapshot_sem:
                # Сначала HTTP: это десятые доли секунды и полное
                # разрешение камеры, без ожидания ключевого кадра.
                jpeg = await asyncio.to_thread(http_snapshot, cam)
                if not jpeg:
                    for url in urls:
                        jpeg = await asyncio.to_thread(
                            grab_frame, url, width, self.snapshot_timeout
                        )
                        if jpeg:
                            break
        await self._publish_snapshot(cam_id, req_id, jpeg)

    async def _publish_snapshot(self, cam_id: str, req_id: str, jpeg: bytes | None):
        payload = {
            "req_id": req_id,
            "camera_id": cam_id,
            "jpeg": base64.b64encode(jpeg).decode("ascii") if jpeg else None,
        }
        try:
            await self.nc.publish(f"cameras.{cam_id}.snapshot",
                                  json.dumps(payload).encode())
        except Exception as e:
            logger.warning(f"[{cam_id[:8]}] отправка снимка: {e}")

    async def refresh_cameras(self):
        """Перечитывает список камер и запускает/останавливает воркеры."""
        try:
            cameras = await asyncio.to_thread(load_cameras, self.db_url)
        except Exception as e:
            logger.error(f"не удалось прочитать камеры из БД: {e}")
            return

        wanted = {c["id"]: c for c in cameras}

        # Останавливаем воркеры камер, которых больше нет.
        #
        # В self.tasks ключи двух видов: сам id камеры и «id:plate» — быстрый
        # поток кадров зоны номера. Сравнивать с набором камер надо только
        # базовую часть ключа: иначе суффиксная задача каждый цикл выглядит
        # как «камера удалена», её отменяют и тут же создают заново, а вместе
        # с ней заново подключается ffmpeg — около полутора секунд кадры зоны
        # не публикуются. Машина, проехавшая зону в это окно, остаётся без
        # распознанного номера, и по логу это выглядит как «детектор не
        # сработал», хотя поток просто перезапускался.
        for key in list(self.tasks):
            cam_id = key.split(":", 1)[0]
            if cam_id not in wanted:
                self.tasks.pop(key).cancel()
                self.sources.pop(cam_id, None)
                self.plate_zones.pop(cam_id, None)
                logger.info(f"[{cam_id[:8]}] камера удалена — публикация остановлена")

        # Запускаем воркеры для новых камер.
        #
        # Только для камер с ВКЛЮЧЁННОЙ детекцией: подписчик
        # cameras.*.frame один — детектор, и кадры камеры без настроек он
        # выбрасывает, не тратя GPU. До 05.12.2026 кадры публиковались для
        # всех: из 19 живых камер настройки были у 7, то есть две трети
        # работы публикатора и процессора уходили в мусор. Побочный эффект —
        # включение детекции подхватывается при следующем перечитывании
        # списка камер (CAMERA_RELOAD, минута).
        #
        # FRAME_PUBLISH_ALL=1 возвращает прежнее поведение: кадры публикуются
        # для всех включённых камер (нужно, если к теме добавится другой
        # подписчик, например внешняя аналитика).
        publish_all = os.getenv("FRAME_PUBLISH_ALL", "0").strip().lower() in (
            "1", "true", "yes")
        skipped = 0
        for cam_id, cam in wanted.items():
            if not publish_all and not cam.get("wants_detection"):
                skipped += 1
                continue
            # Смена источника кадров в карточке камеры должна работать без
            # перезапуска сервиса: адрес потока задан ffmpeg при старте,
            # поэтому задачу пересоздаём.
            applied = self.sources.get(cam_id)
            now_source = (cam.get("detect_source") or "auto").strip().lower()
            if cam_id in self.tasks and applied is not None and applied != now_source:
                self.tasks.pop(cam_id).cancel()
                logger.info(f"[{cam_id[:8]}] {cam['name']}: источник кадров "
                            f"сменён ({applied} → {now_source}), поток "
                            f"перезапускается")
            if cam_id not in self.tasks:
                self.tasks[cam_id] = asyncio.create_task(self._camera_loop(cam))
                self.sources[cam_id] = now_source
                logger.info(f"[{cam_id[:8]}] {cam['name']}: публикация запущена")
        if skipped:
            logger.info(f"кадры не публикуются для {skipped} камер без "
                        f"включённой детекции (FRAME_PUBLISH_ALL=1 отключает "
                        f"это правило)")

        # Быстрый поток кадров для распознавания номеров.
        #
        # Машина проезжает зону за 2-3 секунды, а обычный поток идёт раз в
        # секунду: шанс поймать её в кадре невелик. Для камер с включённым
        # распознаванием номеров публикуем кадры чаще и только по зоне —
        # номер занимает в таком кадре заметно больше места.
        for cam_id, cam in wanted.items():
            key = f"{cam_id}:plate"
            now_zone = zone_box(cam.get("plate_zone") or [])
            applied_zone = self.plate_zones.get(cam_id)
            # Оператор перерисовал зону номеров — вырезка ffmpeg строится по
            # ней один раз при запуске, поэтому поток пересоздаём: иначе до
            # перезапуска сервиса кадры режутся по старой зоне.
            if key in self.tasks and applied_zone is not None and applied_zone != now_zone:
                self.tasks.pop(key).cancel()
                logger.info(
                    f"[{cam_id[:8]}] {cam['name']}: зона номеров изменена, "
                    f"поток перезапускается"
                )
            if cam.get("wants_plates") and key not in self.tasks:
                self.tasks[key] = asyncio.create_task(self._plate_loop(cam))
                self.plate_zones[cam_id] = now_zone
                logger.info(
                    f"[{cam_id[:8]}] {cam['name']}: быстрый поток номеров запущен "
                    f"({self.plate_fps:.0f} кадров/с)"
                )
            elif not cam.get("wants_plates") and key in self.tasks:
                self.tasks.pop(key).cancel()
                self.plate_zones.pop(cam_id, None)

        self.cameras = cameras
        logger.info(f"камер в работе: {len(wanted)}, потоков: {len(self.tasks)}")

    async def _plate_loop(self, cam: dict):
        """Быстрый цикл публикации кадров зоны номера.

        Публикует в отдельную тему cameras.<id>.plate_frame — детектор
        обрабатывает её распознаванием номеров, не запуская детекцию
        объектов заново.

        Использует непрерывный поток ffmpeg, а не одиночные кадры: каждое
        подключение к RTSP занимает около 1,5 секунды, и при частых кадрах
        это давало 0,7 кадра в секунду вместо нужных пяти.
        """
        cam_id = cam["id"]
        # Источник кадров для номеров.
        #
        # "sub" — дополнительный поток: дешевле, но номер в нём мелкий.
        # "main" — основной поток: нужен там, где машины проезжают вдали.
        # Проверено на камере .87: в субпотоке номер занимает 25 px и OCR
        # читать нечего, в основном потоке — около 120 px, и номер читается.
        source = os.getenv("PLATE_SOURCE_STREAM", "sub").strip().lower()
        use_main = source == "main" and bool(cam.get("main_stream"))
        # Сначала внутренний поток go2rtc — он не открывает ещё одну
        # сессию к камере. Прямой адрес остаётся запасным вариантом для
        # установки без медиасервера.
        url = internal_stream_url(cam, sub=not use_main)
        if not url:
            if use_main:
                url = build_rtsp_url(cam["main_stream"], cam["username"], cam["password"])
            else:
                url = build_rtsp_url(cam["stream"], cam["username"], cam["password"])
        width = self.plate_main_width if use_main else self.plate_width
        crop = zone_box(cam.get("plate_zone") or [])
        if crop is None:
            logger.warning(
                f"[{cam_id[:8]}] зона номеров не задана — быстрый поток не запущен"
            )
            return

        stream = FFmpegStream(url, width, crop, fps=self.plate_fps,
                              timeout=min(self.plate_read_timeout, 10.0))
        stream.start()
        logger.info(
            f"[{cam_id[:8]}] {cam['name']}: поток номеров запущен "
            f"({self.plate_fps:.0f} кадров/с, зона "
            f"{crop[0]:.2f},{crop[1]:.2f}..{crop[2]:.2f},{crop[3]:.2f})"
        )

        fails = 0
        try:
            while True:
                # Таймаут чтения заметно больше интервала кадров: первому
                # кадру нужно время на подключение к камере (около 1,5 с),
                # и при коротком таймауте поток перезапускался бы по кругу.
                jpeg = await asyncio.to_thread(
                    stream.read_frame, self.plate_read_timeout
                )
                if jpeg is None:
                    fails += 1
                    if fails == 1 or fails % FAILURE_LOG_EVERY == 0:
                        logger.warning(
                            f"[{cam_id[:8]}] {cam['name']}: кадр зоны не получен "
                            f"({fails} раз подряд, перезапусков {stream.restarts})"
                        )
                    await asyncio.to_thread(stream.restart)
                    continue

                if fails:
                    logger.info(f"[{cam_id[:8]}] {cam['name']}: поток номеров восстановлен")
                fails = 0

                payload = cam_id.encode().ljust(36) + jpeg
                try:
                    await self.nc.publish(f"cameras.{cam_id}.plate_frame", payload)
                    self.published[f"{cam_id}:plate"] = (
                        self.published.get(f"{cam_id}:plate", 0) + 1
                    )
                except Exception as e:
                    logger.warning(f"[{cam_id[:8]}] публикация кадра номера: {e}")
        finally:
            stream.stop()

    async def _reload_loop(self):
        while True:
            await asyncio.sleep(self.reload_every)
            await self.refresh_cameras()

    def _detect_fps(self, cam: dict) -> float:
        """Частота кадров для детекции этой камеры.

        По умолчанию — общий интервал. Камерам с включённым PTZ-слежением
        частоту поднимаем: при одном кадре в секунду трекер узнаёт о
        смещении цели слишком поздно и теряет её.
        """
        base = max(0.1, 1.0 / self.interval) if self.interval > 0 else 1.0
        if cam.get("wants_tracking"):
            return max(base, PTZ_DETECT_FPS)
        return base

    async def _camera_loop(self, cam: dict):
        """Цикл одной камеры: взять кадр → опубликовать → подождать интервал."""
        cam_id = cam["id"]
        # Кадры для детекции берём из СУБПОТОКА.
        #
        # Раньше кадры брались из основного потока, потому что из того же
        # кадра делался снимок события. Но на 24 камерах это обходилось
        # слишком дорого: основной поток — 1920×1080, а на части камер и
        # 4К, и его декодирование занимало почти 14 ядер процессора, тогда
        # как видеокарта простаивала. Субпоток камер парка — 704×576,
        # детекция объектов и лиц на нём работает, а декодирование дешевле
        # на порядок.
        #
        # Качество снимка при этом не теряется: кадр основного потока
        # детектор запрашивает отдельно и только на время события
        # (см. _snapshot_loop) — постоянной нагрузки «на всякий случай» нет.
        source = os.getenv("DETECT_SOURCE_STREAM", "sub").strip().lower()
        # Выбор камеры важнее общего правила: у одной субпоток 704x576 и
        # детекция на нём работает, у другой объекты мелкие и нужен
        # основной поток, даже если это дороже по процессору.
        cam_source = (cam.get("detect_source") or "auto").strip().lower()
        if cam_source == "main":
            use_main = True
        elif cam_source == "sub":
            use_main = False
        else:
            use_main = source == "main" and bool(cam.get("main_stream"))
        # Внутренний поток go2rtc: он уже подключён к камере и раздаёт
        # кадры многим потребителям, поэтому не занимает новую сессию.
        url = internal_stream_url(cam, sub=not use_main)
        if not url:
            if use_main:
                url = build_rtsp_url(cam["main_stream"], cam["username"], cam["password"])
            else:
                url = build_rtsp_url(cam["stream"], cam["username"], cam["password"])
        # Адрес основного потока — запасной вариант.
        #
        # Второго потока может не быть вовсе: камера .81 на запрос
        # субпотока отвечает «Stream not found», и кадров от неё нет
        # совсем. Одна такая камера стоит нескольких ядер процессора, но
        # камера без детекции хуже, поэтому при устойчивых отказах
        # возвращаемся к основному потоку.
        main_url = internal_stream_url(cam, sub=False)
        if cam_source == "sub":
            # Камера просила строго субпоток: молча переводить её на
            # основной нельзя — именно этого владелец и хотел избежать.
            main_url = ""
        if not main_url and source != "main" and cam.get("main_stream"):
            main_url = build_rtsp_url(cam["main_stream"], cam["username"], cam["password"])
        # Не логируем URL целиком — в нём пароль
        safe_url = re.sub(r"//[^@/]+@", "//***@", url)

        # Кадры берём из ПОСТОЯННОГО потока, а не запуском ffmpeg на кадр.
        #
        # Раньше на каждый кадр запускался отдельный ffmpeg (grab_frame), и
        # подключение к RTSP (около 1,5 с) было дороже самого кадра. Замер
        # 05.12.2026 на живом сервере: 19 камер отдавали 2,5 кадра в секунду,
        # то есть 0,13 кадра/с на камеру вместо одного, а детектор получал
        # 0,85 кадра/с и не мог набрать пакет. Один постоянный ffmpeg стоит
        # 2,4% ядра (замер по /proc: 55 тиков за 15 с при fps=1) и отдаёт
        # ровно заданную частоту, поэтому 24 камеры — это 0,6 ядра.
        #
        # Частоту задаёт сам ffmpeg фильтром fps, поэтому цикл не спит: как
        # только кадр прочитан, публикуем и сразу читаем следующий. Так между
        # кадрами нет накопления задержки, которое было бы, если поток
        # выдавал больше кадров, чем мы читаем.
        fps = self._detect_fps(cam)

        # Кадры низкой частоты берём готовым JPEG с самой камеры, а не
        # непрерывным декодированием.
        #
        # Постоянный ffmpeg декодирует ВЕСЬ входной поток (25 кадров/с
        # основного потока 1920×1080), хотя детекции нужен один кадр в
        # секунду: на стенде с семью камерами это было ~160% ядра на
        # публикатор (замер docker stats, декабрь 2026). Камера отдаёт
        # снимок /image.jpg за 0,1-0,3 с в полном разрешении (см.
        # http_snapshot), и тот же кадр для детекции не хуже
        # декодированного. Снимок события при этом по-прежнему берётся
        # отдельно из основного потока — см. _snapshot_loop.
        #
        # Условие по частоте: HTTP-запрос занимает заметную долю
        # периода, поэтому быстрее ~1,5 кадров/с надёжнее остаётся
        # постоянный ffmpeg (PTZ-камеры с их 4 кадрами/с сюда не
        # попадают). Три неудачи подряд прекращают попытки: у части
        # прошивок адреса снимка нет вовсе, и камера уходит на
        # прежний RTSP-путь ниже. Отключается FRAME_HTTP_SNAPSHOT=0.
        if (os.getenv("FRAME_HTTP_SNAPSHOT", "1").strip().lower()
                in ("1", "true", "yes", "on")
                and fps <= 1.5 and cam.get("ip")):
            period = 1.0 / fps if fps > 0 else 1.0
            logger.info(f"[{cam_id[:8]}] {cam['name']}: кадры детекции — "
                        f"http-снимок с камеры ({fps:.1f} кадров/с)")
            http_fails = 0
            while True:
                started = time.monotonic()
                jpeg = await asyncio.get_running_loop().run_in_executor(
                    self.read_pool, http_snapshot, cam, 2.0)
                if jpeg is not None:
                    if http_fails:
                        logger.info(
                            f"[{cam_id[:8]}] {cam['name']}: http-снимок "
                            f"восстановлен")
                    http_fails = 0
                    self.failures[cam_id] = 0
                    payload = cam_id.encode().ljust(36) + jpeg
                    try:
                        await self.nc.publish(
                            f"cameras.{cam_id}.frame", payload)
                    except Exception as e:
                        logger.warning(
                            f"[{cam_id[:8]}] публикация не удалась: {e}")
                    else:
                        self.published[cam_id] = (
                            self.published.get(cam_id, 0) + 1)
                    # Период держим от начала запроса, а не от конца:
                    # иначе медленная камера уезжала бы всё реже
                    # номинальной частоты.
                    await asyncio.sleep(max(
                        0.0, period - (time.monotonic() - started)))
                    continue

                http_fails += 1
                self.failures[cam_id] = self.failures.get(cam_id, 0) + 1
                if http_fails == 1:
                    logger.warning(
                        f"[{cam_id[:8]}] {cam['name']}: http-снимок не "
                        f"получен, повторяю")
                if http_fails >= 3:
                    logger.warning(
                        f"[{cam_id[:8]}] {cam['name']}: http-снимок "
                        f"недоступен — детекция переведена на RTSP-поток")
                    break
                await asyncio.sleep(period)

        stream = FFmpegStream(url, self.width, None, fps=fps,
                              timeout=self.ffmpeg_timeout)
        stream.start()
        logger.info(f"[{cam_id[:8]}] {cam['name']}: поток кадров запущен "
                    f"({fps:.1f} кадров/с) {safe_url}")
        fails = 0
        try:
            while True:
                jpeg = await asyncio.get_running_loop().run_in_executor(
                    self.read_pool, stream.read_frame, self.ffmpeg_timeout)

                if jpeg is not None:
                    payload = cam_id.encode().ljust(36) + jpeg
                    try:
                        await self.nc.publish(f"cameras.{cam_id}.frame", payload)
                    except Exception as e:
                        logger.warning(f"[{cam_id[:8]}] публикация не удалась: {e}")
                    else:
                        self.published[cam_id] = self.published.get(cam_id, 0) + 1

                    # После успеха сбрасываем счётчик сбоев и сообщаем о
                    # восстановлении
                    if self.failures.get(cam_id):
                        logger.info(f"[{cam_id[:8]}] {cam['name']}: поток "
                                    f"восстановлен")
                    self.failures[cam_id] = 0
                    fails = 0
                    continue

                # Кадра нет: поток оборвался или камера не отвечает.
                fails += 1
                n = self.failures.get(cam_id, 0) + 1
                self.failures[cam_id] = n
                if fails == 1 or fails % FAILURE_LOG_EVERY == 0:
                    logger.warning(
                        f"[{cam_id[:8]}] {cam['name']}: кадр не получен "
                        f"({fails} раз подряд, перезапусков "
                        f"{stream.restarts}) {safe_url}"
                    )

                # Несколько неудач подряд — субпоток считаем нерабочим и
                # переходим на основной поток. Пересоздаём поток целиком:
                # адрес у ffmpeg задан при запуске.
                if fails >= FALLBACK_AFTER and main_url and url != main_url:
                    url = main_url
                    safe_url = re.sub(r"//[^@/]+@", "//***@", url)
                    self.failures[cam_id] = 0
                    fails = 0
                    logger.warning(
                        f"[{cam_id[:8]}] {cam['name']}: субпоток не отдаёт "
                        f"кадры — детекция переведена на основной поток "
                        f"{safe_url}"
                    )
                    await asyncio.to_thread(stream.stop)
                    stream = FFmpegStream(url, self.width, None, fps=fps,
                                          timeout=self.ffmpeg_timeout)
                    stream.start()
                    continue

                await asyncio.to_thread(stream.restart)
        finally:
            # stop() ждёт завершения процесса до 3 с — уводим в поток, чтобы
            # не задерживать остальные камеры при снятии задачи.
            await asyncio.to_thread(stream.stop)

    async def _stats_loop(self):
        """Раз в минуту пишет, сколько кадров ушло."""
        while True:
            await asyncio.sleep(60)
            # Считаем только камеры: в self.tasks кроме них лежат задачи
            # быстрого потока зоны номера с ключом «id:plate». Пока их
            # учитывали наравне с камерами, в сводке стояло «24/26» и
            # приходилось выяснять, что за лишние две единицы — по такой
            # цифре сразу не видно, все ли камеры работают.
            cam_keys = [key for key in self.tasks if ":" not in key]
            alive = sum(1 for cid in cam_keys if not self.failures.get(cid))
            total = sum(self.published.values())
            logger.info(
                f"статистика: камер активно {alive}/{len(cam_keys)}, "
                f"кадров опубликовано {total}"
            )


async def main():
    db_url = os.getenv("DATABASE_URL", "")
    if not db_url:
        logger.error("не задана переменная DATABASE_URL")
        sys.exit(1)

    publisher = FramePublisher(
        db_url=db_url,
        nats_url=os.getenv("NATS_URL", "nats://nats:4222"),
        interval=float(os.getenv("FRAME_INTERVAL", "1.0")),
        width=int(os.getenv("FRAME_WIDTH", "960")),
        reload_every=float(os.getenv("CAMERA_RELOAD", "60")),
        ffmpeg_timeout=float(os.getenv("FFMPEG_TIMEOUT", "10")),
        # Быстрый поток номеров: 5 кадров в секунду по зоне поиска.
        plate_interval=float(os.getenv("PLATE_FRAME_INTERVAL", "0.2")),
        plate_width=int(os.getenv("PLATE_FRAME_WIDTH", "640")),
        # Кадры номеров из основного потока: ширина 0 — отдавать без
        # уменьшения. Нужно там, где машины проезжают вдали и номер в
        # субпотоке слишком мелкий для распознавания.
        plate_main_width=int(os.getenv("PLATE_FRAME_WIDTH_MAIN", "0")),
        # Снимки событий «по запросу» из основного потока. Ширина 0 —
        # отдавать без уменьшения (4К на камерах, где основной поток 4К).
        # Три одновременных снимка — предел, при котором всплеск событий
        # не выбивает процессор: остальные запросы ждут в очереди.
        snapshot_width=int(os.getenv("SNAPSHOT_WIDTH", "0")),
        snapshot_parallel=int(os.getenv("SNAPSHOT_PARALLEL", "3")),
        frame_parallel=int(os.getenv("FRAME_PARALLEL", "8")),
        snapshot_timeout=float(os.getenv("SNAPSHOT_TIMEOUT", "6")),
    )

    loop = asyncio.get_running_loop()
    stop = asyncio.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, stop.set)

    task = asyncio.create_task(publisher.start())
    logger.info("Frame Publisher запущен")
    await stop.wait()

    logger.info("останавливаюсь...")
    task.cancel()
    try:
        await task
    except asyncio.CancelledError:
        pass
    if publisher.nc:
        await publisher.nc.close()
    logger.info("Frame Publisher остановлен")


if __name__ == "__main__":
    asyncio.run(main())
