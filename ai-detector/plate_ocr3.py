"""Чтение номеров моделью OCR3 — второй движок нейро-OCR.

Включается PLATE_OCR_ENGINE=ocr3; без переменной стек не меняется.
cct-xs-v2-global почти не читает девятый символ у номеров с трёхзначным
регионом (116/154/190): 27.7% верных len-9 против 83.1% у OCR3
(корпус 600 кадров); усечённый номер проходит проверку формата.

Веса и таблица шаблонов в репозиторий не входят, кладутся в том
plate_models в /app/models/ocr3/:
  saved_model.xml + saved_model.bin — инференс;
  patterns_data.json — таблица шаблонов (форматы RU/KZ лежат в
      под-таблице EUROPE — см. _load_patterns).
Принести их можно руками или автоматикой: при заданном
PLATE_OCR3_MODEL_URL ensure_ocr3_model качает файлы в фоне
(раздел «авто-доставка» внизу модуля).
"""
from __future__ import annotations

import hashlib
import json
import logging
import os
import re
import time
import urllib.request
from collections.abc import Callable

import cv2
import numpy as np

logger = logging.getLogger("ai-detector.ocr3")

# --- контракт модели (37 классов) ------------------------------------------
# Классы 0..9 — цифры, 10..35 — буквы a..z, 36 — CTC-бланк.
CHARS = "0123456789abcdefghijklmnopqrstuvwxyz"
BLANK = 36
# Для лучшего класса «0» добавляется вариант-буква «o» чуть слабее:
# без него недостижимы кандидаты вида «X000OO00».
ZERO_CLASS = 0
O_CLASS = 24
# Если у шага один вариант — добавляется второй с вероятностью 0.05.
# Вероятность фиктивная: настоящей у класса нет, а место в кандидате
# занять должен. Классы: 1↔18 — «1»↔«i», 8↔11 — «8»↔«b».
AMBIGUOUS = [(1, 18), (18, 1), (8, 11), (11, 8)]
# Размер входа модели.
INPUT_SIZE = (130, 70)


# --- декодирование (варианты шагов → кандидаты) ----------------------------
def _options(probs: np.ndarray, indices: np.ndarray) -> list[list[tuple[int, float]]]:
    """Лучшие 1–3 класса каждого шага с вероятностями.

    Второй класс — только если он выше 0.05; дальше «0»→«o» и спорные пары.
    """
    # Отсечка 0.05 из исходного декодера модели, замер на корпусе 600
    # кадров сделан с ней: сильнее — перебор ветвится на каждом шаге,
    # слабее — второй класс остаётся шумом и только удлиняет список.
    high_probs = []
    for i, char_prob in enumerate(probs):
        options = []
        for index in (-1, -2):
            if index == -1 or char_prob[indices[i][index]] > 0.05:
                options.append((int(indices[i][index]),
                                float(char_prob[indices[i][index]])))
        if indices[i][-1] == ZERO_CLASS:
            # «o» держится ровно на 0.01 ниже цифры: цифра — первый
            # кандидат, буква — запасной. Значение из исходного
            # декодера модели.
            options.append((O_CLASS, options[0][1] - 0.01))
        if len(options) == 1:
            for a, b in AMBIGUOUS:
                if indices[i][-1] == a:
                    options.append((b, 0.05))
        high_probs.append(options)
    return high_probs


def _candidates(options: list[list[tuple[int, float]]], size: int,
                counter: dict | None = None) -> list[list[tuple[int, float]]]:
    """Развёртка вариантов шагов в кандидаты длиной не меньше size.

    Бланк закрывает путь только при собранных size символах,
    иначе путь продолжается по бланку: модель вставляет пустые
    шаги в начало и середину номера.

    counter — число посещённых узлов перебора (для регрессионного
    теста границ: обход обязан оставаться полиномиальным даже на
    вырожденных вероятностях, когда бланк — второй класс каждого
    шага).
    """
    # Потолок списка результатов держит перебор конечным: копится
    # список кандидатов, а не дерево путей. Значение из исходного
    # декодера модели.
    candidates: list[list[tuple[int, float]]] = []

    def accumulate(rest, candidate=[]):
        if counter is not None:
            counter["nodes"] = counter.get("nodes", 0) + 1
        # Конец пути, если даже все оставшиеся шаги не доберут
        # недостающие символы: шаг добавляет не больше одного.
        # Без этой отсечки «победитель + бланк вторым классом» на
        # каждом из 32 шагов разворачивается в миллиарды путей,
        # которые всё равно не проходят по длине. На результат
        # отсечка не влияет: до размера такие пути дойти не могли.
        if len(candidate) + len(rest) < size:
            return
        if rest:
            head, tail = rest[0], rest[1:]
            for p in head:
                if len(candidates) > 100:
                    break
                # Подряд идущие одинаковые классы НЕ склеиваются —
                # это контракт исходного декодера: двойные знаки
                # («...aa») модель может испустить и без бланка
                # между ними, склейка лишила бы такие чтения
                # кандидатов. Длину и шаблоны режет дальше по
                # конвейеру PlateFormat в recognition.detect.
                if p[0] != BLANK:
                    accumulate(tail, candidate + [p])
                elif len(candidate) >= size:
                    candidates.append(candidate)
                else:
                    accumulate(tail, candidate)
        else:
            if len(candidate) >= size:
                candidates.append(candidate)

    accumulate(options)
    return candidates


def top_candidates(indices: np.ndarray, probs: np.ndarray,
                   size: int, counter: dict | None = None
                   ) -> list[tuple[float, str]]:
    """Кандидаты (score, text) по убыванию score."""
    res = []
    for candidate in _candidates(_options(probs, indices), size, counter):
        score = np.mean([x[1] for x in candidate]) if candidate else 0
        text = "".join(CHARS[x[0]] for x in candidate)
        res.append((round(float(score), 3), text))
    return sorted(res, key=lambda x: x[0], reverse=True)


def ctc_decode(probs: np.ndarray) -> tuple[str, int]:
    """Жадный CTC: argmax по шагам, бланки и повторы выбрасываются.

    Длина — минимальная длина кандидатов.
    """
    seq = []
    prev = -1
    for t in probs.argmax(-1):
        t = int(t)
        if t != BLANK and t != prev:
            seq.append(t)
        prev = t
    return "".join(CHARS[i] for i in seq), len(seq)


# --- шаблоны регионов -------------------------------------------------------
def template_filter(templates: list[re.Pattern],
                    candidates: list[tuple[float, str]]) -> list[tuple[float, str]]:
    """Совпавшие с шаблоном кандидаты, не больше 10.

    Дальше десятого совпадения не просматриваем: ниже по списку
    лежат только менее уверенные кандидаты. Значение из исходного
    декодера модели. Без совпадений возвращается исходный список:
    финальную отбраковку делает PlateFormat в recognition.detect.
    """
    res = []
    for candidate in candidates:
        if len(res) == 10:
            break
        for template in templates:
            if template.match(candidate[1]):
                res.append(candidate)
                break
    return res or candidates


def _load_patterns(patterns_path: str, wire_regions: list[str]) -> dict:
    """Таблица шаблонов; форматы RU/KZ лежат только в под-таблице EUROPE,
    поэтому недостающие регионы берутся оттуда."""
    with open(patterns_path) as f:
        data = json.load(f)
    patterns: dict = data.get("PLATE_PATTERNS", {})
    europe: dict = data.get("EUROPE", {})
    for region in wire_regions:
        if region not in patterns and region in europe:
            patterns[region] = europe[region]
    return patterns


def _regions_for(table: dict, user_region: str) -> list[str]:
    """Навигация по таблице: 'ru', 'by', 'us-ca' и вложенные под-таблицы
    (EUROPE['ru'] вложен ещё раз, EUROPE['kz'] — плоский список)."""
    region = user_region.lower()
    if region in table:
        sub = table[region]
        if isinstance(sub, dict):
            out = []
            for pat in sub.values():
                out.extend(pat if isinstance(pat, list) else [pat])
            return out
        return sub if isinstance(sub, list) else [sub]
    if "-" in region:
        head, sub = region.split("-", 1)
        if head in table:
            sub_table = table[head]
            if isinstance(sub_table, dict):
                if sub in sub_table:
                    pat = sub_table[sub]
                    return pat if isinstance(pat, list) else [pat]
                for value in sub_table.values():
                    if isinstance(value, dict) and sub in value:
                        pat = value[sub]
                        return pat if isinstance(pat, list) else [pat]
    return []


def compile_regions(patterns_path: str, user_regions: list[str]) -> list[re.Pattern]:
    """Компилирует шаблоны запрошенных регионов без дубликатов.

    Пробелы выбрасываются: якоря «^…$» требуют одну непрерывную строку.
    """
    patterns = _load_patterns(patterns_path, user_regions)
    result: list[str] = []
    for user_region in user_regions:
        for pattern in _regions_for(patterns, user_region):
            if pattern not in result:
                result.append(pattern)
    return [re.compile("^%s$" % pattern.replace(" ", "")) for pattern in result]


# --- сам ридер --------------------------------------------------------------
class Ocr3Reader:
    """OpenVINO-инференс OCR3 и декодирование, один вызов read(crop).

    Импорт openvino внутри __init__: тесты бегают без него.
    """

    def __init__(self, model_path: str, patterns_path: str,
                 user_regions: list[str], threshold: float = 0.6):
        # OpenVINO только на CPU: GPU-плагин рассчитан на графику Intel.
        from openvino.runtime import Core

        net = Core().compile_model(model_path, "CPU")
        names = [out.get_any_name() for out in net.outputs]
        # Используется только выход «ocr» [n, 32, 37].
        if "ocr" not in names:
            raise RuntimeError(f"в модели OCR3 нет выхода ocr: {names}")
        self.net = net
        self.ocr_port = net.output(names.index("ocr"))
        self.templates = compile_regions(patterns_path, list(user_regions))
        self.threshold = threshold

    def read(self, crop: np.ndarray,
             accept: Callable[[str], bool] | None = None) -> tuple[str, float]:
        """Кроп BGR → (текст, уверенность); пустое чтение — ("", 0.0).

        accept — правила камеры (шаблон и длина): кандидаты берутся
        по убыванию score, выигрывает первый, который им проходит.
        None — без правил, берётся лучший кандидат. Ошибка инференса
        пробрасывается в recognition._ocr3_read_text.
        """
        if crop is None or crop.shape[0] < 1 or crop.shape[1] < 1:
            return "", 0.0
        # Ресайз 130×70, BGR→RGB, /255 — контракт входа модели.
        rgb = cv2.resize(crop, INPUT_SIZE,
                         interpolation=cv2.INTER_LINEAR)[:, :, ::-1]
        batch = np.ascontiguousarray(rgb.astype(np.float32) / 255.0)[None]
        probs = self.net(batch)[self.ocr_port][0]

        indices = np.argsort(probs, -1)
        _, size = ctc_decode(probs)
        candidates = top_candidates(indices, probs, size)
        # Порог — по лучшему кандидату до всяких фильтров: слабое
        # чтение целиком не засчитано и не пробивается в события
        # через формально подходящего кандидата пониже.
        if candidates and candidates[0][0] < self.threshold:
            return "", 0.0
        if self.templates:
            candidates = template_filter(self.templates, candidates)
        if not candidates:
            return "", 0.0
        if accept is None:
            score, text = candidates[0]
            return text, min(1.0, float(score))
        # Ни одного годного по правилам камеры — пустое чтение:
        # кроп уходит на запасной путь, а не в мусорные события.
        for score, text in candidates:
            if accept(text):
                return text, min(1.0, float(score))
        return "", 0.0


# --- авто-доставка файлов движка --------------------------------------------
def files_complete(model_path: str, patterns_path: str) -> bool:
    """Все ли три файла движка на месте: xml, парный bin и шаблоны.

    Один xml — не готовность: закачка идёт тремя файлами, и xml без
    пары означает «качается», а не «скачано». По тому же критерию
    _ocr3_read_text в recognition.py решает, самоисправится ли
    ошибка загрузки: «отключено до перезапуска» ставится только при
    полном наборе файлов.
    """
    return all(os.path.exists(p) for p in (
        model_path,
        os.path.splitext(model_path)[0] + ".bin",
        patterns_path))


def ocr3_plan() -> list[tuple[str, str]]:
    """Файлы закачки: (имя в источнике, локальный путь).

    Имя в источнике не выводится из локального имени: базовый URL
    отдаёт три канонических файла, а локальные пути настраиваются
    переменными и могут оператором быть переименованы — переименование
    локальных файлов не должно искать под собой переименованные
    удалённые. xml — последним: частично укомплектованный каталог без
    xml не выглядит готовым ни для человека, ни для загрузчика.
    """
    xml = os.getenv("PLATE_OCR3_MODEL", "/app/models/ocr3/saved_model.xml")
    return [
        ("patterns_data.json", os.getenv(
            "PLATE_OCR3_PATTERNS", "/app/models/ocr3/patterns_data.json")),
        ("saved_model.bin", os.path.splitext(xml)[0] + ".bin"),
        ("saved_model.xml", xml),
    ]


def _digest_map() -> dict[str, str]:
    """PLATE_OCR3_SHA256 в виде {имя файла в источнике: хеш}.

    Формат — «имя=хеш» через пробел. Пустая переменная — проверка
    выключена: файлы, принесённые руками, идут без хешей.
    """
    digests: dict[str, str] = {}
    for item in os.getenv("PLATE_OCR3_SHA256", "").split():
        name, sep, value = item.partition("=")
        if sep:
            digests[name] = value
    return digests


def _fetch(url: str, path: str, sha256: str | None) -> bool:
    """Скачивание в два хода: временный файл, потом замена. True — успех.

    Качать сразу в конечное имя нельзя: обрыв связи оставит битый
    файл, а следующий старт принимает существование файла за
    «скачано» и докачивать не будет. Временное имя фиксированное и
    в том же каталоге: os.replace атомарен только внутри одной
    файловой системы, а обрывок прошлой попытки перезаписывается,
    а не копится.
    """
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".part"
    digest = hashlib.sha256()
    try:
        # Таймаут на операцию чтения, а не на закачку целиком: канал
        # может быть медленным, но живым.
        with urllib.request.urlopen(url, timeout=30) as src, \
                open(tmp, "wb") as dst:
            while True:
                chunk = src.read(65536)
                if not chunk:
                    break
                dst.write(chunk)
                digest.update(chunk)
        if sha256 and digest.hexdigest() != sha256:
            # Несовпавший хеш — не сетевой сбой: источник отдаёт не
            # те файлы, повторять бессмысленно. Файл не публикуем,
            # предупреждение называет причину оператору.
            raise ValueError(
                f"ожидали sha256 {sha256}, получили {digest.hexdigest()}")
        os.replace(tmp, path)
        logger.info(f"OCR3: загружен {os.path.basename(path)}")
        return True
    except Exception as e:
        if os.path.exists(tmp):
            os.unlink(tmp)
        logger.warning(f"OCR3: не удалось скачать {url}: {e}")
        return False


def download_missing() -> bool:
    """Один заход закачки недостающих файлов. True — полный набор.

    Выделен из цикла повторов ensure_ocr3_model: одиночный заход
    проверяется в тестах, не дожидаясь пауз между попытками.
    """
    url = os.getenv("PLATE_OCR3_MODEL_URL", "").rstrip("/")
    plan = ocr3_plan()
    if all(os.path.exists(path) for _, path in plan):
        return True
    if not url:
        # Источник не задан — это настройка «файлы принесут руками»,
        # а не сбой.
        return False
    digests = _digest_map()
    for name, path in plan:
        if os.path.exists(path):
            continue
        if not _fetch(f"{url}/{name}", path, digests.get(name)):
            return False
    return True


def ensure_ocr3_model() -> None:
    """Фоновая закачка файлов движка с повторами, до полного набора.

    Ридер скачивать не умеет, а канал до источника может быть
    недоступен именно в момент старта; без повторов движок остался
    бы выключенным до перезапуска контейнера. Пауза растёт от минуты
    до десяти, чтобы надолго упавший источник не писал в журнал
    поминутно.
    """
    if not os.getenv("PLATE_OCR3_MODEL_URL", ""):
        return
    delay = 60
    while not download_missing():
        time.sleep(delay)
        delay = min(delay * 2, 600)
