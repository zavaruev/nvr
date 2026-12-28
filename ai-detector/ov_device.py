"""Выбор устройства для моделей OpenVINO: NPU, видеокарта Intel, процессор."""
from __future__ import annotations

import functools
import logging
import os
import queue
import subprocess
import sys
import tempfile
import threading
from concurrent.futures import Future
from concurrent.futures import TimeoutError as FutureTimeout

import numpy as np

logger = logging.getLogger("ai-detector.ov-device")

# С запасом: на слабой встроенной графике сборка модели идёт десятки секунд.
PROBE_TIMEOUT = 120

# Дольше любого обычного вызова вместе с очередью: столько молчит только
# зависший драйвер.
INFER_TIMEOUT = 30

# Размеры пакета на дискретной карте, от большего к меньшему.
BATCHES = (4, 2, 1)


# Первое обращение к данным тензора в процессе не потокобезопасно: два
# потока намертво блокируют друг друга внутри OpenVINO.
_first_run_lock = threading.Lock()


# Зависшее держим до конца процесса: освобождение ждало бы драйвер.
_hung = []


def _infer(request, batch):
    return request.infer(batch)


def _timed_infer(request, batch):
    request.start_async(batch)
    if not request.wait_for(int(INFER_TIMEOUT * 1000)):
        _hung.append(request)
        raise _no_answer()
    return request.results


def _no_answer() -> TimeoutError:
    return TimeoutError(f"нет ответа за {INFER_TIMEOUT} с")


def _first_run(request, infer) -> None:
    with _first_run_lock:
        infer(request, np.zeros(request.get_input_tensor().shape, np.float32))


def _is_discrete(core, device: str) -> bool:
    return device.startswith("GPU") and \
        "DISCRETE" in str(core.get_property(device, "DEVICE_TYPE"))


def candidates(core, requested: str) -> list[str]:
    """Устройства в порядке попыток.

    gpu — сначала дискретная видеокарта, igpu — сначала встроенная.
    """
    if requested == "cpu":
        return ["CPU"]
    available = core.available_devices
    gpus = [d for d in available if d.startswith("GPU")]
    gpus.sort(key=lambda d: _is_discrete(core, d) == (requested == "igpu"))
    npus = [d for d in available if d.startswith("NPU")]
    return (npus if requested == "auto" else []) + gpus + ["CPU"]


def fix_batch(model) -> None:
    """Закрепляет пакет 1: на динамическом компилятор NPU роняет процесс."""
    shape = model.input(0).partial_shape
    if shape[0].is_dynamic:
        shape[0] = 1
        model.reshape(shape)


def with_batch(model, size: int):
    """Копия модели с пакетом size; None, если модель его не поддерживает."""
    from openvino.runtime import opset13 as ops

    model = model.clone()
    for node in model.get_ordered_ops():
        if node.get_type_name() != "Reshape" or \
                not node.get_attributes().get("special_zero"):
            continue
        target = node.input_value(1).get_node()
        if target.get_type_name() != "Constant":
            continue
        dims = np.array(target.get_data())
        if dims.size > 1 and dims[0] == 1:
            # 0 — взять размер у входа: выгрузка зашивает сюда пакет 1.
            dims[0] = 0
            node.input(1).replace_source_output(ops.constant(dims).output(0))
    shape = model.input(0).partial_shape
    shape[0] = size
    try:
        model.reshape(shape)
    except RuntimeError:
        return None
    if any(out.partial_shape[0] != size for out in model.outputs):
        return None
    return model


class Card:
    """Единственный поток, который считает на дискретной карте.

    Драйвер Arc при пересечении вычислений молча отдаёт чужие ответы, даже
    между разными моделями. Вызовы одной модели, успевшие встать в очередь,
    уходят одним пакетом; ждать наполнения пакета поток не будет.
    """

    def __init__(self):
        self.lock = threading.Lock()
        self._ready = threading.Condition()
        self._jobs = []
        threading.Thread(target=self._loop, daemon=True, name="ov-card").start()

    def infer(self, requests: dict, batch):
        """requests — запросы одной модели по размеру пакета."""
        job = (requests, batch, Future())
        with self._ready:
            self._jobs.append(job)
            self._ready.notify()
        try:
            return job[2].result(INFER_TIMEOUT)
        except FutureTimeout:
            raise _no_answer() from None

    def _take(self) -> list:
        with self._ready:
            while not self._jobs:
                self._ready.wait()
            requests = self._jobs[0][0]
            same = [j for j in self._jobs if j[0] is requests]
            jobs = same[:next(n for n in BATCHES if n in requests and n <= len(same))]
            taken = set(map(id, jobs))
            self._jobs = [j for j in self._jobs if id(j) not in taken]
            return jobs

    def _loop(self):
        while True:
            jobs = self._take()
            try:
                batch = np.concatenate([j[1] for j in jobs])
                with self.lock:
                    outputs = list(jobs[0][0][len(jobs)].infer(batch).values())
                for i, job in enumerate(jobs):
                    job[2].set_result([out[i:i + 1] for out in outputs])
            except Exception as e:
                for job in jobs:
                    if not job[2].done():
                        job[2].set_exception(e)


# Один на процесс: вторая очередь вернула бы пересечения.
CARD = Card()


def probe(model, device: str) -> str:
    """Пробный проход; возвращает причину отказа или пустую строку.

    В отдельном процессе, потому что сбой драйвера бывает падением, а не
    исключением, и уронил бы весь детектор.
    """
    import openvino as ov

    with tempfile.TemporaryDirectory() as tmp:
        path = os.path.join(tmp, "model.xml")
        ov.save_model(model, path, compress_to_fp16=False)
        try:
            res = subprocess.run([sys.executable, __file__, device, path],
                                 capture_output=True, text=True, timeout=PROBE_TIMEOUT)
        except subprocess.TimeoutExpired:
            return f"нет ответа за {PROBE_TIMEOUT} с"
    if res.returncode < 0:
        return f"драйвер упал (сигнал {-res.returncode})"
    return _last_line(res.stderr) if res.returncode else ""


def _last_line(text) -> str:
    return (str(text).strip().splitlines() or ["причина неизвестна"])[-1][:200]


class Net:
    """Собранная сеть для многих потоков; при отказе ускорителя уходит на процессор.

    Пул нужен, чтобы потоки считали параллельно: вызов самой CompiledModel
    идёт через один общий запрос. Ответ читают по номеру выхода: порты
    после перехода на процессор уже другие.
    """

    def __init__(self, core, model, device: str, note: str):
        self._core = core
        self._model = model
        self._lock = threading.Lock()
        self.note = note
        self._compile(device)

    def _compile(self, device: str) -> None:
        if _is_discrete(self._core, device):
            requests = {}
            if not CARD.lock.acquire(timeout=INFER_TIMEOUT):
                raise _no_answer()
            try:
                for size in BATCHES:
                    model = self._model if size == 1 else with_batch(self._model, size)
                    if model is not None:
                        net = self._core.compile_model(model, device)
                        requests[size] = net.create_infer_request()
                        _first_run(requests[size], _timed_infer)
            finally:
                CARD.lock.release()
            self.outputs = net.outputs
            self.device = device
            self._run = functools.partial(CARD.infer, requests)
            return
        # На видеокарте THROUGHPUT включает сбор пакета с ожиданием до секунды.
        hint = "LATENCY" if device.startswith("GPU") else "THROUGHPUT"
        net = self._core.compile_model(self._model, device, {"PERFORMANCE_HINT": hint})
        # У процессора предела нет: уходить с него некуда.
        infer = _infer if device == "CPU" else _timed_infer
        pool = queue.SimpleQueue()
        # Не меньше двух: второй запрос ждёт в очереди устройства, и оно не простаивает.
        for _ in range(max(2, net.get_property("OPTIMAL_NUMBER_OF_INFER_REQUESTS"))):
            request = net.create_infer_request()
            _first_run(request, infer)
            pool.put(request)
        self.outputs = net.outputs
        self.device = device
        self._run = functools.partial(self._from_pool, pool, infer)

    def __call__(self, batch):
        run = self._run
        try:
            return run(batch)
        except Exception as e:
            if isinstance(e, TimeoutError):
                _hung.append(run)
            with self._lock:
                # Сеть мог сменить другой поток, отказавший раньше.
                if self._run is run:
                    if self.device == "CPU":
                        raise
                    self.note = f"{self.device} отказал в работе: {_last_line(e)}"
                    logger.warning(f"{self.note}; считаю на процессоре")
                    self._compile("CPU")
            return self._run(batch)

    @staticmethod
    def _from_pool(pool, infer, batch):
        try:
            request = pool.get(timeout=None if infer is _infer else INFER_TIMEOUT)
        except queue.Empty:
            raise _no_answer() from None
        try:
            return infer(request, batch)
        finally:
            pool.put(request)


def load(model_path: str, requested: str = "auto", prepare=None) -> Net:
    """Собирает модель на первом устройстве, которое прошло пробу и сборку.

    prepare — правка графа до сборки.
    """
    from openvino import Core

    core = Core()
    model = core.read_model(model_path)
    fix_batch(model)
    if prepare is not None:
        prepare(model)
    name = os.path.basename(model_path)
    queue = candidates(core, requested)
    notes = []
    if requested in ("gpu", "igpu") and queue == ["CPU"]:
        notes.append("видеокарта Intel не найдена")
    for device in queue[:-1]:
        reason = probe(model, device)
        if not reason:
            try:
                net = Net(core, model, device, "; ".join(notes))
                logger.info(f"{name}: считаю на {device}")
                return net
            except Exception as e:
                reason = _last_line(e)
        notes.append(f"{device} не подошёл: {reason}")
        logger.warning(f"{name}: {notes[-1]}")
    logger.info(f"{name}: считаю на CPU")
    return Net(core, model, "CPU", "; ".join(notes))


if __name__ == "__main__":
    import openvino as ov

    net = ov.Core().compile_model(sys.argv[2], sys.argv[1])
    result = net(np.random.default_rng(0).random(list(net.input(0).shape), np.float32))
    if not all(np.isfinite(result[i]).all() for i in range(len(net.outputs))):
        sys.exit("NaN или бесконечность в ответе")
