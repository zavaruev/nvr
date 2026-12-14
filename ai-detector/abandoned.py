"""Забытые и пропавшие предметы.

Задача: сообщить «здесь кто-то оставил сумку» (забытый предмет) и «предмет
пропал» (его унесли). Класса «забытый предмет» у детектора нет, поэтому
это эвристика поверх трекера — по неподвижности и по тому, рядом ли человек.

Почему эвристика, а не модель. Готовые модели «оставленных предметов»
обучают на статичных сценах CCTV, и на потоке 800×448 с мелкой сумкой они
дают много ложных срабатываний; при этом сама геометрия задачи простая:
предмет, который долго не двигается без человека рядом, — и есть забытый.
Ограничение честное: мелкие сумки детектор находит плохо, порог
`min_object_area` придётся опускать, и ложные срабатывания будут.

Состояние живёт в памяти детектора: перезапуск сбрасывает отсчёт, и предмет,
уже лежащий в кадре, отсчитывается заново. Для «забытого предмета» это
приемлемо: после перезапуска ложных событий не будет, а настоящее
повторится через выставленное время.
"""

from __future__ import annotations

import math
import time
from dataclasses import dataclass, field
from typing import Optional


@dataclass
class _Track:
    """Что известно о треке предмета."""

    cls: str
    # Якорь — центр предмета, от которого считается неподвижность.
    anchor: tuple[float, float]
    # Когда предмет оказался в якоре (последний раз сдвинулся).
    anchor_at: float
    last_seen: float
    # Уже сообщили «забыт»: второе такое же событие по тому же треку не нужно.
    reported_abandoned: bool = False
    # Когда рядом последний раз был человек. По этому времени отличаем
    # «унесли» от «рядом стоял владелец».
    person_near_at: float = field(default=0.0)


class AbandonedTracker:
    """Отслеживает неподвижные предметы без человека рядом.

    tolerance — насколько центр должен сместиться (в долях диагонали кадра),
    чтобы предмет считался движущимся. Дрожание рамки детектора на
    неподвижном предмете — это доли процента, поэтому порог маленький.
    person_radius — на каком расстоянии (в долях диагонали) человек считается
    «рядом» с предметом.
    gone_seconds — сколько секунд предмета не видно, чтобы считать, что его
    унесли.
    """

    def __init__(self, tolerance: float = 0.02, person_radius: float = 0.18,
                 gone_seconds: float = 5.0):
        self.tolerance = tolerance
        self.person_radius = person_radius
        self.gone_seconds = gone_seconds
        # camera_id -> {track_id: _Track}
        self._tracks: dict[str, dict[int, _Track]] = {}

    # --- геометрия ---

    @staticmethod
    def _center(bbox: dict, frame_w: int, frame_h: int) -> Optional[tuple[float, float]]:
        if frame_w <= 0 or frame_h <= 0 or not bbox:
            return None
        try:
            cx = (float(bbox["x"]) + float(bbox["w"]) / 2) / frame_w
            cy = (float(bbox["y"]) + float(bbox["h"]) / 2) / frame_h
        except (KeyError, TypeError, ValueError):
            return None
        return cx, cy

    @staticmethod
    def _dist(a: tuple[float, float], b: tuple[float, float]) -> float:
        """Расстояние в долях диагонали кадра.

        Диагональ, а не стороны: иначе на широком кадре (16:9) вертикально
        «рядом» оказывалось бы вчетверо дальше, чем горизонтально.
        """
        return math.hypot(a[0] - b[0], a[1] - b[1]) / math.sqrt(2)

    # --- основной цикл ---

    def update(self, camera_id: str, events: list[dict], frame_w: int, frame_h: int,
               now: float, classes: set[str], static_seconds: float) -> list[dict]:
        """Обновляет состояние по кадру и возвращает новые события.

        events — все объекты кадра (не отфильтрованные): фильтры ниже
        отбрасывают именно неподвижные объекты, а здесь они и нужны.

        classes — какие классы считать «забываемыми»; static_seconds — порог
        неподвижности, после которого предмет считается забытым.

        Возвращает копии объектов с добавленным metadata:
          {"abandoned": true, "static_sec": N}  — предмет оставлен;
          {"removed": true, "was_abandoned": true} — предмет пропал.
        """
        if frame_w <= 0 or frame_h <= 0:
            return []

        state = self._tracks.setdefault(camera_id, {})
        produced: list[dict] = []

        persons: list[tuple[float, float]] = []
        seen: dict[int, tuple[str, tuple[float, float], dict]] = {}

        for ev in events:
            cls = ev.get("object_class")
            center = self._center(ev.get("bbox") or {}, frame_w, frame_h)
            if center is None:
                continue
            if cls == "person":
                persons.append(center)
                continue
            if cls not in classes:
                continue
            tid = ev.get("track_id")
            if tid is None:
                # Без идентификатора неподвижность не проверить: каждый кадр
                # был бы «новым» треком и предмет никогда не «забылся» бы.
                continue
            seen[int(tid)] = (cls, center, ev)

        # 1. Обновляем треки увиденных предметов и отмечаем «забытые».
        for tid, (cls, center, ev) in seen.items():
            tr = state.get(tid)
            if tr is None or tr.cls != cls:
                state[tid] = _Track(cls=cls, anchor=center, anchor_at=now, last_seen=now)
                continue

            tr.last_seen = now
            if persons and any(self._dist(p, center) <= self.person_radius for p in persons):
                # Человек рядом: предмет не «забыт», а рядом с владельцем.
                tr.person_near_at = now

            # Сдвинулся — отсчёт неподвижности начинается заново.
            if self._dist(center, tr.anchor) > self.tolerance:
                tr.anchor = center
                tr.anchor_at = now
                tr.reported_abandoned = False
                continue

            if tr.reported_abandoned:
                continue
            if static_seconds <= 0 or now - tr.anchor_at < static_seconds:
                continue
            # Порог выдержан. Рядом человека нет — значит предмет оставлен.
            if persons and any(self._dist(p, tr.anchor) <= self.person_radius for p in persons):
                continue
            tr.reported_abandoned = True
            out = dict(ev)
            out["metadata"] = {"abandoned": True,
                               "static_sec": int(now - tr.anchor_at)}
            produced.append(out)

        # 2. Пропавшие: трек был «забытым», а теперь его нет в кадре и рядом
        #    никого нет. Человек унёс — это не пропажа.
        gone_ids = [tid for tid, tr in state.items()
                    if tid not in seen and tr.reported_abandoned
                    and now - tr.last_seen > self.gone_seconds]
        for tid in gone_ids:
            tr = state.pop(tid, None)
            if tr is None:
                continue
            if tr.person_near_at and tr.person_near_at >= tr.last_seen:
                # Рядом был человек уже после последнего появления предмета —
                # скорее всего, он его и унёс.
                continue
            produced.append({
                "object_class": tr.cls,
                "confidence": 0.0,
                "bbox": {"x": tr.anchor[0], "y": tr.anchor[1], "w": 0.0, "h": 0.0},
                "track_id": tid,
                "metadata": {"removed": True, "was_abandoned": True},
            })

        # 3. Забытые треки без «забытого» статуса, которых давно нет, просто
        #    убираем: иначе словарь растёт без конца (как MAX_AGE у линии).
        for tid in [tid for tid, tr in state.items()
                    if tid not in seen and not tr.reported_abandoned
                    and now - tr.last_seen > max(self.gone_seconds, 60.0)]:
            state.pop(tid, None)

        return produced


def abandoned_classes(cfg, default: set[str]) -> set[str]:
    """Какие классы считать «забываемыми» для этих настроек камеры.

    Пустой список при включённом режиме означает «все классы камеры»: если
    оператор уже отобрал классы в настройках, повторять это ещё раз
    незачем.
    """
    own = set(getattr(cfg, "abandoned_classes", None) or [])
    return own if own else set(default)
