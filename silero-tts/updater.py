"""Модели голосов: запечённые в образ + проверка обновлений при старте.

Зачем две копии каждой модели. Образ самодостаточен: без сети сервис
стартует на запечённых весах (установка в закрытой сети не должна
зависеть от интернета). А новая версия модели у издателя не должна
требовать пересборки образа — поэтому при старте сверяемся с
источником и, если вышла новая версия, заменяем файл в томе.

Как устроены замены. Скачивание идёт во временный файл рядом с целью,
проверяется (размер у Silero, хэш LFS у HuggingFace) и только потом
атомарно заменяет цель через rename. Голос Piper — пара файлов
(onnx+конфиг): обновляются обе только после успешной проверки обеих,
иначе в томе осталась бы новая модель со старым конфигом. Битый или
оборванный файл в томе при старте чинится из запечённой копии, даже
если автообновление выключено: иначе оборванная первая копия
оставалась навсегда.

Манифест (models.json в образе) фиксирует источник и хэш запечённой
копии. Сборка качает HF-файлы по закреплённому коммиту репозитория,
а автообновление проверяет дерево main: если издатель заменит файл
по тому же URL, сборка упадёт по хэшу — манифест надо обновлять
осознанно, а не пересобирать молча на других байтах.

Состояние обновлений живёт в томе (.update-state.json): хэши файлов
как после последней успешной проверки/замены.
"""
import hashlib
import json
import logging
import os
import shutil
import urllib.error
import urllib.parse
import urllib.request

log = logging.getLogger("silero.models")

# Проверка обновлений при старте не должна задерживать запуск: 10 с на
# HEAD/tree-запрос достаточно для живой сети, а медленная дождётся
# следующего старта — актуальность моделей важнее скорости старта
# только когда сеть быстрая.
HTTP_TIMEOUT = 10


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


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


def _expected_sha(entry: dict, fe: dict, state: dict) -> str:
    """Хэш поколения, которое должно лежать в томе сейчас.

    После успешного автообновления в состоянии лежит хэш нового
    поколения; до него — хэш запечённой копии из манифеста.
    """
    rec = state.get(entry["name"], {})
    if entry["kind"] == "silero":
        return rec.get("sha256") or fe["sha256"]
    return rec.get(fe["relpath"]) or fe["sha256"]


def _restore_from_baked(entry: dict, fe: dict, src: str, dst: str) -> bool:
    """Скопировать запечённый файл в том через временный + проверку хэша."""
    if sha256_file(src) != fe["sha256"]:
        log.error("запечённый файл %s не совпал с манифестом, не трогаю том", src)
        return False
    tmp = dst + ".restore"
    shutil.copy2(src, tmp)
    if sha256_file(tmp) != fe["sha256"]:
        os.remove(tmp)
        log.error("копия %s в том не прошла проверку хэша", dst)
        return False
    os.replace(tmp, dst)
    return True


def ensure_models(manifest: dict, baked_dir: str, volume_dir: str) -> dict:
    """Раскладывает запечённые модели в том, чинит повреждённые копии.

    Существующий файл считается годным только при совпадении хэша с
    ожидаемым поколением: оборванная первая копия иначе жила бы вечно
    и падала уже в загрузке модели.
    """
    state = _load_state(volume_dir)
    changed = False
    for entry in manifest["models"]:
        name = entry["name"]
        dest_dir = os.path.join(volume_dir, name)
        os.makedirs(dest_dir, exist_ok=True)
        if name not in state:
            state[name] = (
                {"last_modified": entry.get("last_modified", ""),
                 "size": entry.get("size", 0), "sha256": entry.get("sha256", "")}
                if entry["kind"] == "silero" else {}
            )
            changed = True
        for fe in entry_files(entry):
            src = os.path.join(baked_dir, name, fe["relpath"])
            dst = os.path.join(dest_dir, fe["relpath"])
            expected = _expected_sha(entry, fe, state)
            if os.path.exists(dst) and sha256_file(dst) == expected:
                continue
            if not os.path.exists(src):
                if not os.path.exists(dst):
                    raise FileNotFoundError(
                        f"нет ни в томе, ни в образе: {name}/{fe['relpath']}")
                log.error("модель %s: файл в томе повреждён, а запечённой "
                          "копии нет — оставляю как есть", dst)
                continue
            if _restore_from_baked(entry, fe, src, dst):
                log.info("модель %s: %s восстановлена из запечённой копии",
                         name, fe["relpath"])
                # Состояние откатываем на запечённое поколение: иначе
                # проверка обновлений решила бы, что новая версия уже
                # скачана, хотя в томе теперь старая.
                if entry["kind"] == "silero":
                    state[name] = {
                        "last_modified": entry.get("last_modified", ""),
                        "size": entry.get("size", 0),
                        "sha256": entry.get("sha256", ""),
                    }
                else:
                    state[name][fe["relpath"]] = fe["sha256"]
                changed = True
    if changed:
        _save_state(volume_dir, state)
    return state


def _download_to(url: str, tmp: str, timeout: int = 120) -> None:
    """Скачать ровно в tmp (без замены цели): вызывающий проверяет и коммитит сам.

    Таймаут по умолчанию 120 с — бюджет на один файл при обновлении в
    рантайме; запекание при сборке передаёт свой (см. bake).
    """
    req = urllib.request.Request(url, headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=timeout) as r, open(tmp, "wb") as f:
        shutil.copyfileobj(r, f, length=1 << 20)


def _download(url: str, dst: str, timeout: int = 120) -> None:
    """Скачать во временный файл рядом и атомарно заменить dst."""
    tmp = dst + ".download"
    _download_to(url, tmp, timeout=timeout)
    os.replace(tmp, dst)


def _resolve_url(entry: dict, path: str) -> str:
    """URL файла репозитория HuggingFace для ОБНОВЛЕНИЯ (ветка main).

    resolve_base в записи — готовая база (тесты); иначе стандартный
    resolve/main: обновление по определению смотрит на свежую версию.
    """
    if entry.get("resolve_base"):
        return f"{entry['resolve_base']}/{path}"
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    return f"{hf_base}/{entry['repo']}/resolve/main/{path}"


def _bake_url(entry: dict, fe: dict) -> str:
    """URL файла для СБОРКИ образа: закреплённый коммит, не main.

    Иначе издатель заменил файл по тому же пути — а сборка молча
    запекает другие байты и падает по хэшу манифеста (или, хуже,
    проходит, если хэш тоже подменили). Коммит в манифесте делает
    сборку воспроизводимой, обновление — отдельной осознанной правкой.
    """
    if entry["kind"] == "silero":
        return fe["url"]
    if entry.get("resolve_base"):
        return f"{entry['resolve_base']}/{fe['path']}"
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    ref = entry.get("commit") or "main"
    return f"{hf_base}/{entry['repo']}/resolve/{ref}/{fe['path']}"


def _update_silero(entry: dict, volume_dir: str, state: dict) -> bool:
    name = entry["name"]
    recorded = state.get(name, {})
    url = entry["url"]
    # Автообновление принимает байты только с официального хоста
    # издателя: манифест правится в репозитории, а не этой проверкой,
    # но случайная подмена URL в томе/окружении не должна превращаться
    # в загрузку произвольного кода через torch.load.
    if urllib.parse.urlparse(url).hostname != "models.silero.ai":
        log.warning("модель %s: источник обновления не models.silero.ai, пропускаю", name)
        return False
    req = urllib.request.Request(url, method="HEAD",
                                 headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as r:
        last_modified = r.headers.get("Last-Modified", "")
        length = r.headers.get("Content-Length", "")
    if last_modified and last_modified == recorded.get("last_modified"):
        return False

    dst = os.path.join(volume_dir, name, entry["file"])
    tmp = dst + ".download"
    log.info("модель %s: вышла новая версия (%s), скачиваю", name, last_modified or "?")
    try:
        _download_to(url, tmp)
        size = os.path.getsize(tmp)
        # Размер сверяем с HEAD: недокачанный файл не должен заменить годный.
        if size == 0 or (length and size != int(length)):
            raise ValueError(f"размер скачанного файла {size} не совпал с {length}")
        new_sha = sha256_file(tmp)
        os.replace(tmp, dst)
    finally:
        if os.path.exists(tmp):
            os.remove(tmp)
    state[name] = {"last_modified": last_modified, "size": size, "sha256": new_sha}
    log.info("модель %s: обновлена, sha256=%s", name, new_sha[:12])
    return True


def _update_hf(entry: dict, volume_dir: str, state: dict) -> bool:
    name = entry["name"]
    recorded = state.setdefault(name, {})
    hf_base = os.environ.get("SILERO_HF_BASE", "https://huggingface.co")
    repo = entry["repo"]
    top_dir = entry["files"][0]["path"].split("/")[0]
    api_url = f"{hf_base}/api/models/{repo}/tree/main/{top_dir}?recursive=true"
    req = urllib.request.Request(api_url, headers={"User-Agent": "nvr-silero-tts"})
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as r:
        tree = json.load(r)

    by_path = {item["path"]: item for item in tree}
    staged = []  # (tmp, dst, sha256, relpath) — коммитятся все разом в конце
    committed = set()
    try:
        for fe in entry_files(entry):
            remote = by_path.get(fe["path"])
            if remote is None:
                continue
            dst = os.path.join(volume_dir, name, fe["relpath"])
            remote_sha = (remote.get("lfs") or {}).get("oid")
            tmp = dst + ".download"
            if remote_sha:
                # Основной файл (onnx): сверяем с LFS-хэшем ДО замены.
                if sha256_file(dst) == remote_sha:
                    continue
                log.info("модель %s: вышла новая версия (%s), скачиваю",
                         name, fe["relpath"])
                _download_to(_resolve_url(entry, fe["path"]), tmp)
                if sha256_file(tmp) != remote_sha:
                    raise ValueError(
                        f"{fe['path']}: хэш скачанного не совпал с LFS")
                staged.append((tmp, dst, remote_sha, fe["relpath"]))
            else:
                # Конфиг (json): LFS-хэша нет, сравниваем содержимое.
                # Правка только конфига обязана доезжать без смены весов.
                _download_to(_resolve_url(entry, fe["path"]), tmp)
                new_sha = sha256_file(tmp)
                if new_sha == sha256_file(dst):
                    os.remove(tmp)
                    continue
                staged.append((tmp, dst, new_sha, fe["relpath"]))
        # Все файлы пары скачаны и проверены — только теперь заменяем.
        # Загрузчик откроет их уже после обновления (старт сервиса),
        # поэтому окна «новая модель + старый конфиг» не существует.
        for tmp, dst, sha, relpath in staged:
            os.replace(tmp, dst)
            committed.add(tmp)
            recorded[relpath] = sha
    finally:
        for tmp, _dst, _sha, _rel in staged:
            if tmp not in committed and os.path.exists(tmp):
                os.remove(tmp)
    return bool(staged)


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
    for entry in manifest["models"]:
        dest_dir = os.path.join(out_dir, entry["name"])
        os.makedirs(dest_dir, exist_ok=True)
        for fe in entry_files(entry):
            url = _bake_url(entry, fe)
            dst = os.path.join(dest_dir, fe["relpath"])
            print(f"скачиваю {url} → {dst}")
            # 600 с на файл: суммарно запекается ~360 МБ, на медленном
            # канале один файл может идти минутами — это бюджет сборки,
            # не рантайма.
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
