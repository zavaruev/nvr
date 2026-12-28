"""Проверки выбора устройства OpenVINO: python test_ov_device.py"""
import functools
import os
import queue
import subprocess
import sys
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import numpy as np

import ov_device

failures = 0


def check(name, ok, detail=""):
    global failures
    print(f"  {'ok' if ok else 'ОШИБКА'}: {name}" + (f" — {detail}" if not ok else ""))
    failures += not ok


class FakeCore:
    def __init__(self, *devices):
        self.available_devices = devices

    def get_property(self, device, name):
        return "Type.DISCRETE" if device == "GPU.1" else "Type.INTEGRATED"


rig = FakeCore("CPU", "GPU.0", "GPU.1", "NPU")
for requested, want in (("auto", ["NPU", "GPU.1", "GPU.0", "CPU"]),
                        ("gpu", ["GPU.1", "GPU.0", "CPU"]),
                        ("igpu", ["GPU.0", "GPU.1", "CPU"]),
                        ("cpu", ["CPU"])):
    got = ov_device.candidates(rig, requested)
    check(f"порядок для {requested}", got == want, str(got))
check("ускорителей нет", ov_device.candidates(FakeCore("CPU"), "auto") == ["CPU"])

try:
    import openvino as ov
    from openvino.runtime import opset13 as ops
except ImportError:
    ov = None
    print("  ПРОПУСК: нет openvino")

if ov is not None:
    x = ops.parameter([-1, 4], np.float32)
    ones = np.ones((1, 4), np.float32)
    with tempfile.TemporaryDirectory() as tmp:
        path = os.path.join(tmp, "m.xml")
        ov.save_model(ov.Model([ops.multiply(x, np.float32(2))], [x]), path)

        real = ov_device.probe, ov_device.candidates
        ov_device.probe = lambda model, device: "драйвер упал"
        ov_device.candidates = lambda core, requested: ["NPU", "GPU", "CPU"]
        net = ov_device.load(path)
        ov_device.probe, ov_device.candidates = real
        check("негодные устройства пропущены, причины записаны",
              net.device == "CPU" and "NPU" in net.note and "GPU" in net.note, net.note)

        # Проба прошла, а сборка падает: такого устройства здесь нет.
        real = ov_device.probe, ov_device.candidates
        ov_device.probe = lambda model, device: ""
        ov_device.candidates = lambda core, requested: ["NOPE", "CPU"]
        try:
            built = ov_device.load(path)
            check("сбой сборки после пробы: следующее устройство, причина записана",
                  built.device == "CPU" and "NOPE не подошёл" in built.note
                  and built(ones)[0][0, 0] == 2, built.note)
        except Exception as e:
            check("сбой сборки после пробы: следующее устройство, причина записана",
                  False, str(e)[:80])
        ov_device.probe, ov_device.candidates = real

        check("пакет закреплён", net._model.input(0).shape[0] == 1)

        class Lost:
            def infer(self, batch):
                time.sleep(0.05)
                raise RuntimeError("device lost")

        def break_device(device):
            pool = queue.SimpleQueue()
            for _ in range(4):
                pool.put(Lost())
            net.device, net._run = device, functools.partial(net._from_pool, pool, ov_device._infer)

        batches = [np.full((1, 4), i, np.float32) for i in range(40)]
        with ThreadPoolExecutor(8) as pool:
            def answers():
                return [r[0][0, 0] for r in pool.map(net, batches)]

            want = [2 * i for i in range(40)]
            check("потоки не путают ответы", answers() == want)
            break_device("NPU")
            check("отказ в работе у нескольких потоков: кадры досчитаны на процессоре",
                  answers() == want and net.device == "CPU")

        barrier = threading.Barrier(2, timeout=5)

        class Meet:
            def infer(self, batch):
                barrier.wait()
                return batch

        meeting = queue.SimpleQueue()
        meeting.put(Meet())
        meeting.put(Meet())
        net._run = functools.partial(net._from_pool, meeting, ov_device._infer)
        with ThreadPoolExecutor(2) as pool:
            check("два вызова считаются одновременно",
                  len(list(pool.map(net, [ones, ones]))) == 2)

        running, sizes = [], []

        class CardRequest:
            def __init__(self, factor):
                self.factor = factor

            def infer(self, batch):
                running.append(1)
                sizes.append(len(batch))
                time.sleep(0.005)
                assert len(running) == 1, "вычисления пересеклись"
                running.pop()
                return {0: batch * self.factor}

        models = [{n: CardRequest(f) for n in ov_device.BATCHES} for f in (2, 3)]
        with ThreadPoolExecutor(12) as pool:
            got = list(pool.map(
                lambda i: ov_device.CARD.infer(models[i % 2], batches[i % 40])[0], range(200)))
        check("карта: каждый вызов получил свой ответ, вычисления не пересеклись",
              all(g.shape == (1, 4) and g[0, 0] == (i % 40) * (2 + i % 2)
                  for i, g in enumerate(got)))
        check("карта: ожидающие вызовы собраны в пакеты", max(sizes) == 4, str(sizes))
        sizes.clear()
        ov_device.CARD.infer(models[0], ones)
        check("карта: одиночный вызов идёт сразу", sizes == [1], str(sizes))

        class CardLost:
            def infer(self, batch):
                raise RuntimeError("device lost")

        net.device = "GPU.1"
        net._run = functools.partial(ov_device.CARD.infer, {1: CardLost()})
        with ThreadPoolExecutor(8) as pool:
            check("отказ карты: кадры досчитаны на процессоре",
                  [r[0][0, 0] for r in pool.map(net, batches)] == want
                  and net.device == "CPU")

        class Silent:
            """Драйвер, который не отвечает, пока не отпустят."""
            released = threading.Event()

            def start_async(self, batch):
                pass

            def wait_for(self, ms):
                return self.released.wait(ms / 1000)

            def infer(self, batch):
                self.released.wait(20)

        ov_device.INFER_TIMEOUT = 0.5
        silent = queue.SimpleQueue()
        silent.put(Silent())
        for device, run in (
                ("NPU", functools.partial(net._from_pool, silent, ov_device._timed_infer)),
                ("GPU.1", functools.partial(ov_device.CARD.infer, {1: Silent()}))):
            net.device, net._run = device, run
            started = time.monotonic()
            with ThreadPoolExecutor(8) as pool:
                got = [r[0][0, 0] for r in pool.map(net, batches)]
            check(f"{device} завис: все кадры досчитаны на процессоре",
                  got == want and net.device == "CPU" and "нет ответа" in net.note
                  and time.monotonic() - started < 10, net.note)
        Silent.released.set()
        ov_device.INFER_TIMEOUT = 30

        # Как в yolox: пакет зашит в Reshape.
        x = ops.parameter([1, 2, 3], np.float32)
        hard = ov.Model([ops.reshape(x, np.array([1, 3, -1], np.int64), True)], [x])
        pair = ov_device.with_batch(hard, 2)
        data = np.arange(12, dtype=np.float32).reshape(2, 2, 3)
        check("зашитый в Reshape пакет: кадры не смешаны",
              np.array_equal(ov.Core().compile_model(pair, "CPU")(data)[0],
                             data.reshape(2, 3, 2)))
        check("исходная модель не изменена", hard.input(0).shape[0] == 1)
        merged = ov.Model([ops.reshape(x, np.array([-1, 3], np.int64), False)], [x])
        check("модель, сливающая кадры, остаётся без пакета",
              ov_device.with_batch(merged, 4) is None)

        break_device("CPU")
        try:
            net(ones)
            check("отказ процессора виден вызывающему", False)
        except RuntimeError:
            check("отказ процессора виден вызывающему", True)

        check("проба рабочего устройства", ov_device.probe(net._model, "CPU") == "")
        check("проба несуществующего", ov_device.probe(net._model, "NOPE") != "")
        y = ops.parameter([1, 4], np.float32)
        nan = ov.Model([ops.log(ops.subtract(y, np.float32(2)))], [y])
        check("NaN в ответе — отказ", "NaN" in ov_device.probe(nan, "CPU"))

# В новом процессе: взаимная блокировка возможна только при первом вызове.
FIRST_CALLS = """
import sys, threading
import numpy as np, openvino as ov, ov_device
from openvino.runtime import opset13 as ops
sys.setswitchinterval(1e-6)
x = ops.parameter([1, 4], np.float32)
net = ov_device.Net(ov.Core(), ov.Model([ops.relu(x)], [x]), "CPU", "")
start = threading.Barrier(6)
def call():
    start.wait()
    net(np.ones((1, 4), np.float32))
threads = [threading.Thread(target=call) for _ in range(6)]
[t.start() for t in threads]
[t.join() for t in threads]
"""
if ov is not None:
    try:
        done = subprocess.run([sys.executable, "-c", FIRST_CALLS], timeout=60).returncode == 0
    except subprocess.TimeoutExpired:
        done = False
    check("первые вызовы из нескольких потоков не блокируют друг друга", done)

print("ИТОГ:", "ошибок нет" if not failures else f"ошибок: {failures}")
sys.exit(1 if failures else 0)
