"""Лица на самом снимке события: рамки и сопоставление по векторам.

Зачем. Рамка лица приходит из кадра детекции — субпотока камеры (например,
704×576), а снимок события берётся из основного потока (1920×1080 и выше).
У потоков разное соотношение сторон и угол обзора, поэтому доли кадра не
переносятся: на карточке события рамка «лицо» оказывалась на заборе рядом
с человеком (домофон, 31.12.2026). Рамки людей и машин уже берутся по
самому снимку (повторный проход детектора объектов), а для лица нужен
детектор лиц — он уже есть в распознавании.

Здесь два шага: поиск лиц на снимке тем же детектором, что и в кадре, и
сопоставление найденных с лицами события по векторам. Положение не
сравниваем: именно оно и не переносится между потоками. Вектор снимка и
вектор события считает одна и та же модель (buffalo_l), поэтому косинус
между ними осмыслен.
"""

from __future__ import annotations

import math

# Минимальный косинус, при котором лицо снимка считается лицом события.
# Порог низкий намеренно: между кадром детекции и снимком проходит
# секунда-другая, лицо повёрнуто или смазано, и у самого «himik» на
# домофоне похожесть с эталоном была 0.45 при пороге справочника 0.3.
# Но и рисовать рамку на постороннем человеке нельзя — поэтому порог есть.
FACE_MATCH_MIN = 0.2


def cosine(a, b) -> float:
    """Косинус между векторами; 0 — если вектор пуст, разной длины или нулевой."""
    if not a or not b or len(a) != len(b):
        return 0.0
    dot = 0.0
    na = 0.0
    nb = 0.0
    for x, y in zip(a, b):
        x = float(x)
        y = float(y)
        dot += x * y
        na += x * x
        nb += y * y
    if na <= 0.0 or nb <= 0.0:
        return 0.0
    return dot / (math.sqrt(na) * math.sqrt(nb))


def match_faces(probe_embeddings, faces, min_score: float = FACE_MATCH_MIN):
    """Для каждого лица события — индекс его лица на снимке (или None).

    faces — список словарей с полями embedding и bbox (доли кадра снимка).
    Пары подбираются жадно, от самой похожей: одно лицо снимка достаётся
    одному лицу события — иначе два человека в кадре получили бы одну
    рамку. Лицо события без пары остаётся без рамки: лучше не показать
    рамку, чем показать её на постороннем человеке.
    """
    probes = list(probe_embeddings or [])
    out: list[int | None] = [None] * len(probes)
    found = list(faces or [])
    if not probes or not found:
        return out

    pairs = []
    for pi, emb in enumerate(probes):
        for fi, face in enumerate(found):
            score = cosine(emb, face.get("embedding"))
            if score >= min_score:
                pairs.append((score, pi, fi))
    pairs.sort(reverse=True)

    used: set[int] = set()
    for _, pi, fi in pairs:
        if out[pi] is not None or fi in used:
            continue
        out[pi] = fi
        used.add(fi)
    return out


def faces_on_snapshot(jpeg_bytes: bytes, face_rec):
    """Лица на снимке: список {"bbox": доли кадра, "embedding": [...]}.

    None — снимок не разобрался либо детектор лиц недоступен. Рамка в долях
    кадра: в таком же виде её ждёт карточка события (frame_size=(1, 1)).
    """
    if face_rec is None or not jpeg_bytes:
        return None
    try:
        import cv2
        import numpy as np
    except Exception:
        return None
    try:
        # .copy() — тот же приём, что в main: cv2.imdecode требует writable
        # буфер, а np.frombuffer отдаёт read-only.
        nparr = np.frombuffer(jpeg_bytes, np.uint8).copy()
        img = cv2.imdecode(nparr, cv2.IMREAD_COLOR)
    except Exception:
        return None
    if img is None:
        return None
    h, w = img.shape[:2]
    if h <= 0 or w <= 0:
        return None

    try:
        probes = face_rec.detect(img)
    except Exception:
        return None

    out = []
    for p in probes or []:
        box = getattr(p, "bbox", None)
        emb = getattr(p, "embedding", None)
        if not box or not emb:
            continue
        try:
            x = float(box.get("x", 0.0)) / w
            y = float(box.get("y", 0.0)) / h
            bw = float(box.get("w", 0.0)) / w
            bh = float(box.get("h", 0.0)) / h
        except (TypeError, ValueError):
            continue
        if bw <= 0 or bh <= 0:
            continue
        out.append({
            "bbox": {"x": x, "y": y, "w": bw, "h": bh},
            "embedding": [float(v) for v in emb],
        })
    return out
