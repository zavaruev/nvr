"""Тесты оценки скорости по двум рубежам.

Проверяем то, что определяет итоговую цифру: геометрию знака (с какой
стороны линии точка), интерполяцию момента пересечения и отбраковку
неправдоподобных замеров. Камеру и видеокарту для этого не нужно —
модуль speed.py без ввода-вывода.

Проезд в тестах не «ровный по кадру», а настоящий: машина едет с
постоянной скоростью по дороге (метры), а кадр получается перспективной
проекцией. Ровное движение по пикселям — это, наоборот, разгон: у
камеры ближняя часть дороги занимает больше пикселей, чем дальняя.
"""

import speed as sp

# Кадр 960x540 (16:9) — тот же размер, что у детектора по умолчанию.
W, H = 960, 540

# Два рубежа поперёк дороги: A — ближе к камере (ниже в кадре),
# B — дальше. 12 метров между ними.
LINE_A = ({"x": 0.1, "y": 0.60}, {"x": 0.9, "y": 0.60})
LINE_B = ({"x": 0.1, "y": 0.40}, {"x": 0.9, "y": 0.40})


def _y_of_s(s: float) -> float:
    """Перспектива дороги: метры от рубежа A → строка кадра (доли).

    y(s) = 0.2 + 4.8/(s+12): при s=0 (рубеж A) это 0.6, при s=12
    (рубеж B) — 0.4, вдали сходится к горизонту 0.2. Обратная величина —
    ровно то, как выглядит уходящая от камеры прямая дорога.
    """
    return 0.2 + 4.8 / (s + 12.0)


def _cfg(distance_m=12.0, **kw):
    return sp.SpeedConfig(enabled=True, line_a=LINE_A, line_b=LINE_B,
                          distance_m=distance_m, **kw)


def _drive(est, cfg, speed_kmh, s_from=-6.0, s_to=18.0, fps=15.0, t0=1000.0,
           track=1, camera="cam1", hits=None):
    """Прогоняет ровный проезд с заданной скоростью; возвращает замер."""
    v = speed_kmh / 3.6
    # Модуль: обратный проезд идёт от большего s к меньшему.
    duration = abs(s_to - s_from) / v
    n = max(1, int(duration * fps))
    hit = None
    for i in range(n + 1):
        share = i / n
        t = t0 + share * duration
        s = s_from + (s_to - s_from) * share
        m = est.update(camera, track, {"x": 0.5, "y": _y_of_s(s)}, t,
                       cfg, W, H)
        if m is not None:
            if hits is not None:
                hits.append(m)
            hit = m
    return hit


def test_signed_distance_sign_and_value():
    # Точка на линии — ноль.
    d = sp.signed_distance_px({"x": 0.5, "y": 0.6}, LINE_A, W, H)
    assert abs(d) < 1e-6
    # Ниже линии (0.7) и выше (0.5) — разные знаки, по 0.1 кадра = 54 px.
    below = sp.signed_distance_px({"x": 0.5, "y": 0.7}, LINE_A, W, H)
    above = sp.signed_distance_px({"x": 0.5, "y": 0.5}, LINE_A, W, H)
    assert abs(abs(below) - 0.1 * H) < 1e-6
    assert abs(abs(above) - 0.1 * H) < 1e-6
    assert below * above < 0


def test_degenerate_line_has_no_side():
    line = ({"x": 0.5, "y": 0.5}, {"x": 0.5, "y": 0.5})
    assert sp.signed_distance_px({"x": 0.9, "y": 0.1}, line, W, H) == 0.0


def test_straight_pass_gives_speed():
    # 60 км/ч, 12 м между рубежами: машина должна проехать их за 0,72 с.
    est = sp.SpeedEstimator()
    hit = _drive(est, _cfg(), 60.0, fps=15.0)
    assert hit is not None
    assert abs(hit.speed_kmh - 60.0) < 3.0, hit
    assert hit.direction == "forward"
    assert abs(hit.seconds - 0.72) < 0.05
    assert hit.frames >= 4


def test_fast_pass_gives_speed():
    # 110 км/ч: между кадрами 15 к/с машина успевает проехать 2 метра,
    # зато кадров между рубежами мало — проверяем, что не рассыпается.
    est = sp.SpeedEstimator()
    hit = _drive(est, _cfg(), 110.0, fps=15.0)
    assert hit is not None
    assert abs(hit.speed_kmh - 110.0) < 14.0, hit
    assert hit.direction == "forward"


def test_opposite_direction_is_backward():
    est = sp.SpeedEstimator()
    hit = _drive(est, _cfg(), 60.0, s_from=18.0, s_to=-6.0, fps=15.0)
    assert hit is not None
    assert abs(hit.speed_kmh - 60.0) < 3.0
    assert hit.direction == "backward"


def test_speed_scales_with_distance():
    # Та же запись, но расстояние между рубежами по ошибке в два раза
    # больше — вдвое больше и скорость. Это и есть главное ограничение
    # метода: цифра верна ровно настолько, насколько верна дистанция.
    est = sp.SpeedEstimator()
    hit = _drive(est, _cfg(24.0), 60.0, fps=15.0)
    assert abs(hit.speed_kmh - 120.0) < 6.0, hit


def test_half_pass_is_not_measured():
    # Машина въехала, но до второго рубежа не доехала — замера нет.
    est = sp.SpeedEstimator()
    assert _drive(est, _cfg(), 60.0, s_from=-6.0, s_to=6.0, fps=15.0) is None


def test_slow_and_fast_are_dropped():
    # 4 км/ч — медленнее правдоподобного: шум, а не проезд.
    est = sp.SpeedEstimator()
    assert _drive(est, _cfg(min_kmh=5.0), 4.0, fps=15.0) is None
    # 300 км/ч — быстрее правдоподобного: трек перескочил на другую
    # машину или дистанция в настройках неверна.
    est = sp.SpeedEstimator()
    assert _drive(est, _cfg(max_kmh=250.0), 300.0, fps=15.0) is None


def test_measurement_is_reported_once_per_pass():
    est = sp.SpeedEstimator()
    hits = []
    _drive(est, _cfg(), 60.0, fps=15.0, hits=hits)
    # За проезд — ровно один замер, хотя кадров между рубежами много.
    assert len(hits) == 1, len(hits)


def test_crossing_twice_gives_two_measurements():
    # Машина проехала, развернулась и поехала обратно: два проезда — два
    # замера, и второй с другим направлением.
    est = sp.SpeedEstimator()
    hits = []
    _drive(est, _cfg(), 60.0, s_from=-6.0, s_to=18.0, fps=15.0, hits=hits)
    _drive(est, _cfg(), 60.0, s_from=18.0, s_to=-6.0, fps=15.0, t0=1200.0,
           hits=hits)
    dirs = [m.direction for m in hits]
    assert dirs == ["forward", "backward"], dirs


def test_new_track_after_long_gap_starts_over():
    est = sp.SpeedEstimator()
    cfg = _cfg()
    # Первая половина проезда, потом трек потерялся на 10 секунд, а когда
    # появился снова — это уже другая машина за вторым рубежом.
    for i in range(20):
        est.update("cam1", 3, {"x": 0.5, "y": 0.7 - 0.005 * i},
                   3000.0 + 0.1 * i, cfg, W, H)
    m = est.update("cam1", 3, {"x": 0.5, "y": 0.3}, 3010.0, cfg, W, H)
    assert m is None


def test_other_cameras_and_tracks_do_not_mix():
    est = sp.SpeedEstimator()
    cfg = _cfg()
    # Два трека на разных камерах идут синхронно: каждый должен получить
    # свой замер, а не средний на двоих.
    first, second = [], []
    _drive(est, cfg, 60.0, fps=15.0, camera="cam1", track=1, hits=first)
    _drive(est, cfg, 60.0, fps=15.0, camera="cam2", track=1, hits=second)
    assert len(first) == 1 and len(second) == 1
    assert abs(first[0].speed_kmh - 60.0) < 3.0
    assert abs(second[0].speed_kmh - 60.0) < 3.0


def test_jitter_on_the_line_does_not_give_speed():
    # Машина стоит на рубеже, а рамка дрожит на пиксель туда-сюда.
    est = sp.SpeedEstimator()
    cfg = _cfg()
    hits = 0
    for i in range(40):
        y = 0.6 + (0.002 if i % 2 else -0.002)  # колеблется вокруг рубежа A
        m = est.update("cam1", 9, {"x": 0.5, "y": y}, 5000.0 + 0.1 * i, cfg, W, H)
        if m is not None:
            hits += 1
    assert hits == 0


def test_config_from_dict_parses_and_rejects_garbage():
    cfg = sp.SpeedConfig.from_dict({
        "enabled": True,
        "line_a": [{"x": 0.1, "y": 0.6}, {"x": 0.9, "y": 0.6}],
        "line_b": [{"x": 0.1, "y": 0.4}, {"x": 0.9, "y": 0.4}],
        "distance_m": 12,
    })
    assert cfg.usable
    assert cfg.distance_m == 12.0
    # Половина линии, строка вместо точки, пустой объект — не калибровка.
    assert not sp.SpeedConfig.from_dict({"enabled": True, "line_a": [{"x": 0.1}],
                                         "line_b": [], "distance_m": 5}).usable
    assert not sp.SpeedConfig.from_dict({"enabled": True}).usable
    assert not sp.SpeedConfig.from_dict(None).usable
    # Линия есть, а расстояние не задано — считать нечего.
    assert not sp.SpeedConfig.from_dict({
        "enabled": True,
        "line_a": [{"x": 0.1, "y": 0.6}, {"x": 0.9, "y": 0.6}],
        "line_b": [{"x": 0.1, "y": 0.4}, {"x": 0.9, "y": 0.4}],
        "distance_m": 0,
    }).usable


def test_metadata_keys_match_backend():
    m = sp.SpeedMeasurement(speed_kmh=73.44, direction="forward",
                            seconds=0.59, distance_m=12.0, frames=6)
    meta = m.to_metadata()
    assert meta["speed_kmh"] == 73.4
    assert meta["speed_dir"] == "forward"
    assert meta["speed_span_m"] == 12.0
    assert meta["speed_frames"] == 6


def test_rare_frames_still_give_right_speed():
    # Кадры редкие (5 к/с = 0,2 с): между рубежами всего два-три кадра.
    # Без интерполяции момента пересечения 60 км/ч превращались бы в
    # 43 или 90 — интерполяция и есть то, что держит точность.
    est = sp.SpeedEstimator()
    hit = _drive(est, _cfg(), 60.0, fps=5.0)
    assert hit is not None
    assert abs(hit.speed_kmh - 60.0) < 10.0, hit


def _run_all():
    names = [n for n in sorted(globals()) if n.startswith("test_")]
    for name in names:
        globals()[name]()
        print(f"  ok {name}")
    print(f"всего {len(names)} тестов")


if __name__ == "__main__":
    _run_all()
