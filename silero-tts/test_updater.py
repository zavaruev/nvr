"""Тесты обновления моделей: сеть недоступна — модель из образа.

Запуск: python3 test_updater.py   (только стандартная библиотека)
"""
import hashlib
import json
import os
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import updater

failures = []


def check(name, condition, detail=""):
    if condition:
        print(f"  ok   {name}")
    else:
        print(f"  FAIL {name} {detail}")
        failures.append(name)


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def make_server(routes):
    """routes: path -> (body_bytes, headers_dict). HEAD отдаёт те же заголовки."""
    hits = {"GET": [], "HEAD": []}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def _serve(self, method):
            hits[method].append(self.path)
            if self.path not in routes:
                self.send_response(404)
                self.end_headers()
                return
            body, headers = routes[self.path]
            self.send_response(200)
            for k, v in headers.items():
                self.send_header(k, v)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            if method == "GET":
                self.wfile.write(body)

        def do_GET(self):
            self._serve("GET")

        def do_HEAD(self):
            self._serve("HEAD")

    srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, hits


print("== silero: модель новее запечённой ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "en"))
    with open(os.path.join(baked, "en", "v3_en.pt"), "wb") as f:
        f.write(b"old-model")
    srv, hits = make_server({
        "/v3_en.pt": (b"new-model-bytes", {
            "Last-Modified": "Wed, 01 Jan 2030 00:00:00 GMT",
        }),
    })
    base = f"http://127.0.0.1:{srv.server_address[1]}"
    manifest = {"models": [{
        "name": "en", "kind": "silero", "file": "v3_en.pt",
        "url": base + "/v3_en.pt", "sha256": sha(b"old-model"),
        "size": len(b"old-model"),
        "last_modified": "Thu, 15 Jan 2026 08:05:17 GMT",
    }]}
    updater.ensure_models(manifest, baked, vol)
    updater.maybe_update(manifest, vol)
    srv.shutdown()
    with open(os.path.join(vol, "en", "v3_en.pt"), "rb") as f:
        content = f.read()
    check("скачан новый файл", content == b"new-model-bytes", content)
    check("GET тела был ровно один", hits["GET"].count("/v3_en.pt") == 1, hits)

print("== silero: модель не новее — тело не качаем ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "en"))
    with open(os.path.join(baked, "en", "v3_en.pt"), "wb") as f:
        f.write(b"same-model")
    srv, hits = make_server({
        "/v3_en.pt": (b"same-model", {
            "Last-Modified": "Thu, 15 Jan 2026 08:05:17 GMT",
        }),
    })
    base = f"http://127.0.0.1:{srv.server_address[1]}"
    manifest = {"models": [{
        "name": "en", "kind": "silero", "file": "v3_en.pt",
        "url": base + "/v3_en.pt", "sha256": sha(b"same-model"),
        "size": len(b"same-model"),
        "last_modified": "Thu, 15 Jan 2026 08:05:17 GMT",
    }]}
    updater.ensure_models(manifest, baked, vol)
    updater.maybe_update(manifest, vol)
    srv.shutdown()
    check("HEAD был, GET тела не было", "/v3_en.pt" not in hits["GET"], hits)

print("== сеть недоступна — остаётся запечённая модель ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "en"))
    with open(os.path.join(baked, "en", "v3_en.pt"), "wb") as f:
        f.write(b"baked-model")
    manifest = {"models": [{
        "name": "en", "kind": "silero", "file": "v3_en.pt",
        "url": "http://127.0.0.1:1/v3_en.pt", "sha256": sha(b"baked-model"),
        "size": len(b"baked-model"),
        "last_modified": "Thu, 15 Jan 2026 08:05:17 GMT",
    }]}
    updater.ensure_models(manifest, baked, vol)
    updater.maybe_update(manifest, vol)  # не должна упасть
    with open(os.path.join(vol, "en", "v3_en.pt"), "rb") as f:
        check("файл на месте", f.read() == b"baked-model")

print("== hf: новая версия голоса по дереву репозитория ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "ko"))
    with open(os.path.join(baked, "ko", "voice.onnx"), "wb") as f:
        f.write(b"old-voice")
    with open(os.path.join(baked, "ko", "voice.onnx.json"), "wb") as f:
        f.write(b"{}")
    new_onnx = b"new-voice-bytes"
    tree = [{"path": "ko/ko_KR/kss/medium/voice.onnx",
             "lfs": {"oid": sha(new_onnx), "size": len(new_onnx)}},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "oid": "abc"}]
    srv, hits = make_server({
        "/api/models/testrepo/tree/main/ko?recursive=true": (
            json.dumps(tree).encode(), {"Content-Type": "application/json"}),
        "/ko/ko_KR/kss/medium/voice.onnx": (new_onnx, {}),
        "/ko/ko_KR/kss/medium/voice.onnx.json": (b'{"sample_rate": 22050}', {}),
    })
    base = f"http://127.0.0.1:{srv.server_address[1]}"
    manifest = {"models": [{
        "name": "ko", "kind": "hf", "repo": "testrepo",
        "files": [
            {"path": "ko/ko_KR/kss/medium/voice.onnx", "sha256": sha(b"old-voice")},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "sha256": sha(b"{}")},
        ],
        "resolve_base": base,
    }]}
    os.environ["SILERO_HF_BASE"] = base
    try:
        updater.ensure_models(manifest, baked, vol)
        updater.maybe_update(manifest, vol)
    finally:
        del os.environ["SILERO_HF_BASE"]
        srv.shutdown()
    with open(os.path.join(vol, "ko", "voice.onnx"), "rb") as f:
        content = f.read()
    check("onnx заменён на новый по хэшу дерева", content == new_onnx, content[:30])

print("== hf: битый дайджест не трогает живую пару ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "ko"))
    with open(os.path.join(baked, "ko", "voice.onnx"), "wb") as f:
        f.write(b"old-voice")
    with open(os.path.join(baked, "ko", "voice.onnx.json"), "wb") as f:
        f.write(b"{}")
    tree = [{"path": "ko/ko_KR/kss/medium/voice.onnx",
             "lfs": {"oid": sha(b"expected-bytes"), "size": 14}},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "oid": "abc"}]
    srv, _hits = make_server({
        "/api/models/testrepo/tree/main/ko?recursive=true": (
            json.dumps(tree).encode(), {"Content-Type": "application/json"}),
        "/ko/ko_KR/kss/medium/voice.onnx": (b"evil-bytes!!", {}),
        "/ko/ko_KR/kss/medium/voice.onnx.json": (b'{"hacked": true}', {}),
    })
    base = f"http://127.0.0.1:{srv.server_address[1]}"
    manifest = {"models": [{
        "name": "ko", "kind": "hf", "repo": "testrepo",
        "files": [
            {"path": "ko/ko_KR/kss/medium/voice.onnx", "sha256": sha(b"old-voice")},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "sha256": sha(b"{}")},
        ],
        "resolve_base": base,
    }]}
    os.environ["SILERO_HF_BASE"] = base
    try:
        updater.ensure_models(manifest, baked, vol)
        updater.maybe_update(manifest, vol)
    finally:
        del os.environ["SILERO_HF_BASE"]
        srv.shutdown()
    with open(os.path.join(vol, "ko", "voice.onnx"), "rb") as f:
        onnx_after = f.read()
    with open(os.path.join(vol, "ko", "voice.onnx.json"), "rb") as f:
        json_after = f.read()
    check("onnx остался старым при битой поставке", onnx_after == b"old-voice", onnx_after)
    check("конфиг тоже не тронут", json_after == b"{}", json_after)

print("== hf: обновился только конфиг ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "ko"))
    with open(os.path.join(baked, "ko", "voice.onnx"), "wb") as f:
        f.write(b"same-voice")
    with open(os.path.join(baked, "ko", "voice.onnx.json"), "wb") as f:
        f.write(b"{}")
    tree = [{"path": "ko/ko_KR/kss/medium/voice.onnx",
             "lfs": {"oid": sha(b"same-voice"), "size": 10}},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "oid": "def"}]
    srv, _hits = make_server({
        "/api/models/testrepo/tree/main/ko?recursive=true": (
            json.dumps(tree).encode(), {"Content-Type": "application/json"}),
        "/ko/ko_KR/kss/medium/voice.onnx.json": (b'{"sample_rate": 22050}', {}),
    })
    base = f"http://127.0.0.1:{srv.server_address[1]}"
    manifest = {"models": [{
        "name": "ko", "kind": "hf", "repo": "testrepo",
        "files": [
            {"path": "ko/ko_KR/kss/medium/voice.onnx", "sha256": sha(b"same-voice")},
            {"path": "ko/ko_KR/kss/medium/voice.onnx.json", "sha256": sha(b"{}")},
        ],
        "resolve_base": base,
    }]}
    os.environ["SILERO_HF_BASE"] = base
    try:
        updater.ensure_models(manifest, baked, vol)
        updater.maybe_update(manifest, vol)
    finally:
        del os.environ["SILERO_HF_BASE"]
        srv.shutdown()
    with open(os.path.join(vol, "ko", "voice.onnx.json"), "rb") as f:
        check("конфиг заменён без смены весов",
              f.read() == b'{"sample_rate": 22050}')

print("== ensure чинит оборванную копию из тома ==")
with tempfile.TemporaryDirectory() as td:
    baked = os.path.join(td, "baked")
    vol = os.path.join(td, "vol")
    os.makedirs(os.path.join(baked, "en"))
    os.makedirs(os.path.join(vol, "en"))
    with open(os.path.join(baked, "en", "v3_en.pt"), "wb") as f:
        f.write(b"baked-model")
    with open(os.path.join(vol, "en", "v3_en.pt"), "wb") as f:
        f.write(b"partial-")
    manifest = {"models": [{
        "name": "en", "kind": "silero", "file": "v3_en.pt",
        "url": "http://127.0.0.1:1/v3_en.pt", "sha256": sha(b"baked-model"),
        "size": len(b"baked-model"),
        "last_modified": "Thu, 15 Jan 2026 08:05:17 GMT",
    }]}
    updater.ensure_models(manifest, baked, vol)
    with open(os.path.join(vol, "en", "v3_en.pt"), "rb") as f:
        check("повреждённый файл восстановлен из запечённого",
              f.read() == b"baked-model")

print()
if failures:
    print(f"провалено: {len(failures)}")
    for name in failures:
        print(f"  - {name}")
    sys.exit(1)
print("все проверки пройдены")
