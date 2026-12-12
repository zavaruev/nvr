#!/usr/bin/env python3
"""Цифры словами с склонением по падежам (num2ru).

Зачем: silero v5_6_ru МОЛЧИТ на цифрах («1» не озвучивается вовсе) —
замечено пользователем 11.11.2026. Конвертация делается ДО синтеза в
server.py: одна точка, через которую идёт весь текст (камеры, ESP32,
Telegram), как ё-restore.

Подход: num2words + pymorphy3 (стандартный локальный пайплайн для русского).
1. Перевод числа в начальную форму (именительный падеж) через num2words.
2. Определение падежа/рода/числа существительного после числа через pymorphy3.
3. Склонение числительного в тот же падеж с учётом рода («1 окно» -> «одно окно»,
   «2 окна» -> «два окна», «у 5 окон» -> «у пяти окон»).
4. Особые случаи (даты, IP, время, версии, телефоны) не трогаются.
5. Символы °, %, м/с заменяются словами — TTS молча их выбрасывает
   (замер 22.11.2026); форму согласуем с последним словом числительного.

Модуль кладётся одинаковыми копиями в silero_tts/ и coqui/.
"""

import logging
import re

log = logging.getLogger("num2ru")

try:
    from num2words import num2words as _n2w
    from pymorphy3 import MorphAnalyzer as _MA
    _morph = _MA()
    _HAVE_MORPH = True
except Exception as _e:  # pragma: no cover — fallback при отсутствии библиотек
    _HAVE_MORPH = False
    _n2w = None  # без зависимости _convert падал бы NameError на первой цифре
    log.warning("num2words/pymorphy3 недоступны (%s), используется простой режим без склонения", _e)

# Даты/версии/IP: три и более точечных группы — целиком вне конвертации.
_MASK_RE = re.compile(r"\d+(?:\.\d+){2,}")
_MASK = "\x00{}\x00"
_UNMASK_RE = re.compile("\x00(\\d+)\x00")

# Время «21:45» — два целых, разделённые пробелом.
_TIME_COLON_RE = re.compile(r"(?<=\d):(?=\d)")

# Само число: необязательный минус, целая часть, хвост ,/. как десятичный.
# Границы — НЕ-цифра и НЕ-\x00 (плейсхолдер маски содержит цифры).
_NUM_RE = re.compile(r"(?<![\d\x00])(-)?\d+(?:[.,]\d+)?(?![\d\x00])")

# Русские слова (ищем существительное после числа).
_WORD_RE = re.compile(r"[А-Яа-яЁё]+")

# Падежи pymorphy3.
_CASES = {"nomn", "gent", "datv", "accs", "ablt", "loct"}

# Теги, по которым можно понять, что слово после числа — существительное
# или прилагательное (склоняется вместе с числительным).
_NOUN_LIKE_POS = {"NOUN", "ADJF", "ADJS", "COMP", "PRTF", "PRTS"}

# Предлоги, после которых числительное склоняется в родительный падеж.
_GENT_PREPS = {
    "без", "близ", "в ходе", "вне", "для", "до", "из", "из-за", "из-под",
    "кроме", "мимо", "от", "после", "у", "через", "около", "вокруг",
    "вместо", "напротив", "в продолжение", "в течение", "благодаря",
}

# Предлог может быть разделен от числа пробелом; ищем слово сразу перед числом.
# Минус тоже допускаем: «до -1°» — это тот же родительный падеж, что «до 1°».
_PREP_RE = re.compile(r"\b([А-Яа-яЁё]+)\s+-?\d")


def _gent_prep_before(text: str, pos: int) -> bool:
    """Есть ли перед числом (позиция pos) gent-предлог в ТОМ Ж клауза.

    Раньше поиск шёл по окну в 30 символов с начала: «До 5 окон, 1 лампа»
    — второе число наследовало «до» от первого клауза и уходило в
    родительный падеж («одной лампы» вместо «одна лампа»). Поэтому
    смотрим только хвост после последнего разделителя клауза и только
    последнее слово в нём.
    """
    window = text[max(0, pos - 40):pos]
    tail = re.split(r"[.,;:!?—\n]", window)[-1]
    m = re.search(r"\b([А-Яа-яЁё]+)\s*-?$", tail.rstrip())
    return bool(m and m.group(1).lower() in _GENT_PREPS)

# Символы, которые движок TTS молча ВЫБРАСЫВАЕТ. Замер 22.11.2026 на silero
# v5_6_ru: «сорок%.» звучит ровно как «сорок.» (2.01 с оба), а
# «сорок процентов.» — 2.69 с; «ноль°» = «ноль» (1.09 с оба). Все три
# символа приходят из детерминированного погодного билдера роутера:
# ° (температура), % (вероятность осадков), м/с (ветер).
# Формы даны в порядке [1, 2-4, 5+] для ИМЕНИТЕЛЬНОГО падежа; при предлоге
# «до» существительное само ставится в родительный («до двух градусов»).
# Существительное вставляется ДО перевода чисел — иначе num2ru видит после
# числа следующее слово («ночью», «небольшой») и склоняет числительное по
# нему: было «до минус одной градусов», «двенадцати градусов».
_SYMBOL_FORMS = {
    "°": ("градус", "градуса", "градусов"),
    "%": ("процент", "процента", "процентов"),
    "м/с": ("метр в секунду", "метра в секунду", "метров в секунду"),
}
_SYMBOL_RE = re.compile(r"м/с|[%°]", re.IGNORECASE)
_NUM_BEFORE_SYM_RE = re.compile(r"(?<![\d.,])(-)?(\d+(?:[.,]\d+)?)\s*$")

# Дата и время требуют порядковых числительных и слов «час»/«минуты».
# Общий перевод чисел даёт «двадцать два ноября две тысячи двадцать шесть
# года, двадцать двадцать три» (замер 22.11.2026 на гостиной) — Л2 отдаёт
# именно такой текст, когда роутер ушёл в эскалацию. Шаблоны узкие: дата —
# только число + название месяца, время — только HH:MM в границах 0-23:59.
_MONTH_WORD = (r"(?:январ|феврал|март|апрел|ма[йя]|июн|июл|август|"
               r"сентябр|октябр|ноябр|декабр)[а-яё]*")
_DATE_RE = re.compile(
    rf"(?<!\d)(\d{{1,2}})\s+({_MONTH_WORD})(?:,?\s+(\d{{4}})(?:\s+года)?)?",
    re.IGNORECASE,
)
_TIME_RE = re.compile(r"(?<![\d:])(\d{1,2}):(\d{2})(?![\d:])")


def _ordinal_word(n: int, case: str, gender: str | None = None) -> str:
    """Порядковое числительное словами: «двадцать второе», «... шестого»."""
    parts = _n2w(n, lang="ru", to="ordinal").split()
    if _HAVE_MORPH:
        tags = {case}
        if gender:
            tags.add(gender)
        inf = _morph.parse(parts[-1])[0].inflect(tags)
        if inf:
            parts[-1] = inf.word
    return " ".join(parts)


def _hour_noun(n: int) -> str:
    last2 = n % 100
    if last2 % 10 == 1 and last2 != 11:
        return "час"
    if 2 <= last2 % 10 <= 4 and not 12 <= last2 <= 14:
        return "часа"
    return "часов"


def _minute_noun(n: int) -> str:
    last2 = n % 100
    if last2 % 10 == 1 and last2 != 11:
        return "минута"
    if 2 <= last2 % 10 <= 4 and not 12 <= last2 <= 14:
        return "минуты"
    return "минут"


def _dates_times_to_words(text: str) -> tuple[str, list[tuple[str, str]]]:
    """«22 ноября 2026 года, 20:23» -> «двадцать второе ноября ... часы ...»."""
    changes: list[tuple[str, str]] = []

    def _date(m: re.Match) -> str:
        day, month, year = int(m.group(1)), m.group(2), m.group(3)
        if not 1 <= day <= 31:
            return m.group(0)
        out = _ordinal_word(day, "nomn", "neut") + " " + month
        if year:
            y = int(year)
            if not 1000 <= y <= 9999:
                return m.group(0)
            out += " " + _ordinal_word(y, "gent", "masc") + " года"
        changes.append((m.group(0), out))
        return out

    text = _DATE_RE.sub(_date, text)

    def _time(m: re.Match) -> str:
        h, mi = int(m.group(1)), int(m.group(2))
        if h > 23 or mi > 59:
            return m.group(0)
        out = " ".join(_numeral_to_words(h) + [_hour_noun(h)])
        if mi:
            out += " " + " ".join(_numeral_to_words(mi, gender="femn") + [_minute_noun(mi)])
        changes.append((m.group(0), out))
        return out

    return _TIME_RE.sub(_time, text), changes


def _noun_form(value: float, forms: tuple[str, str, str], gent: bool) -> str:
    """Форма существительного по числу: «градус» / «градуса» / «градусов».

    При предлоге «до» всё ставится в родительный: «до одного градуса»,
    «до двух градусов», «до нуля градусов».
    """
    last2 = int(abs(value)) % 100
    if 11 <= last2 <= 14:
        return forms[2]
    last = last2 % 10
    if gent:
        return forms[1] if last == 1 else forms[2]
    if last == 1:
        return forms[0]
    if 2 <= last <= 4:
        return forms[1]
    return forms[2]


def _symbols_to_nouns(text: str) -> tuple[str, list[tuple[str, str]]]:
    """Заменить ° / % / м/с на слова ДО перевода чисел (см. комментарий выше)."""
    changes: list[tuple[str, str]] = []
    parts: list[str] = []
    pos = 0
    for m in _SYMBOL_RE.finditer(text):
        parts.append(text[pos:m.start()])
        before = text[:m.start()]
        forms = _SYMBOL_FORMS[m.group(0).lower()]
        num = _NUM_BEFORE_SYM_RE.search(before)
        gent = _gent_prep_before(text, m.start())
        if num:
            word = _noun_form(float(num.group(2).replace(",", ".")), forms, gent)
        else:
            word = forms[2]  # символ без числа — читаем как «градусов/процентов»
        changes.append((m.group(0), word))
        # «40%» требует пробела перед словом, а «3 м/с» уже имеет его.
        parts.append(("" if m.start() and text[m.start() - 1].isspace() else " ") + word)
        pos = m.end()
    if parts:
        parts.append(text[pos:])
        text = "".join(parts)
    return text, changes


def _context_of(text: str, end: int, force_case=None):
    """Вернуть (падеж, род, число) для первого русского слова после позиции end,
    или None, если слово не найдено или не является существительным.

    force_case — если не None (например, gent из предлога перед числом),
    используется вместо автоопределения.
    """
    if not _HAVE_MORPH:
        return None
    if force_case:
        # Предлог перед числом жёстко диктует падеж — ищем род/число слова.
        m = _WORD_RE.search(text, end)
        if not m:
            return None
        word = m.group(0)
        try:
            parses = _morph.parse(word)
            if not parses:
                return None
            # берём первый разбор с подходящим POS
            for p in parses:
                tag = p.tag
                if tag.POS in _NOUN_LIKE_POS:
                    return (force_case, tag.gender, tag.number)
            return None
        except Exception:
            return None
    m = _WORD_RE.search(text, end)
    if not m:
        return None
    word = m.group(0)
    try:
        parses = _morph.parse(word)
        if not parses:
            return None
        # Сначала ищем разбор во множественном числе именительного падежа
        # («окна», «градуса» — nom plur, но pymorphy3 часто отдаёт gent sing первым).
        for p in parses:
            tag = p.tag
            if tag.POS in _NOUN_LIKE_POS and tag.case == "nomn" and tag.number == "plur":
                return ("nomn", tag.gender, "plur")
        # Иначе берём первый подходящий разбор.
        p = parses[0]
        tag = p.tag
        if tag.POS not in _NOUN_LIKE_POS:
            return None
        case = tag.case
        gender = tag.gender
        number = tag.number
        if case not in _CASES:
            return None
        return (case, gender, number)
    except Exception:
        return None


def _inflect_word(word: str, case: str) -> str:
    """Склонить слово-числительное в заданный падеж."""
    if not _HAVE_MORPH:
        return word
    try:
        parses = _morph.parse(word)
        if not parses:
            return word
        p = parses[0]
        inf = p.inflect({case})
        return inf.word if inf else word
    except Exception:
        return word


def _numeral_to_words(n: int, gender=None) -> list[str]:
    """Целое неотрицательное число -> список слов (начальная форма, nomi).

    gender нужен только для «один» (одна/одно/один) и «два» (две/два).
    """
    if n == 0:
        return ["ноль"]
    if n == 1 and gender:
        return [{"masc": "один", "femn": "одна", "neut": "одно"}.get(gender, "один")]
    if n == 2 and gender == "femn":
        return ["две"]
    return _n2w(n, lang="ru").split()


def _apply_case(words: list[str], case: str) -> list[str]:
    """Применить падеж ко всем словам числительного."""
    if not _HAVE_MORPH or case == "nomn":
        return words
    return [_inflect_word(w, case) for w in words]


def _convert_int(n: int, case=None, gender=None, number=None, has_gent_prep=False) -> str:
    """Целое число со склонением по контексту существительного после него."""
    sign = "минус " if n < 0 else ""
    n = abs(n)
    # «ноль» тоже склоняется: «до нуля градусов», но «ноль градусов».
    if n == 0:
        return sign + ("нуля" if case == "gent" else "ноль")
    words = _numeral_to_words(n, gender=gender)
    # После 2-4 существительное стоит в форме родительного ЕДИНСТВЕННОГО
    # («два градуса»), но числительное остаётся именительным — пока нет
    # gent-предлога («до двух градусов» уже склоняется).
    last2 = n % 100
    few = last2 % 10 in (2, 3, 4) and not 12 <= last2 <= 14
    if case == "gent" and not has_gent_prep and (number == "plur" or few):
        case = None
    words = _apply_case(words, case)
    return sign + " ".join(words)


def _frac_to_words(fp: str) -> str:
    """Десятичная дробь словами (числитель в nomi: «четыре десятых»)."""
    if fp.strip("0") == "":
        return ""  # «1,0» — нулевой хвост не читается
    if len(fp) > 3:
        return " ".join(_numeral_to_words(int(c))[0] for c in fp)
    num = int(fp)
    # Числитель дроби — в женском роде: «одна десятая», «две сотых».
    words = _numeral_to_words(num, gender="femn")
    if len(fp) == 1:
        denom = "десятых"
        if num == 1:
            denom = "десятая"
    elif len(fp) == 2:
        denom = "сотых"
        if num == 1:
            denom = "сотая"
    else:
        denom = "тысячных"
        if num == 1:
            denom = "тысячная"
    return " ".join(words) + " " + denom


# Порядковые с суффиксом: «1-й этаж», «2-я камера», «3-е окно». Без
# этого прохода общий конвертер даёт «один-й этаж»: регулярка числа
# заканчивается на цифре, а суффикс остаётся при кардинальном слове.
_ORDINAL_RE = re.compile(
    r"(?<![\d\x00])(\d{1,3})\s*-\s*(ый|ая|ое|й|я|е)(?![А-Яа-яЁё])")

# Телефоны: сгруппированные +7/8… и сплошные 10–11 цифр. Сплошная
# строка из 10+ цифр общим правилом читалась как одно огромное
# число («восемь миллиардов…») — произнести номер так нельзя.
_PHONE_GROUPED_RE = re.compile(
    r"(?<![\d+])(\+7|8)[\s\-]?(\d{3})[\s\-]?(\d{3})[\s\-]?(\d{2})[\s\-]?(\d{2})(?!\d)")
_PHONE_BARE_RE = re.compile(r"(?<![\d])(\d{10,11})(?!\d)")


def _digit_words(digits: str) -> str:
    """Каждая цифра словом: телефон читается по цифрам, не количеством."""
    return " ".join(_n2w(int(d), lang="ru") for d in digits)


def _ordinals_to_words(text: str) -> tuple[str, list[tuple[str, str]]]:
    changes: list[tuple[str, str]] = []

    def repl(m: re.Match) -> str:
        suffix = m.group(2)
        gender = "masc" if suffix in ("ый", "й") else \
            "femn" if suffix in ("ая", "я") else "neut"
        out = _ordinal_word(int(m.group(1)), "nomn", gender)
        changes.append((m.group(0), out))
        return out

    return _ORDINAL_RE.sub(repl, text), changes


def _phones_to_words(text: str) -> tuple[str, list[tuple[str, str]]]:
    changes: list[tuple[str, str]] = []

    def repl_grouped(m: re.Match) -> str:
        prefix = "плюс семь" if m.group(1) == "+7" else "восемь"
        digits = "".join(m.group(i) for i in range(2, 6))
        out = prefix + " " + _digit_words(digits)
        changes.append((m.group(0), out))
        return out

    text = _PHONE_GROUPED_RE.sub(repl_grouped, text)

    def repl_bare(m: re.Match) -> str:
        out = _digit_words(m.group(1))
        changes.append((m.group(0), out))
        return out

    text = _PHONE_BARE_RE.sub(repl_bare, text)
    return text, changes


def numbers_to_words(text: str) -> tuple[str, list[tuple[str, str]]]:
    """Вернуть (текст с числами-словами и склонением, список замен)."""
    if not text:
        return text, []
    if _n2w is None:
        # Библиотеки нет в образе: цифры оставляем как есть — синтез
        # упадёт громко на модели, а не NameError внутри конвертации.
        log.warning("num2ru: num2words недоступен, текст без конвертации цифр")
        return text, []
    # Дата и время — до общего перевода чисел: иначе «20:23» станет
    # «двадцать двадцать три», а «22 ноября 2026 года» — «двадцать два
    # ноября две тысячи двадцать шесть года».
    text, changes = _dates_times_to_words(text)
    # Существительное должно стоять ДО числа: num2ru склоняет числительное
    # по слову сразу после него, а не по символу.
    text, symbol_changes = _symbols_to_nouns(text)
    changes += symbol_changes
    # Телефоны и порядковые — до общего прохода: у них своя форма
    # (по цифрам и порядковое слово с суффиксом), общий конвертер
    # испортил бы и то, и другое.
    text, phone_changes = _phones_to_words(text)
    changes += phone_changes
    text, ordinal_changes = _ordinals_to_words(text)
    changes += ordinal_changes

    masks: list[str] = []

    def _mask(m: re.Match) -> str:
        masks.append(m.group(0))
        return _MASK.format(len(masks) - 1)

    protected = _MASK_RE.sub(_mask, text)
    protected = _TIME_COLON_RE.sub(" ", protected)

    def _convert(m: re.Match) -> str:
        raw = m.group(0)
        start, end = m.span()
        neg = raw.startswith("-")
        body = raw[1:] if neg else raw
        has_frac = "," in body or "." in body

        # Есть ли gent-предлог сразу перед числом в том же клаузе?
        # Окно считаем по защищённому тексту (те же смещения, что у матча).
        has_gent_prep = _gent_prep_before(protected, start)

        # Контекст: слово после числа.
        if has_gent_prep:
            ctx = _context_of(protected, end, force_case="gent")
        else:
            ctx = _context_of(protected, end)
        case = gender = number = None
        if ctx:
            case, gender, number = ctx

        if has_frac:
            # Дробь: целую часть не склоняем («23,4 градуса» — nomi, а не gent).
            ip, _, fp = body.replace(",", ".").partition(".")
            out = _convert_int(int(ip), case=None, gender=gender, number=number,
                               has_gent_prep=has_gent_prep)
            frac = _frac_to_words(fp)
            if frac:
                out += " и " + frac
        else:
            out = _convert_int(int(body), case=case, gender=gender, number=number,
                               has_gent_prep=has_gent_prep)
        if neg:
            out = "минус " + out
        changes.append((raw, out))
        return out

    out = _NUM_RE.sub(_convert, protected)

    def _unmask(m: re.Match) -> str:
        # Точечные группы (IP, версии) не возвращаем цифрами: модель
        # цифры молча выбрасывает (ради них весь конвертер и писался).
        # Каждую группу читаем кардинальным числом, разделитель —
        # словом «точка»: «192.168.1.1» → «сто девяносто два точка …».
        raw = masks[int(m.group(1))]
        parts = raw.split(".")
        if parts and all(p.isdigit() for p in parts):
            verbalized = " точка ".join(_convert_int(int(p)) for p in parts)
            changes.append((raw, verbalized))
            return verbalized
        return raw

    out = _UNMASK_RE.sub(_unmask, out)
    return out, changes


if __name__ == "__main__":
    CASES = [
        # прослушка цифр — сама жалоба пользователя
        ("Включаю 1 светильник", "Включаю один светильник"),
        ("1", "один"),
        ("Канал 2 выключен", "Канал два выключен"),
        # склонение по падежам
        ("1 окно", "одно окно"),
        ("1 лампа", "одна лампа"),
        ("2 окна", "два окна"),
        ("5 окон", "пять окон"),
        ("у 5 окон", "у пяти окон"),
        ("к 3 окнам", "к трём окнам"),
        ("с 2 окнами", "с двумя окнами"),
        ("около 1 окна", "около одного окна"),
        ("около 2 окон", "около двух окон"),
        # целые, разряды и согласование масштабов
        ("0", "ноль"),
        ("11", "одиннадцать"),
        ("100", "сто"),
        ("2000", "две тысячи"),
        ("2005", "две тысячи пять"),
        ("21000", "двадцать одна тысяча"),
        ("112000", "сто двенадцать тысяч"),
        ("1000000", "один миллион"),
        ("2000000", "два миллиона"),
        # десятичные (числитель дроби НЕ склоняется)
        ("23,4", "двадцать три и четыре десятых"),
        ("23.4 градуса", "двадцать три и четыре десятых градуса"),
        ("0,05", "ноль и пять сотых"),
        ("1,0", "один"),
        ("1,505", "один и пятьсот пять тысячных"),
        ("1,1234", "один и один два три четыре"),
        # минус
        ("-5", "минус пять"),
        # время — часы и минуты должны называться со словами «час»/«минуты»;
        # старый вариант «двадцать двадцать три» был нечитаемым.
        ("в 21:45", "в двадцать один час сорок пять минут"),
        ("20:23", "двадцать часов двадцать три минуты"),
        ("10:30", "десять часов тридцать минут"),
        ("в 10:00", "в десять часов"),
        ("0:05", "ноль часов пять минут"),
        # дата: порядковое число среднего рода + порядковый год в родительном.
        ("Сейчас воскресенье, 22 ноября 2026 года, 20:23.",
         "Сейчас воскресенье, двадцать второе ноября две тысячи двадцать шестого года, "
         "двадцать часов двадцать три минуты."),
        ("22 ноября", "двадцать второе ноября"),
        ("1 января 2026 года", "первое января две тысячи двадцать шестого года"),
        # даты/версии/IP не трогаются
        ("11.11.2026", "11.11.2026"),
        ("192.168.22.102", "192.168.22.102"),
        # Символы, которые TTS молча выбрасывает. Замер 22.11.2026 на silero:
        # «сорок%.» звучит так же, как «сорок.» (2.01 с оба), а
        # «сорок процентов.» — 2.69 с; «ноль°» = «ноль» (1.09 с оба).
        ("Вероятность осадков 40%.", "Вероятность осадков сорок процентов."),
        ("Завтра ожидается небольшой снег: днём до 0°, ночью до -1°. Вероятность осадков 40%.",
         "Завтра ожидается небольшой снег: днём до нуля градусов, ночью до минус одного градуса. "
         "Вероятность осадков сорок процентов."),
        ("Сейчас на улице 12°, небольшой дождь, ветер 3 м/с.",
         "Сейчас на улице двенадцать градусов, небольшой дождь, ветер три метра в секунду."),
        # Согласование формы слова с последним словом числительного.
        ("1%", "один процент"),
        ("2%", "два процента"),
        ("5%", "пять процентов"),
        ("21°", "двадцать один градус"),
        ("22°", "двадцать два градуса"),
        # Предлог «до» диктует родительный падеж и числительному, и существительному.
        ("до 0°", "до нуля градусов"),
        ("до -1°", "до минус одного градуса"),
        ("до 2°", "до двух градусов"),
        ("до 21°", "до двадцати одного градуса"),
        ("до 40%", "до сорока процентов"),
        # без цифр
        ("без цифр", "без цифр"),
        ("", ""),
    ]
    ok = True
    for src, want in CASES:
        got, _ = numbers_to_words(src)
        mark = "OK  " if got == want else "FAIL"
        if got != want:
            ok = False
        print(f"{mark} {src!r} -> {got!r}")
    raise SystemExit(0 if ok else 1)
