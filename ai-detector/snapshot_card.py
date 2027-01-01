"""Карточка события: рамка объекта, увеличенный вырез и подписи.

Зачем. Снимок события — это кадр с камеры, каким его отдал публикатор, и
уходит он сразу во все стороны: в уведомления (Telegram, MAX, push), в
ленту событий и в поиск. Оператору по нему надо за секунду ответить на
вопрос «что произошло», а объект детекции часто занимает десяток пикселей:
человек в глубине двора, номер на машине в четырёх метрах. Такой кадр
приходится открывать и разглядывать.

Здесь снимок собирается как квитанция с камеры: рамка вокруг объекта,
увеличенный вырез (номер, лицо, машина) в углу и полоса подписей с тем,
что уже известно о событии — время, тип, номер, марка и цвет машины,
направление движения. Данные для подписей приходят из самого события:
выдумывать ничего не нужно, всё это уже посчитано детектором.

Модуль умышленно не знает ни про NATS, ни про боты: на вход JPEG и
описание, на выход JPEG. Так его можно проверить без камеры и движка.
"""

from __future__ import annotations

import io
import time

from PIL import Image, ImageDraw, ImageFont

# Ширина увеличенного выреза в долях кадра и его максимальная высота.
# 0.32 — компромисс: номер и лицо уже читаются, а половину обзора вырез не
# забирает.
CROP_WIDTH = 0.32
CROP_MAX_HEIGHT = 0.46

# Поля вокруг объекта в вырезе: четверть его размера с каждой стороны.
# Без полей номер упирается в границу выреза, и рамка срезает его цифры.
CROP_PADDING = 0.25

# Насколько тёмной делается полоса подписей (0..255) и цвет самой рамки.
PANEL_ALPHA = 170
FOCUS_COLOR = (255, 196, 0)
OTHER_COLOR = (120, 220, 140)

_FONT_BOLD = (
    "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
    "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
)
_FONT_REGULAR = (
    "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
    "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
)


def _font(size: int, bold: bool = False) -> ImageFont.FreeTypeFont:
    """Шрифт с кириллицей: в образе детектора лежит DejaVu."""
    for path in (_FONT_BOLD if bold else _FONT_REGULAR):
        try:
            return ImageFont.truetype(path, size)
        except OSError:
            continue
    # Совсем без шрифта не остаёмся: подписи будут некрасивыми, но
    # событие важнее красоты.
    return ImageFont.load_default()


def _bbox_pixels(bbox, frame_size, width: int, height: int):
    """Рамка объекта в пикселях снимка.

    bbox приходит в координатах кадра детекции (субпоток 800×448), а снимок
    события — полный кадр другого размера. Поэтому сначала переводим рамку в
    доли кадра, а затем в пиксели снимка: тот же кадр, просто крупнее.
    """
    if not isinstance(bbox, dict):
        return None
    try:
        x = float(bbox.get("x", 0.0))
        y = float(bbox.get("y", 0.0))
        w = float(bbox.get("w", 0.0))
        h = float(bbox.get("h", 0.0))
    except (TypeError, ValueError):
        return None
    if w <= 0 or h <= 0:
        return None
    if frame_size and len(frame_size) == 2 and frame_size[0] and frame_size[1]:
        fw, fh = float(frame_size[0]), float(frame_size[1])
        x, w = x * width / fw, w * width / fw
        y, h = y * height / fh, h * height / fh
    x1 = max(0, min(width - 1, int(round(x))))
    y1 = max(0, min(height - 1, int(round(y))))
    x2 = max(x1 + 1, min(width, int(round(x + w))))
    y2 = max(y1 + 1, min(height, int(round(y + h))))
    return x1, y1, x2, y2


def _draw_boxes(draw, boxes, width: int, height: int, thickness: int) -> None:
    """Рамки объектов с подписью над каждой."""
    font = _font(max(12, int(height * 0.022)), bold=True)
    for box, obj in boxes:
        x1, y1, x2, y2 = box
        color = FOCUS_COLOR if obj.get("focus") else OTHER_COLOR
        draw.rectangle((x1, y1, x2, y2), outline=color, width=thickness)
        label = str(obj.get("label") or "").strip()
        if not label:
            continue
        # Подпись над рамкой; если места сверху нет — под ней.
        text_w = draw.textlength(label, font=font)
        text_h = font.size + 4
        tx = min(max(2, x1), max(2, width - int(text_w) - 6))
        ty = y1 - text_h - 2
        if ty < 0:
            ty = min(height - text_h - 2, y2 + 2)
        draw.rectangle((tx - 3, ty - 1, tx + text_w + 4, ty + text_h), fill=(0, 0, 0, 170))
        draw.text((tx, ty), label, font=font, fill=color)


def _overlap(rect, other) -> int:
    """Площадь пересечения двух прямоугольников (x, y, w, h)."""
    ax, ay, aw, ah = rect
    bx, by, bw, bh = other
    dx = min(ax + aw, bx + bw) - max(ax, bx)
    dy = min(ay + ah, by + bh) - max(ay, by)
    if dx <= 0 or dy <= 0:
        return 0
    return dx * dy


def _paste_crop(img: Image.Image, box, *, width: int, height: int,
                obstacles=(), reserve_bottom: int = 0) -> None:
    """Увеличенный вырез объекта в углу снимка.

    Угол выбирается тот, где врезка меньше всего закрывает объекты кадра:
    на повороте машина часто оказывается в верхнем правом углу, и врезка
    там закрывала как раз то, что надо было увидеть.
    """
    x1, y1, x2, y2 = box
    bw, bh = x2 - x1, y2 - y1
    # Поля вокруг объекта, в границах кадра.
    pad_x, pad_y = int(bw * CROP_PADDING), int(bh * CROP_PADDING)
    cx1, cy1 = max(0, x1 - pad_x), max(0, y1 - pad_y)
    cx2, cy2 = min(width, x2 + pad_x), min(height, y2 + pad_y)
    cw, ch = cx2 - cx1, cy2 - cy1
    if cw < 8 or ch < 8:
        return

    target_w = int(width * CROP_WIDTH)
    # Объект и так крупный: вырез ничего не добавит, только закроет кадр.
    if cw >= target_w * 0.85:
        return

    scale = target_w / cw
    target_h = int(ch * scale)
    max_h = int(height * CROP_MAX_HEIGHT)
    if target_h > max_h:
        target_h = max_h
        scale = target_h / ch
        target_w = int(cw * scale)
    if target_w < 24 or target_h < 24:
        return

    crop = img.crop((cx1, cy1, cx2, cy2)).resize((target_w, target_h), Image.LANCZOS)
    margin = max(6, int(width * 0.012))
    bottom_y = max(margin, height - target_h - margin - reserve_bottom)
    corners = [
        (max(margin, width - target_w - margin), margin),
        (margin, margin),
        (max(margin, width - target_w - margin), bottom_y),
        (margin, bottom_y),
    ]
    # Врезка не должна накрывать объекты события: из четырёх углов берём тот,
    # где перекрытие меньше.
    px, py = min(
        corners,
        key=lambda pos: sum(_overlap((pos[0], pos[1], target_w, target_h), other)
                            for other in obstacles),
    )

    # Белая рамка вокруг выреза: на тёмном кадре она отделяет его от фона,
    # на светлом — обозначает границу врезки.
    border = max(2, int(min(width, height) * 0.003))
    draw = ImageDraw.Draw(img, "RGBA")
    draw.rectangle(
        (px - border, py - border, px + target_w + border, py + target_h + border),
        fill=(255, 255, 255, 235),
    )
    img.paste(crop, (px, py))


def _draw_lines(draw, lines, width: int, height: int) -> int:
    """Полоса подписей внизу снимка. Возвращает её высоту."""
    cleaned = [str(line).strip() for line in lines if str(line).strip()]
    if not cleaned:
        return 0
    font = _font(max(13, int(height * 0.026)), bold=False)
    line_h = font.size + 8
    panel_h = line_h * len(cleaned) + 10
    top = max(0, height - panel_h)
    draw.rectangle((0, top, width, height), fill=(0, 0, 0, PANEL_ALPHA))
    # Тонкая жёлтая черта отделяет подписи от кадра.
    draw.rectangle((0, top, width, top + 2), fill=(*FOCUS_COLOR, 220))
    y = top + 5
    for line in cleaned:
        # Тень под буквами: кадр под полосой бывает светлым, и белый текст
        # на нём без подложки не читается.
        draw.text((11, y + 1), line, font=font, fill=(0, 0, 0, 200))
        draw.text((10, y), line, font=font, fill=(255, 255, 255, 255))
        y += line_h
    return panel_h


def compose(
    jpeg: bytes,
    *,
    frame_size=None,
    objects=(),
    lines=(),
    quality: int = 85,
) -> bytes | None:
    """Собирает карточку события из кадра и описания.

    jpeg — кадр события; frame_size — размер кадра, в координатах которого
    заданы рамки (None — рамки уже в пикселях снимка); objects — список
    словарей {"bbox": {...}, "label": str, "focus": bool}; lines — строки
    подписей. Возвращает JPEG или None, если кадр не разобрался: снимок
    события важнее оформления, и вызывающий в этом случае оставит исходный.
    """
    try:
        img = Image.open(io.BytesIO(jpeg))
        img = img.convert("RGB")
    except Exception:
        return None
    width, height = img.size
    if width < 80 or height < 80:
        return None

    boxes = []
    for obj in objects or ():
        box = _bbox_pixels(obj.get("bbox"), frame_size, width, height)
        if box:
            boxes.append((box, obj))

    if not boxes and not any(str(line).strip() for line in lines or ()):
        # Оформлять нечего — не гоняем кадр через перекодирование.
        return jpeg

    thickness = max(2, int(min(width, height) * 0.004))
    if boxes:
        _draw_boxes(ImageDraw.Draw(img, "RGBA"), boxes, width, height, thickness)

    panel_h = _draw_lines(ImageDraw.Draw(img, "RGBA"), lines or (), width, height)

    # Увеличенный вырез — тот объект, на котором событие и сработало.
    # Если фокус не указан, берём самый крупный: он и есть главный.
    focus = [box for box, obj in boxes if obj.get("focus")]
    if not focus and boxes:
        focus = [box for box, _ in boxes]
    if focus:
        # Вырез один: если подходящих объектов несколько (два человека в
        # кадре), увеличиваем самый крупный — он и есть главный.
        focus = [max(focus, key=lambda b: (b[2] - b[0]) * (b[3] - b[1]))]
    # Рамки объектов — в том же виде (x, y, w, h), что ждёт _overlap.
    obstacles = [(x1, y1, x2 - x1, y2 - y1) for (x1, y1, x2, y2), _ in boxes]
    for box in focus:
        _paste_crop(img, box, width=width, height=height,
                    obstacles=obstacles, reserve_bottom=panel_h)

    out = io.BytesIO()
    img.save(out, format="JPEG", quality=quality)
    return out.getvalue()


#
# Снимок события уходит в уведомления и в ленту событий, и оператор судит по
# нему, что произошло. Здесь собраны человеческие подписи к нему: класс,
# цвет, марка, направление. Незнакомое значение печатаем как есть — лучше
# английское слово, чем пустое место.

OBJECT_RU = {
    "person": "человек",
    "car": "автомобиль",
    "truck": "грузовик",
    "bus": "автобус",
    "motorcycle": "мотоцикл",
    "bicycle": "велосипед",
    "cat": "кот",
    "dog": "собака",
    "plate": "номер",
    "face": "лицо",
}
COLOR_RU = {
    "black": "чёрный", "white": "белый", "grey": "серый", "gray": "серый",
    "red": "красный", "orange": "оранжевый", "yellow": "жёлтый",
    "green": "зелёный", "cyan": "голубой", "blue": "синий",
    "purple": "фиолетовый", "pink": "розовый", "brown": "коричневый",
    "silver": "серебристый", "beige": "бежевый", "gold": "золотистый",
}
CROSSING_RU = {"forward": "вперёд", "backward": "назад"}
ORIENTATION_RU = {"Front": "спереди", "Rear": "сзади"}
BODY_RU = {
    "sedan": "седан", "suv": "внедорожник", "hatchback": "хэтчбек",
    "wagon": "универсал", "van": "фургон", "minivan": "минивэн",
    "pickup": "пикап", "coupe": "купе", "bus": "автобус", "truck": "грузовик",
}


def snapshot_stamp(at) -> str:
    """Время события для подписи — местное, как в интерфейсе."""
    try:
        stamp = float(at)
    except (TypeError, ValueError):
        stamp = time.time()
    return time.strftime("%d.%m.%Y %H:%M:%S", time.localtime(stamp))


def object_label(object_class) -> str:
    """Название класса объекта для подписи на снимке."""
    return OBJECT_RU.get(object_class, str(object_class or ""))


def object_caption(ev: dict, at=None) -> list[str]:
    """Подписи к снимку объекта: класс, цвет, направление движения, скорость.

    Скорость в кадре не видна — её считает отдельный замер по двум рубежам
    (speed.py) и кладёт в метаданные события. На карточке она нужна:
    именно снимок с подписью смотрят, когда в журнале видят событие.
    """
    meta = ev.get("metadata") or {}
    head = [snapshot_stamp(ev.get("timestamp", at))]
    label = object_label(ev.get("object_class"))
    if label:
        head.append(label)
    conf = ev.get("confidence")
    if isinstance(conf, (int, float)) and conf > 0:
        head.append(f"{conf:.2f}")
    lines = [" · ".join(head)]
    details = []
    color = meta.get("color")
    if color:
        details.append("цвет: " + COLOR_RU.get(str(color), str(color)))
    speed = meta.get("speed_kmh")
    if isinstance(speed, (int, float)) and speed > 0:
        details.append(f"скорость: {round(speed)} км/ч")
    # Направление есть у двух разных событий: у пересечения линии это
    # crossing, у замера скорости — speed_dir (по рубежам A → B).
    direction = meta.get("crossing") or meta.get("speed_dir")
    if direction:
        details.append("направление: " + CROSSING_RU.get(str(direction), str(direction)))
    if details:
        lines.append(" · ".join(details))
    return lines


def plate_caption(probe, at=None) -> list[str]:
    """Подписи к снимку номера: номер, марка, цвет, ракурс."""
    head = [snapshot_stamp(at), "номер"]
    conf = getattr(probe, "confidence", None)
    if isinstance(conf, (int, float)) and conf > 0:
        head.append(f"{conf:.2f}")
    lines = [" · ".join(head)]
    text = getattr(probe, "text", "")
    if text:
        lines.append(text)
    vehicle = getattr(probe, "vehicle", None)
    if vehicle is not None:
        name = " ".join(
            part for part in (getattr(vehicle, "make", ""), getattr(vehicle, "model", ""))
            if part)
        details = []
        if name:
            details.append(name)
        color = getattr(vehicle, "color", "")
        if color:
            details.append(COLOR_RU.get(str(color), str(color)))
        if details:
            lines.append(" · ".join(details))
        tail = []
        orientation = getattr(vehicle, "orientation", "")
        if orientation:
            tail.append("ракурс: " + ORIENTATION_RU.get(str(orientation), str(orientation)))
        year_from = getattr(vehicle, "year_from", None)
        year_to = getattr(vehicle, "year_to", None)
        if year_from:
            if year_to and year_to != year_from:
                tail.append(f"{year_from}–{year_to}")
            else:
                tail.append(str(year_from))
        if tail:
            lines.append(" · ".join(tail))
    kind = getattr(probe, "vehicle_kind", None)
    if kind:
        lines.append("кузов: " + BODY_RU.get(str(kind).lower(), str(kind)))
    return lines


def face_caption(probe, at=None) -> list[str]:
    """Подписи к снимку лица: тип события и уверенность детекции."""
    head = [snapshot_stamp(at), "лицо"]
    score = getattr(probe, "det_score", None)
    if isinstance(score, (int, float)) and score > 0:
        head.append(f"{score:.2f}")
    return [" · ".join(head)]
