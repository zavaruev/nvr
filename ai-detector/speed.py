"""Оценка скорости машин по двум виртуальным рубежам на кадре камеры.

Радара и лазера у нас нет: скорость считается по кадрам. Приём тот же,
что у стационарных комплексов фотовидеофиксации, — «два рубежа»:

1. Оператор рисует на кадре камеры две линии поперёк дороги (рубеж A и
   рубеж B) и указывает РЕАЛЬНОЕ расстояние между ними в метрах. Его
   измеряют один раз на месте: рулеткой, шагами, по карте или по столбам
   вдоль дороги.
2. Детектор ведёт трек машины и замечает момент, когда нижняя точка её
   рамки (там, где машина касается дороги) пересекает каждый рубеж.
3. Скорость = расстояние / время между пересечениями.

Почему два рубежа, а не «пиксели в метры по кадру». Одно масштабирование
кадра («сколько метров в пикселе») на перспективе даёт ошибку в разы:
машина ближе к камере проезжает десять метров за десяток пикселей, а
дальше — за сотню. Два рубежа с известным расстоянием обходят это: важны
только два момента времени, а перспектива уже учтена в самом расстоянии,
которое оператор измерил на дороге.

Момент пересечения уточняется линейной интерполяцией между двумя
соседними кадрами. Без неё точность упиралась бы в шаг кадров: на 10 к/с
это 0,1 с, то есть 12 км/ч на дистанции 10 м.

Чего здесь намеренно нет: никакого сглаживания «по истории» и
экстраполяции. Замер один на проезд, ошибка честно видна в ограничениях
(см. docs/SPEED.md): обычно ±10–20 % — это не штраф, а «кто-то проехал
быстро» и повод для сценария.

Модуль без ввода-вывода: детектор отдаёт сюда точку трека и время кадра,
а обратно получает готовый замер. Так его можно проверить тестом без
камеры, видеокарты и базы.
"""

from __future__ import annotations

import logging
import math
import time
from dataclasses import dataclass
from typing import Optional

logger = logging.getLogger("ai-detector.speed")

# Классы, для которых скорость считается осмысленно. Человек и собака
# тоже пересекают рубежи, но «скорость пешехода» никому не нужна, а
# лишние события в журнале — нужны.
VEHICLE_CLASSES = ("car", "truck", "bus", "motorcycle")


def _line(raw) -> Optional[tuple[dict, dict]]:
    """Приводит линию из настроек к двум точкам с числами (или None).

    Настройки приходят из JSON, который пишет интерфейс, а переносить
    разбор ошибок разметки на каждый кадр незачем: одна проверка при
    загрузке настроек.
    """
    if not isinstance(raw, (list, tuple)) or len(raw) != 2:
        return None
    out = []
    for p in raw:
        if not isinstance(p, dict):
            return None
        try:
            x, y = float(p["x"]), float(p["y"])
        except (KeyError, TypeError, ValueError):
            return None
        out.append({"x": x, "y": y})
    return out[0], out[1]


@dataclass(frozen=True)
class SpeedConfig:
    """Настройки замера скорости одной камеры (detection_settings.speed)."""

    enabled: bool = False
    line_a: Optional[tuple[dict, dict]] = None
    line_b: Optional[tuple[dict, dict]] = None
    # Реальное расстояние между рубежами по дороге, метры.
    distance_m: float = 0.0
    # Правдоподобные границы: ниже — это уже не машина (шум трека),
    # выше — ошибка разметки или трек перескочил на другую машину.
    min_kmh: float = 5.0
    max_kmh: float = 250.0

    @property
    def usable(self) -> bool:
        """Годится ли калибровка для счёта."""
        return bool(self.enabled and self.line_a and self.line_b
                    and self.distance_m > 0)

    @classmethod
    def from_dict(cls, raw) -> "SpeedConfig":
        """Разбирает JSON настроек; кривую разметку считает выключенной."""
        if not isinstance(raw, dict):
            return cls()
        line_a = _line(raw.get("line_a"))
        line_b = _line(raw.get("line_b"))
        try:
            distance_m = float(raw.get("distance_m") or 0.0)
        except (TypeError, ValueError):
            distance_m = 0.0
        try:
            min_kmh = float(raw.get("min_kmh") or 5.0)
        except (TypeError, ValueError):
            min_kmh = 5.0
        try:
            max_kmh = float(raw.get("max_kmh") or 250.0)
        except (TypeError, ValueError):
            max_kmh = 250.0
        return cls(
            enabled=bool(raw.get("enabled")),
            line_a=line_a,
            line_b=line_b,
            distance_m=distance_m,
            min_kmh=min_kmh,
            max_kmh=max_kmh,
        )


def signed_distance_px(point: dict, line: tuple[dict, dict],
                       frame_w: int, frame_h: int) -> float:
    """Знаковое расстояние от точки до линии, в пикселях кадра.

    Точка и линия заданы в долях кадра (0..1), а расстояния считаем в
    пикселях: доли кадра сплющены по вертикали (кадр 16:9), и нормаль в
    них перестала бы быть перпендикуляром.

    Ноль — точка на линии, знак — с какой стороны. Для пересечения нужен
    только знак, для «доли пути между рубежами» — ещё и модуль.
    """
    p1, p2 = line
    ax, ay = p1["x"] * frame_w, p1["y"] * frame_h
    bx, by = p2["x"] * frame_w, p2["y"] * frame_h
    px, py = point["x"] * frame_w, point["y"] * frame_h
    dx, dy = bx - ax, by - ay
    length = math.hypot(dx, dy)
    if length < 1e-6:
        # Вырожденная линия (две точки в одном месте): пересечения нет.
        return 0.0
    return (dx * (py - ay) - dy * (px - ax)) / length


@dataclass
class _TrackState:
    """Что мы помним про один трек: последнюю точку и пересечения рубежей."""

    timestamp: float
    dist_a: float
    dist_b: float
    # Моменты пересечения рубежей текущего проезда (None — ещё не пересекал).
    cross_a: Optional[float] = None
    cross_b: Optional[float] = None
    # Сколько кадров трек был между рубежами — грубая оценка качества.
    frames: int = 0


@dataclass
class SpeedMeasurement:
    """Готовый замер одного проезда."""

    speed_kmh: float
    # forward — машина пересекла рубеж A, потом B (так нарисован въезд);
    # backward — наоборот. Это направление нужно сценариям («только
    # въезжающие») и подписи в журнале.
    direction: str
    # Сколько секунд заняла дорога между рубежами.
    seconds: float
    # Реальное расстояние между рубежами, метры (из настроек).
    distance_m: float
    # Кадров между пересечениями: по ним видно, был ли трек устойчивым.
    frames: int = 0

    def to_metadata(self) -> dict:
        """Метаданные события для базы и бэкенда."""
        return {
            "speed_kmh": round(self.speed_kmh, 1),
            "speed_dir": self.direction,
            "speed_span_m": round(self.distance_m, 2),
            "speed_frames": self.frames,
        }


class SpeedEstimator:
    """Определяет скорость машин по двум рубежам и времени их пересечения."""

    # Трек без кадров дольше — считаем его брошенным (машина уехала).
    MAX_AGE = 300.0
    # Разрыв между кадрами одного трека: дольше — это уже новый проезд,
    # а не продолжение (id трекера успевают переназначить).
    MAX_GAP = 3.0
    # Быстрее, чем за это время проехать между рубежами, невозможно:
    # сработал не проезд, а дребезг знака на линии.
    MIN_SECONDS = 0.05

    def __init__(self):
        self._tracks: dict[tuple[str, int], _TrackState] = {}
        # Счётчики для журнала: сколько замеров всего.
        self.measured = 0

    def update(self, camera_id: str, track_id: int, point: dict, timestamp: float,
               cfg: SpeedConfig, frame_w: int, frame_h: int) -> Optional[SpeedMeasurement]:
        """Добавляет точку трека; возвращает замер, когда пройдены оба рубежа.

        point — в долях кадра (0..1), timestamp — время кадра в секундах
        (одно и то же для видеокадра и его событий, чтобы интервал не
        зависел от скорости разбора).
        """
        if not cfg.usable or track_id is None:
            return None

        (line_a, line_b) = cfg.line_a, cfg.line_b
        dist_a = signed_distance_px(point, line_a, frame_w, frame_h)
        dist_b = signed_distance_px(point, line_b, frame_w, frame_h)
        key = (camera_id, track_id)
        state = self._tracks.get(key)

        # Периодическая уборка: ключей может быть много за сутки.
        if len(self._tracks) % 256 == 0:
            self.prune(timestamp)

        if state is None or abs(timestamp - state.timestamp) > self.MAX_GAP:
            # Трек потерян: если один рубеж он уже прошёл, а второй так и не
            # пересёк — замера не будет. Это самая частая причина «рубежи
            # нарисованы, а скорости нет»: машина теряется между ними.
            if state is not None and (state.cross_a is not None
                                      or state.cross_b is not None):
                passed = []
                if state.cross_a is not None:
                    passed.append("A")
                if state.cross_b is not None:
                    passed.append("B")
                logger.info(
                    f"[{camera_id[:8]}] скорость: трек {track_id} потерян "
                    f"между рубежами (прошёл {', '.join(passed)}, "
                    f"прошло {abs(timestamp - state.timestamp):.1f} с)")
            self._tracks[key] = _TrackState(timestamp, dist_a, dist_b)
            return None

        cross_a, cross_b = state.cross_a, state.cross_b
        if state.dist_a * dist_a < 0:
            cross_a = self._crossing_time(state.timestamp, state.dist_a,
                                          timestamp, dist_a)
            logger.info(f"[{camera_id[:8]}] скорость: трек {track_id} "
                        f"пересёк рубеж A")
        if state.dist_b * dist_b < 0:
            cross_b = self._crossing_time(state.timestamp, state.dist_b,
                                          timestamp, dist_b)
            logger.info(f"[{camera_id[:8]}] скорость: трек {track_id} "
                        f"пересёк рубеж B")
        frames = state.frames
        # Кадр между рубежами: знаки расстояний до них различаются.
        if dist_a * dist_b < 0:
            frames += 1

        state.timestamp = timestamp
        state.dist_a = dist_a
        state.dist_b = dist_b
        state.cross_a = cross_a
        state.cross_b = cross_b
        state.frames = frames

        if cross_a is None or cross_b is None:
            return None

        # Оба рубежа пройдены — проезд состоялся. Сбрасываем его, чтобы
        # следующая машина с тем же треком (после долгой стоянки) не
        # получила «скорость» из прошлого замера.
        state.cross_a = None
        state.cross_b = None
        state.frames = 0

        seconds = abs(cross_b - cross_a)
        if seconds < self.MIN_SECONDS:
            logger.info(f"[{camera_id[:8]}] скорость: дребезг на рубеже "
                        f"(dt={seconds:.3f} с, трек {track_id}), замер отброшен")
            return None

        speed = cfg.distance_m / seconds * 3.6
        if speed < cfg.min_kmh or speed > cfg.max_kmh:
            # Вне правдоподобных границ: обычно это неверная дистанция в
            # настройках или трек, который перескочил на другую машину.
            logger.info(f"[{camera_id[:8]}] скорость: замер {speed:.0f} км/ч вне "
                        f"границ {cfg.min_kmh:.0f}..{cfg.max_kmh:.0f}, отброшен "
                        f"(трек {track_id}, рубежи {cfg.distance_m:g} м)")
            return None

        direction = "forward" if cross_a < cross_b else "backward"
        self.measured += 1
        return SpeedMeasurement(speed_kmh=speed, direction=direction,
                                seconds=seconds, distance_m=cfg.distance_m,
                                frames=frames)

    @staticmethod
    def _crossing_time(t0: float, d0: float, t1: float, d1: float) -> float:
        """Момент пересечения линии между двумя кадрами (интерполяция).

        Точка шла от d0 к d1 и оказалась на линии (ноль) между ними.
        Простая линейная интерполяция: на соседних кадрах (0,1–0,2 с)
        машина идёт почти равномерно, а точность момента получается
        лучше шага кадров — именно она и определяет итоговую погрешность.
        """
        span = d0 - d1
        if abs(span) < 1e-9:
            return t1
        share = d0 / span
        share = min(1.0, max(0.0, share))
        return t0 + (t1 - t0) * share

    def prune(self, now: Optional[float] = None, max_age: float = MAX_AGE) -> None:
        """Убирает брошенные треки, чтобы словарь не рос бесконечно."""
        now = now if now is not None else time.time()
        stale = [k for k, st in self._tracks.items()
                 if abs(now - st.timestamp) > max_age]
        for k in stale:
            self._tracks.pop(k, None)

    def stats(self) -> dict:
        return {"tracks": len(self._tracks), "measured": self.measured}
