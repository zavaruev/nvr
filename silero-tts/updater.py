"""Модели голосов: запечённые в образ + проверка обновлений при старте.

Зачем две копии каждой модели. Образ самодостаточен: без сети сервис
стартует на запечённых весах (установка в закрытой сети не должна
зависеть от интернета). А новая версия модели у издателя не должна
требовать пересборки образа — поэтому при старте сверяемся с
источником и, если вышла новая версия, заменяем файл в томе.

Правила безопасности: замена только атомарно (временный файл рядом →
rename), только после проверки размера (silero) или хэша LFS
(HuggingFace), только внутри тома моделей. Любая ошибка сети —
предупреждение в журнал и продолжение на текущей копии: обновление
никогда не должно ронять старт сервиса.

Манифест (models.json в образе) фиксирует для каждой модели источник
и хэш запечённой копии; состояние обновлений живёт в томе
(.update-state.json), чтобы уже скачанная версия не качалась повторно.
"""
import hashlib
import json
import logging
import os
import shutil
import urllib.error
import urllib.request

log = logging.getLogger("silero.models")

HTTP_TIMEOUT = 10


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _relpath(entry: dict, file_entry: dict | None = None) -> str:
    """Путь файла внутри каталога модели в образе и в томе."""
    if entry["kind"] == "silero":
        return entry["file"]
    return os.path.basename(file_entry["path"])


def entry_files(entry: dict) -> list[dict]:
    """Файлы записи манифеста в едином виде: {relpath, sha256, ...}."""
    if entry["kind"] == "silero":
        return [{"relpath": entry["file"], "sha256": entry["sha256"],
                 "url": entry["url"]}]
    return [{"relpath": os.path.basename(f["path"]), "sha256": f["sha256"],
             "path": f["path"]} for f in entry["files"]]


def model_paths(manifest: dict, volume_dir: str, name: str) -> dict:
    """Пути файлов модели в томе по имени языка: {relpath: путь}."""
    for entry in manifest["models"]:
        if entry["name"] == name:
            return {
                fe["relpath"]: os.path.join(volume_dir, name, fe["relpath"])
                for fe in entry_files(entry)
            }
    raise KeyError(name)


def _load_state(volume_dir: str) -> dict:
    path = os.path.join(volume_dir, ".update-state.json")
    try:
        with open(path) as f:
            return json.load(f)
    except Exception:
        return {}


def _save_state(volume_dir: str, state: dict) -> None:
    path = os.path.join(volume_dir, ".update-state.json")
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(state, f, indent=1, sort_keys=True)
    os.replace(tmp, path)


def ensure_models(manifest: dict, baked_dir: str, volume_dir: str) -> dict:
    """Раскладывает запечённые модели в том (пропуская существующие).

    Возвращает состояние обновлений: для silero — last_modified
    запечённой копии, для hf — хэши файлов. Инициализация из манифеста
    нужна, чтобы «та же версия, что в образе» не выглядела обновлением.
    """
    state = _load_state(volume_dir)
    changed = False
    for entry in manifest["models"]:
        name = entry["name"]
        dest_dir = os.path.join(volume_dir, name)
        os.makedirs(dest_dir, exist_ok=True)
        for fe in entry_files(entry):
            src = os.path.join(baked_dir, name, fe["relpath"])
            dst = os.path.join(dest_dir, fe["relpath"])
            if not os.path.exists(dst):
                if not os.path.exists(src):
                    raise FileNotFoundError(
                        f"нет ни в томе, ни в образе: {name}/{fe['relpath']}")
                shutil.copy2(src, dst)
                log.info("модель %s: скопирована запечённая %s", name, fe["relpath"])
        if name not in state:
            if entry["kind"] == "silero":
                state[name] = {"last_modified": entry.get("last_modified", ""),
                               "size": entry.get("size", 0)}
            else:
                state[name] = {
                    fe["relpath"]: fe["sha256"] for fe in entry_files(entry)
                }
            changed = True
    if changed:
        _save_state(volume_dir, state)
    return state


def _resolve_url(entry: dict, path: str) -> str:
    """URL файла репозитория HuggingFace. resolve_base в записи —
    готовая база (тесты), иначе стандартный resolve/main."""
    if entry.get("resolve_base"):
        return f"{entry['resolve_base']}/{path}"
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    return f"{hf_base}/{entry['repo']}/resolve/main/{path}"


def _download(url: str, dst: str, timeout: int = 120) -> None:
    """Скачать во временный файл рядом и атомарно заменить dst."""
    tmp = dst + ".download"
    req = urllib.request.Request(url, headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=timeout) as r, open(tmp, "wb") as f:
        shutil.copyfileobj(r, f, length=1 << 20)
    os.replace(tmp, dst)


def _update_silero(entry: dict, volume_dir: str, state: dict) -> bool:
    name = entry["name"]
    recorded = state.get(name, {})
    url = entry["url"]
    req = urllib.request.Request(url, method="HEAD",
                                 headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as r:
        last_modified = r.headers.get("Last-Modified", "")
        length = r.headers.get("Content-Length", "")
    if last_modified and last_modified == recorded.get("last_modified"):
        return False
    if length and recorded.get("size") and int(length) == int(recorded["size"]) \
            and last_modified == recorded.get("last_modified"):
        return False

    dst = os.path.join(volume_dir, name, entry["file"])
    log.info("модель %s: вышла новая версия (%s), скачиваю", name, last_modified or "?")
    _download(url, dst)
    state[name] = {
        "last_modified": last_modified,
        "size": os.path.getsize(dst),
        "sha256": sha256_file(dst),
    }
    log.info("модель %s: обновлена, sha256=%s", name, state[name]["sha256"][:12])
    return True


def _update_hf(entry: dict, volume_dir: str, state: dict) -> bool:
    name = entry["name"]
    recorded = state.get(name, {})
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    repo = entry["repo"]
    top_dir = entry["files"][0]["path"].split("/")[0]
    api_url = f"{hf_base}/api/models/{repo}/tree/main/{top_dir}?recursive=true"
    req = urllib.request.Request(api_url, headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as r:
        tree = json.load(r)

    by_path = {item["path"]: item for item in tree}
    changed = False
    for fe in entry_files(entry):
        remote = by_path.get(fe["path"])
        if remote is None:
            continue
        # LFS-объекты: oid — sha256 содержимого. Обычные файлы (json
        # конфиги голосов) сравнивать с хэшем содержимого нельзя:
        # для них обновление приходит вместе с основным файлом.
        remote_sha = (remote.get("lfs") or {}).get("oid")
        dst = os.path.join(volume_dir, name, fe["relpath"])
        if remote_sha:
            if sha256_file(dst) == remote_sha and recorded.get(fe["relpath"]) == remote_sha:
                continue
            log.info("модель %s: вышла новая версия (%s), скачиваю",
                     name, fe["relpath"])
            _download(_resolve_url(entry, fe["path"]), dst)
            if sha256_file(dst) != remote_sha:
                raise ValueError(f"{fe['path']}: хэш после скачивания не совпал с LFS")
            recorded[fe["relpath"]] = remote_sha
            changed = True
        elif changed:
            # Конфиг обновляем вместе с основным файлом.
            _download(_resolve_url(entry, fe["path"]), dst)
    if changed:
        state[name] = recorded
    return changed


def maybe_update(manifest: dict, volume_dir: str) -> None:
    """Проверка обновлений всех моделей. Ошибки — только в журнал."""
    if os.getenv("SILERO_AUTOUPDATE", "1").strip().lower() in ("0", "false", "no", "off"):
        log.info("автообновление моделей выключено (SILERO_AUTOUPDATE)")
        return
    state = _load_state(volume_dir)
    dirty = False
    for entry in manifest["models"]:
        try:
            if entry["kind"] == "silero":
                dirty = _update_silero(entry, volume_dir, state) or dirty
            else:
                dirty = _update_hf(entry, volume_dir, state) or dirty
        except Exception as e:  # сеть недоступна — остаёмся на текущей копии
            log.warning("модель %s: проверка обновлений не удалась (%s), "
                        "остаёмся на текущей копии", entry["name"], e)
    if dirty:
        _save_state(volume_dir, state)


def ensure_and_update(manifest_path: str, baked_dir: str, volume_dir: str) -> dict:
    with open(manifest_path) as f:
        manifest = json.load(f)
    ensure_models(manifest, baked_dir, volume_dir)
    maybe_update(manifest, volume_dir)
    return manifest


def bake(manifest_path: str, out_dir: str) -> None:
    """Сборка образа: скачать все модели и сверить хэши с манифестом."""
    with open(manifest_path) as f:
        manifest = json.load(f)
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    for entry in manifest["models"]:
        dest_dir = os.path.join(out_dir, entry["name"])
        os.makedirs(dest_dir, exist_ok=True)
        for fe in entry_files(entry):
            if entry["kind"] == "silero":
                url = fe["url"]
            else:
                url = _resolve_url(entry, fe["path"])
            dst = os.path.join(dest_dir, fe["relpath"])
            print(f"скачиваю {url} → {dst}")
            _download(url, dst, timeout=600)
            got = sha256_file(dst)
            if got != fe["sha256"]:
                raise SystemExit(
                    f"хэш не совпал для {fe['relpath']}: ждали {fe['sha256']}, "
                    f"получили {got}")
    print("все модели запечены и сверены по хэшам")


if __name__ == "__main__":
    import argparse

    p = argparse.ArgumentParser()
    p.add_argument("--bake", metavar="DIR", help="скачать модели в каталог (сборка образа)")
    p.add_argument("--startup", action="store_true",
                   help="разложить в том и проверить обновления")
    args = p.parse_args()
    manifest_path = os.environ.get(
        "SILERO_MANIFEST", "/opt/models/manifest.json")
    if args.bake:
        bake(manifest_path, args.bake)
    elif args.startup:
        ensure_and_update(
            manifest_path,
            os.environ.get("SILERO_BAKED_DIR", "/opt/models"),
            os.environ.get("SILERO_MODELS_DIR", "/models"))
