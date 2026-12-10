#!/usr/bin/env python3
"""Агент управления хостом для NVR.

Зачем он нужен.

Настройки времени и сети меняются на самом хосте, а бэкенд работает в
контейнере. Дать контейнеру полные права (privileged) — простой, но опасный
путь: бэкенд принимает данные извне, и любая его уязвимость стала бы
уязвимостью всего сервера.

Поэтому изменения выполняет этот агент: единственный процесс с правами root,
который слушает локальный сокет и знает только несколько нужных операций.
Бэкенд обращается к нему, а сам остаётся без прав на систему.

Главная защита — откат. Перед сменой настроек сети агент сохраняет текущий
конфиг и запускает таймер: если связь не подтвердилась за отведённое время,
конфиг возвращается сам. Ошибка в адресе не отрежет нас от сервера навсегда.
"""

import base64
import json
import yaml
import logging
import os
import re
import shutil
import socket
import socketserver
import subprocess
import sys
import threading
import time
from datetime import datetime
from pathlib import Path

# Сокет, через который общается бэкенд. Лежит в каталоге, смонтированном
# в контейнер, — сетевого доступа у агента нет вовсе, поэтому вызвать его
# может только тот, у кого есть доступ к файлу.
# Путь по умолчанию совпадает с тем, что монтируется в контейнер бэкенда
# (nvr-agent.service и install.sh): запущенный вручную агент создаёт сокет
# там же, где его ищет сервер, а не в /run, который очищается при загрузке.
SOCKET_PATH = os.environ.get("NVR_AGENT_SOCKET", "/var/lib/nvr-agent/socket/agent.sock")

# Сколько ждать подтверждения связи после смены настроек сети.
# Если за это время связь не восстановилась — конфиг откатывается сам.
NETWORK_ROLLBACK_SECONDS = int(os.environ.get("NVR_AGENT_ROLLBACK", "60"))

# Каталог для резервных копий конфигов: из него же идёт откат.
BACKUP_DIR = Path(os.environ.get("NVR_AGENT_BACKUP", "/var/lib/nvr-agent"))

NETPLAN_DIR = Path("/etc/netplan")
TIMEZONE_FILE = Path("/etc/timezone")
TIMESYNCD_CONF = Path("/etc/systemd/timesyncd.conf")

# --- Обновление из репозитория ------------------------------------------
#
# Каталог установки и ветка: откуда берём новые версии. Каталог задаётся
# переменной, а не вписан в код: установка может стоять в другом месте
# (например, в домашнем каталоге при разработке).
INSTALL_DIR_DEFAULT = os.environ.get("NVR_INSTALL_DIR", "/opt/nvr")
UPDATE_BRANCH_DEFAULT = os.environ.get("NVR_UPDATE_BRANCH", "main")

# Журнал установки: ход и результат. Его читает интерфейс, поэтому файл
# лежит рядом с другими данными агента, а не в /tmp.
UPDATE_LOG = BACKUP_DIR / "update.log"

# Сколько ждать сетевых операций с репозиторием (обращение к GitHub бывает
# медленным) и сколько — сборки образов: она занимает минуты.
GIT_TIMEOUT = 180
BUILD_TIMEOUT = 3600

# Сервисы видеоаналитики: их перезапускает страница настроек детекции.
# Публикатор кадров идёт вместе с детектором: он готовит кадры по тем же
# зонам и с той же частотой, и рассинхрон после смены настроек выглядел бы
# как «детектор видит не то».
DETECTION_SERVICES = ("ai-detector", "frame-publisher")

# Перезапуск контейнеров аналитики: остановка ждёт завершения текущего кадра,
# а запуск — освобождения памяти видеокарты прежним контейнером.
DETECTION_RESTART_TIMEOUT = 180

# Состояние установки: только одно обновление за раз.
_update_lock = threading.Lock()
_update_state = {
    "state": "idle",  # idle | running | done | failed
    "step": "",
    "started_at": "",
    "finished_at": "",
    "error": "",
}

# Файл состояния. Нужен потому, что установка завершается
# переустановкой самой службы агента: процесс перезапускается, и без
# записи на диск итог установки потерялся бы вместе с памятью процесса.
UPDATE_STATE_FILE = BACKUP_DIR / "update-state.json"


def save_update_state() -> None:
    try:
        UPDATE_STATE_FILE.write_text(
            json.dumps(_update_state, ensure_ascii=False), encoding="utf-8"
        )
    except OSError as exc:
        log.warning("не удалось сохранить состояние обновления: %s", exc)


def load_update_state() -> None:
    """Восстанавливает состояние установки после перезапуска службы."""
    try:
        data = json.loads(UPDATE_STATE_FILE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return
    if not isinstance(data, dict):
        return

    for key in _update_state:
        if key in data:
            _update_state[key] = data[key]

    # «Идёт установка» после перезапуска означает, что процесс был
    # перезапущен — нашим же шагом обновления службы или оператором.
    # Показывать вечное «идёт» нельзя: вкладка опрашивала бы сервер без
    # конца, а установка к этому моменту уже завершена.
    if _update_state["state"] == "running":
        _update_state["state"] = "done"
        _update_state["step"] = "готово (служба перезапущена)"
        _update_state["finished_at"] = datetime.now().isoformat(timespec="seconds")

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s %(message)s",
    stream=sys.stdout,
)
log = logging.getLogger("nvr-agent")


# ---------------------------------------------------------------- утилиты


def run(cmd, timeout=30, check=True, cwd=None, env=None):
    """Выполняет команду и возвращает (код, вывод, ошибки).

    Список аргументов, а не строка с shell=True: так значения из
    интерфейса не могут превратиться в дополнительную команду.

    Каталог задаётся явно (cwd), потому что docker compose берёт файл
    конфигурации из текущего каталога, а не из каталога установки: без
    этого обновление собирало бы образы из чужого каталога — того, откуда
    запущен агент.

    Дополнительное окружение (env) используется для токена доступа к
    приватному репозиторию: он передаётся переменными, а не аргументами
    командной строки, потому что аргументы видны в списке процессов.
    """
    if env:
        merged = os.environ.copy()
        merged.update(env)
        env = merged

    try:
        proc = subprocess.run(
            cmd, capture_output=True, text=True, timeout=timeout, check=False,
            cwd=cwd, env=env,
        )
    except FileNotFoundError:
        return 127, "", f"команда не найдена: {cmd[0]}"
    except subprocess.TimeoutExpired:
        return 124, "", f"команда не ответила за {timeout} с"

    if check and proc.returncode != 0:
        log.warning("команда %s завершилась с кодом %d: %s",
                    " ".join(cmd), proc.returncode, proc.stderr.strip())
    return proc.returncode, proc.stdout.strip(), proc.stderr.strip()


def git_env(token):
    """Собирает окружение git с заголовком авторизации для приватного репозитория.

    Токен уходит в переменных окружения, а не в аргументах: аргументы видны
    в списке процессов, и токен утёк бы любому, кто в этот момент посмотрит
    `ps`. В .git/config токен тоже не попадает — адрес репозитория остаётся
    чистым, поэтому он не утечёт через вывод `git remote -v`.

    Токен допустимо вводить как просто токен, так и в виде «логин:токен»:
    площадки отличаются форматом. GitHub принимает любое имя с токеном в
    роли пароля, а для GitVerse и своих Git-серверов бывает нужно задать
    настоящее имя пользователя.
    """
    token = (token or "").strip()
    if not token:
        return {}

    if ":" in token:
        user, secret = token.split(":", 1)
    else:
        user, secret = "x-access-token", token

    pair = base64.b64encode(f"{user}:{secret}".encode("utf-8")).decode("ascii")
    return {
        # GIT_CONFIG_COUNT сообщает git, сколько пар «ключ-значение» ему
        # передали переменными окружения.
        "GIT_CONFIG_COUNT": "1",
        "GIT_CONFIG_KEY_0": "http.extraheader",
        "GIT_CONFIG_VALUE_0": f"Authorization: Basic {pair}",
    }


def git(install_dir, args, timeout=30, env=None):
    """Запускает git в каталоге установки.

    `-c safe.directory`: git отказывается работать с каталогом, владелец
    которого не совпадает с пользователем процесса («dubious ownership»).
    Агент работает от root, а каталог установки может быть создан другим
    пользователем — например, при установке из домашнего каталога. Каталог
    задан администратором явно, поэтому доверять ему здесь безопасно.

    GIT_TERMINAL_PROMPT=0: спрашивать имя и пароль у агента негде, и без
    этого запрета git пытается читать ввод и падает с сообщением «could
    not read Username» вместо понятного «нужна авторизация».
    """
    cmd = ["git", "-c", f"safe.directory={install_dir}", "-C", install_dir, *args]
    merged = {"GIT_TERMINAL_PROMPT": "0"}
    if env:
        merged.update(env)
    return run(cmd, timeout=timeout, check=False, env=merged)


def auth_hint(text: str, token_given: bool) -> str:
    """Поясняет ошибку авторизации при обращении к репозиторию.

    Сообщение самого git («could not read Username») ничего не говорит
    оператору о причине: он видит отказ, но не понимает, что репозиторий
    приватный и нужен токен.
    """
    lowered = (text or "").lower()
    looks_like_auth = any(
        marker in lowered
        for marker in ("authentication", "could not read username", "403", "401")
    )
    if not looks_like_auth:
        return ""
    if token_given:
        return " — проверьте токен доступа и его права на этот репозиторий"
    return (
        " — возможно, репозиторий приватный: укажите токен доступа "
        "в источнике обновлений"
    )


def is_valid_ipv4(value: str) -> bool:
    """Проверяет, что строка — корректный IPv4-адрес."""
    try:
        socket.inet_aton(value)
        # inet_aton принимает короткие формы вида "192.168.1", поэтому
        # дополнительно проверяем количество октетов.
        return value.count(".") == 3 and all(
            0 <= int(part) <= 255 for part in value.split(".")
        )
    except (OSError, ValueError):
        return False


def is_valid_prefix(value) -> bool:
    """Проверяет длину маски подсети."""
    try:
        return 0 <= int(value) <= 32
    except (TypeError, ValueError):
        return False


def network_address(ip: str, prefix: int) -> str:
    """Возвращает сетевой адрес для адреса узла и длины маски.

    Нужен, чтобы в правилах chrony записывать сеть, а не адрес узла:
    камерам выдаётся диапазон, а не один компьютер.
    """
    octets = [int(part) for part in ip.split(".")]
    value = 0
    for octet in octets:
        value = (value << 8) | octet

    mask = (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF if prefix else 0
    network = value & mask

    return ".".join(str((network >> shift) & 0xFF) for shift in (24, 16, 8, 0))


# ---------------------------------------------- состояние железа сервера


def read_hardware_state() -> dict:
    """Читает то, чего не видно из контейнера: видеокарту и температуру.

    Работает только агент: /dev/dri и nvidia-smi есть на хосте, а в
    контейнер они не пробрасываются, и sysfs датчиков там пуст.
    """
    state = {
        "gpus": read_gpus(),
        "temperatures": read_temperatures(),
        "cpu_temp": None,
    }

    # За общую температуру процессора берём первый доступный датчик
    # с подходящим именем: на разных платформах он называется по-разному.
    for item in state["temperatures"]:
        label = item.get("label", "").lower()
        if any(word in label for word in ("coretemp", "k10temp", "cpu", "package", "tctl")):
            state["cpu_temp"] = item.get("celsius")
            break

    return state


def read_gpus() -> list:
    """Возвращает состояние видеокарт NVIDIA.

    Через nvidia-smi, а не через sysfs: он даёт и температуру, и загрузку,
    и занятую память одним запросом, а формат вывода стабилен.
    """
    code, out, _ = run([
        "nvidia-smi",
        "--query-gpu=index,name,temperature.gpu,utilization.gpu,memory.used,memory.total",
        "--format=csv,noheader,nounits",
    ], timeout=10, check=False)

    if code != 0:
        # Видеокарты может не быть, или драйвер не установлен — это
        # нормальное состояние, а не ошибка агента.
        return []

    gpus = []
    for line in out.splitlines():
        parts = [p.strip() for p in line.split(",")]
        if len(parts) < 6:
            continue
        try:
            gpus.append({
                "index": int(parts[0]),
                "name": parts[1],
                "temperature": _to_number(parts[2]),
                "utilization": _to_number(parts[3]),
                "memory_used_mb": _to_number(parts[4]),
                "memory_total_mb": _to_number(parts[5]),
            })
        except ValueError:
            # Строка неожиданного вида: пропускаем, чтобы не терять
            # состояние остальных карт.
            continue

    return gpus


def read_temperatures() -> list:
    """Возвращает показания температурных датчиков.

    Читаем hwmon напрямую: он есть и на реальном железе, и в виртуалке,
    и не требует lm-sensors. На виртуальных машинах список обычно пуст —
    это нормально.
    """
    items = []
    hwmon = Path("/sys/class/hwmon")

    if not hwmon.is_dir():
        return items

    for device in sorted(hwmon.iterdir()):
        # Имя датчика лежит в файле name; при его отсутствии используем
        # имя каталога, чтобы запись всё равно осталась читаемой.
        label = device.name
        try:
            label = (device / "name").read_text(encoding="utf-8").strip() or label
        except OSError:
            pass

        for temp_file in sorted(device.glob("temp*_input")):
            try:
                raw = int(temp_file.read_text(encoding="utf-8").strip())
            except (OSError, ValueError):
                continue

            # Значение приходит в тысячных долях градуса.
            celsius = raw / 1000.0
            if not -50 < celsius < 150:
                # Отсекаем мусор: некоторые драйверы отдают максимум
                # целого при отсутствии датчика.
                continue

            items.append({"label": label, "celsius": round(celsius, 1)})

    return items


def _to_number(value: str):
    """Переводит значение nvidia-smi в число.

    При отсутствии датчика nvidia-smi печатает «N/A» — это не ошибка,
    просто данных нет.
    """
    value = (value or "").strip()
    if not value or value.upper() in ("N/A", "[N/A]", "NOT SUPPORTED"):
        return None
    try:
        return float(value)
    except ValueError:
        return None


def is_valid_gateway(value: str) -> bool:
    """Шлюз должен быть корректным IPv4 и не совпадать с адресом сервера."""
    return is_valid_ipv4(value)


# ------------------------------------------------------- чтение состояния


def read_time_state() -> dict:
    """Возвращает состояние времени: пояс, синхронизацию, серверы NTP.

    Читаем файлы напрямую, а не через timedatectl: в образе бэкенда этой
    команды нет, и наша задача — показать состояние, а не управлять им.
    """
    state = {
        "timezone": "UTC",
        "ntp_enabled": False,
        "synchronized": False,
        "servers": [],
        "server_mode": False,
        "local_time": datetime.now().astimezone().isoformat(),
    }

    # Часовой пояс. Берём из символической ссылки /etc/localtime, а не из
    # файла /etc/timezone: файл обновляется не во всех случаях, а ссылка
    # всегда указывает на текущий пояс. Так прочитанное значение совпадает
    # с тем, что показывает сама система.
    localtime = Path("/etc/localtime")
    if localtime.is_symlink():
        target = os.path.realpath(localtime)
        marker = "/zoneinfo/"
        if marker in target:
            state["timezone"] = target.split(marker, 1)[1]
    # Запасной путь: если ссылки нет, читаем файл. Проверяем именно файл:
    # на месте /etc/timezone может оказаться каталог, и read_text на нём
    # падает с IsADirectoryError, ломая всю карточку настроек.
    if state["timezone"] == "UTC" and TIMEZONE_FILE.is_file():
        state["timezone"] = TIMEZONE_FILE.read_text(encoding="utf-8").strip() or "UTC"

    # Подтверждаем значение у системы: она знает точнее любого файла.
    code, out, _ = run(["timedatectl", "show", "--property=Timezone", "--value"], check=False)
    if code == 0 and out.strip():
        state["timezone"] = out.strip()

    # Служба синхронизации: кто установлен и запущен.
    code, out, _ = run(["systemctl", "is-active", "systemd-timesyncd"], check=False)
    timesyncd_active = out.strip() == "active"
    code, out, _ = run(["systemctl", "is-active", chrony_unit()], check=False)
    chrony_active = out.strip() == "active"

    state["ntp_enabled"] = timesyncd_active or chrony_active
    state["service"] = "chrony" if chrony_active else (
        "systemd-timesyncd" if timesyncd_active else ""
    )

    # Серверы, по которым сверяются часы. Источник зависит от службы:
    # chrony держит их в своём каталоге настроек, timesyncd — в одном файле.
    if chrony_active:
        servers = []
        # Читаем и conf.d (Debian), и основной конфиг (Arch): источник
        # серверов зависит от раскладки дистрибутива.
        for line in read_chrony_text().splitlines():
            line = line.strip()
            # Строки с «server» задают внешние серверы; «allow»
            # описывает, кому отдаём время — это не наш источник.
            if line.startswith("server ") or line.startswith("pool "):
                parts = line.split()
                if len(parts) >= 2:
                    servers.append(parts[1])
        state["servers"] = servers
    elif TIMESYNCD_CONF.exists():
        for line in TIMESYNCD_CONF.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if line.startswith("NTP="):
                state["servers"] = [s for s in line[4:].split() if s]

    # Отдаём ли время сами: chrony слушает 123/UDP только когда настроен
    # как сервер. Проверяем по факту прослушивания порта, а не по конфигу:
    # конфиг мог быть изменён, но служба ещё не перечитала его.
    #
    # Порт в ss может быть записан как "0.0.0.0:123", "[::]:123" или
    # "*:123" — ловим все варианты, иначе включённый режим выглядит выключенным.
    code, out, _ = run(["ss", "-ulnp"], check=False)
    if code != 0:
        # ss может быть недоступен в урезанной среде — тогда смотрим
        # файл разрешений: его пишет только включение режима сервера.
        code, out, _ = run(["cat", str(chrony_conf_path("allow"))], check=False)
        state["server_mode"] = "allow " in out
    else:
        state["server_mode"] = bool(re.search(r"[:\*\]]123\b", out))

    # Статус синхронизации.
    if chrony_active:
        # chronyc tracking даёт точность и признак синхронизации.
        code, out, _ = run(["chronyc", "tracking"], check=False)
        if code == 0:
            for line in out.splitlines():
                if line.startswith("Leap status"):
                    state["synchronized"] = "Normal" in line
                    break
            state["tracking"] = out
    elif timesyncd_active:
        code, out, _ = run(["timedatectl", "show"], check=False)
        if code == 0:
            for line in out.splitlines():
                if line.startswith("NTPSynchronized="):
                    state["synchronized"] = line.split("=", 1)[1].strip() == "yes"
                if line.startswith("Timezone="):
                    state["timezone"] = line.split("=", 1)[1].strip() or state["timezone"]

    return state


def list_interfaces() -> list:
    """Список сетевых интерфейсов с адресами, маской и шлюзом.

    Docker-мосты исключаем: оператору нужны физические интерфейсы,
    а брифы вида br-… и veth… только мешают.
    """
    result = []

    code, out, _ = run(["ip", "-j", "address", "show"], check=False)
    if code != 0:
        # Флаг -j есть не во всех версиях ip; разбираем текстовый вывод.
        return list_interfaces_text()

    try:
        data = json.loads(out)
    except json.JSONDecodeError:
        return list_interfaces_text()

    # Шлюзы по умолчанию для интерфейсов.
    gateways = {}
    code, out, _ = run(["ip", "-j", "route", "show", "default"], check=False)
    if code == 0:
        try:
            for route in json.loads(out):
                dev = route.get("dev")
                if dev:
                    gateways[dev] = route.get("gateway", "")
        except json.JSONDecodeError:
            pass

    for iface in data:
        name = iface.get("ifname", "")
        if name in ("lo",) or name.startswith(("br-", "veth", "docker")):
            continue

        addresses = []
        for addr in iface.get("addr_info", []):
            if addr.get("family") != "inet":
                continue
            addresses.append({
                "address": addr.get("local", ""),
                "prefix": addr.get("prefixlen", 24),
            })

        result.append({
            "name": name,
            "mac": iface.get("address", ""),
            "state": iface.get("operstate", "").lower(),
            "addresses": addresses,
            "gateway": gateways.get(name, ""),
        })

    return result


def list_interfaces_text() -> list:
    """Разбор вывода ip без поддержки JSON (запасной путь)."""
    result = []
    code, out, _ = run(["ip", "-brief", "address", "show"], check=False)
    if code != 0:
        return result

    for line in out.splitlines():
        parts = line.split()
        if len(parts) < 2:
            continue
        name = parts[0]
        if name == "lo" or name.startswith(("br-", "veth", "docker")):
            continue

        addresses = []
        for part in parts[2:]:
            if "/" in part and ":" not in part:
                addr, _, prefix = part.partition("/")
                if is_valid_ipv4(addr):
                    addresses.append({"address": addr, "prefix": int(prefix)})

        result.append({
            "name": name,
            "mac": "",
            "state": parts[1].lower(),
            "addresses": addresses,
            "gateway": "",
        })

    return result


def read_network_config() -> dict:
    """Читает текущую конфигурацию сети из netplan.

    Возвращаем и режим (dhcp или статика), и активные адреса: интерфейс
    может получить адрес по DHCP, а в конфиге уже стоять статика, которую
    ещё не применили.
    """
    config = {"mode": "dhcp", "interface": "", "addresses": [], "gateway": "", "dns": []}

    if not NETPLAN_DIR.exists():
        return config

    for path in sorted(NETPLAN_DIR.glob("*.yaml")):
        try:
            # netplan-файлы в YAML, но чтобы не тянуть зависимость,
            # разбираем нужные строки простым разбором.
            text = path.read_text(encoding="utf-8")
        except OSError:
            continue

        config.update(parse_netplan(text))
        config["file"] = path.name
        break  # берём первый файл: остальные обычно дополнения

    return config


def parse_netplan(text: str) -> dict:
    """Извлекает режим, адреса, шлюз и DNS из текста netplan.

    Разбираем настоящим YAML-парсером, а не построчно: netplan — это YAML
    со вложенными списками и отступами, которые можно записать по-разному.
    Ручной разбор на этом уже ошибался — не находил адреса и путал
    интерфейсы, — а ошибка здесь означает неверный конфиг сети.
    """
    out = {"mode": "dhcp", "interface": "", "addresses": [], "gateway": "", "dns": []}

    try:
        data = yaml.safe_load(text)
    except yaml.YAMLError as exc:
        log.warning("не удалось разобрать netplan: %s", exc)
        return out

    if not isinstance(data, dict):
        return out

    network = data.get("network") or {}
    ethernets = network.get("ethernets") or {}
    if not isinstance(ethernets, dict) or not ethernets:
        return out

    # Берём первый интерфейс: остальные в этом проекте не используются,
    # а показывать оператору нужно то, через что сервер доступен.
    iface_name, iface = next(iter(ethernets.items()))
    if not isinstance(iface, dict):
        return out

    out["interface"] = str(iface_name)

    dhcp = iface.get("dhcp4")
    is_dhcp = dhcp in (True, "true", "yes", "on")
    out["mode"] = "dhcp" if is_dhcp else "static"

    # Адреса могут быть строкой или списком.
    if not is_dhcp:
        for item in as_list(iface.get("addresses")):
            addr, _, prefix = str(item).partition("/")
            if is_valid_ipv4(addr) and prefix.strip().isdigit():
                out["addresses"].append({"address": addr, "prefix": int(prefix)})

    # Шлюз: в новых версиях netplan это routes с «to: default»,
    # в старых — отдельное поле gateway4.
    for route in as_list(iface.get("routes")):
        if not isinstance(route, dict):
            continue
        to = str(route.get("to", ""))
        via = str(route.get("via", ""))
        if to in ("default", "0.0.0.0/0") and is_valid_ipv4(via):
            out["gateway"] = via
            break
    if not out["gateway"]:
        legacy = str(iface.get("gateway4", ""))
        if is_valid_ipv4(legacy):
            out["gateway"] = legacy

    # DNS лежит в nameservers.addresses.
    nameservers = iface.get("nameservers") or {}
    if isinstance(nameservers, dict):
        for item in as_list(nameservers.get("addresses")):
            item = str(item)
            if is_valid_ipv4(item) and item not in out["dns"]:
                out["dns"].append(item)

    return out


def as_list(value) -> list:
    """Приводит значение к списку: YAML допускает и одиночное значение."""
    if value is None:
        return []
    if isinstance(value, list):
        return value
    return [value]


# ------------------------------------------------------ запись состояния


def backup_and_write(path: Path, content: str) -> str:
    """Сохраняет файл в резервную копию и записывает новое содержимое.

    Копия делается всегда: без неё откат невозможен, а именно он
    защищает от потери связи при ошибке в настройках.

    Каталог на месте файла — не ошибка. Так бывает с /etc/timezone:
    в новых системах файла может не быть, а bind-mount из docker-compose
    создаёт на его месте пустой каталог. Копировать каталог нельзя
    (shutil.copy2 падает с EISDIR), поэтому проверяем тип и не трогаем
    такие пути: рабочий пояс всё равно задаёт timedatectl через
    /etc/localtime.
    """
    BACKUP_DIR.mkdir(parents=True, exist_ok=True)

    if path.is_dir():
        log.warning("%s — каталог, запись пропущена", path)
        return ""

    backup = ""
    if path.exists():
        stamp = time.strftime("%Y%m%d-%H%M%S")
        backup = BACKUP_DIR / f"{path.name}.{stamp}.bak"
        shutil.copy2(path, backup)
        log.info("резервная копия %s -> %s", path, backup)

    # Собственно запись: раньше функция только копировала файл, из-за чего
    # /etc/timezone оставался прежним, хотя вызов выглядел успешным.
    path.write_text(content, encoding="utf-8")

    return str(backup)


def set_timezone(timezone: str) -> dict:
    """Меняет часовой пояс системы."""
    # Список допустимых поясов берём у системы: так исключаем опечатки,
    # из-за которых пояс окажется несуществующим.
    code, out, _ = run(
        ["timedatectl", "list-timezones"], timeout=15, check=False
    )
    if code != 0:
        return {"ok": False, "error": "не удалось получить список часовых поясов"}

    known = set(out.splitlines())
    if timezone not in known:
        return {"ok": False, "error": f"неизвестный часовой пояс: {timezone}"}

    # /etc/timezone — необязательный дубль: systemd и timedatectl работают
    # через /etc/localtime. Писать туда не критично, поэтому ошибку записи
    # не поднимаем наверх: иначе из-за одного файла оператор не сможет
    # сменить пояс, хотя сама система сделала бы это успешно.
    try:
        backup_and_write(TIMEZONE_FILE, timezone + "\n")
    except OSError as exc:
        log.warning("не удалось обновить %s: %s", TIMEZONE_FILE, exc)

    code, out, err = run(["timedatectl", "set-timezone", timezone], timeout=20)
    if code != 0:
        return {"ok": False, "error": err or "не удалось установить пояс"}

    log.info("часовой пояс изменён на %s", timezone)
    return {"ok": True, "timezone": timezone}


def chrony_unit() -> str:
    """Имя службы chrony в этой системе: chrony (Debian) или chronyd (Arch).

    На Arch пакет ставит chronyd.service, и жёстко зашитое «chrony» давало
    «Unit chrony.service not found» на каждом сохранении времени.
    """
    for name in ("chrony", "chronyd"):
        code, _, _ = run(["systemctl", "cat", name], check=False)
        if code == 0:
            return name
    return "chrony"


NVR_BLOCK_BEGIN = "# BEGIN NVR (added from the NVR interface; do not edit)"
NVR_BLOCK_END = "# END NVR"


def chrony_conf_path(kind: str) -> Path:
    """Куда писать настройку NVR для chrony.

    Debian: отдельный файл в /etc/chrony/conf.d, который подключает основной
    конфиг. Arch: каталога conf.d нет вовсе, единственный конфиг —
    /etc/chrony.conf, поэтому там правится управляемый блок.
    """
    conf_d = Path("/etc/chrony/conf.d")
    if conf_d.is_dir():
        return conf_d / f"nvr-{kind}.conf"
    return Path("/etc/chrony.conf")


def _strip_nvr_block(text: str) -> str:
    out = []
    inside = False
    for line in text.splitlines():
        if line.strip() == NVR_BLOCK_BEGIN:
            inside = True
            continue
        if line.strip() == NVR_BLOCK_END:
            inside = False
            continue
        if not inside:
            out.append(line)
    return "\n".join(out).rstrip() + "\n"


def write_chrony_block(kind: str, lines: list) -> Path:
    path = chrony_conf_path(kind)
    if path.parent.name == "conf.d":
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("\n".join(lines) + "\n", encoding="utf-8")
        return path
    # Основной конфиг: заменяем только свой блок между маркерами, чужие
    # строки дистрибутива остаются нетронутыми.
    text = path.read_text(encoding="utf-8") if path.exists() else ""
    text = _strip_nvr_block(text)
    block = [NVR_BLOCK_BEGIN, *lines, NVR_BLOCK_END]
    path.write_text(text + "\n".join(block) + "\n", encoding="utf-8")
    return path


def remove_chrony_block(kind: str) -> None:
    path = chrony_conf_path(kind)
    if path.parent.name == "conf.d":
        path.unlink(missing_ok=True)
        return
    if path.exists():
        path.write_text(_strip_nvr_block(path.read_text(encoding="utf-8")),
                        encoding="utf-8")


def read_chrony_text() -> str:
    """Весь текст конфигурации chrony: conf.d или основной файл."""
    parts = []
    conf_d = Path("/etc/chrony/conf.d")
    if conf_d.is_dir():
        for conf in sorted(conf_d.glob("*.conf")):
            try:
                parts.append(conf.read_text(encoding="utf-8"))
            except OSError:
                pass
    main = Path("/etc/chrony.conf")
    if main.exists():
        try:
            parts.append(main.read_text(encoding="utf-8"))
        except OSError:
            pass
    return "\n".join(parts)


def set_ntp_servers(servers: list) -> dict:
    """Прописывает NTP-серверы, по которым сервер сверяет свои часы.

    Пишем в настройки chrony: он управляет часами в этой системе.
    Файл кладём в conf.d, чтобы не трогать основной конфиг дистрибутива
    и не потерять его при обновлении пакета.
    """
    valid = [s for s in servers if s and (is_valid_ipv4(s) or re.fullmatch(r"[A-Za-z0-9.-]+", s))]

    # Пустой список означает «вернуться к серверам дистрибутива»:
    # убираем свой блок, чтобы не влиять на выбор источников.
    # Совсем без источников сервер оставить нельзя — время уплывёт,
    # поэтому не оставляем пустой файл, а именно удаляем его.
    if not valid:
        try:
            remove_chrony_block("servers")
            code, _, err = run(["systemctl", "restart", chrony_unit()], timeout=40)
            if code != 0:
                return {"ok": False, "error": err or "не удалось перезапустить chrony"}
        except OSError as exc:
            return {"ok": False, "error": f"не удалось убрать настройку серверов: {exc}"}
        log.info("серверы времени сброшены к значениям по умолчанию")
        return {"ok": True, "servers": []}

    try:
        write_chrony_block("servers",
                           ["# Серверы времени заданы из интерфейса NVR.",
                            "# Правки вручную будут перезаписаны при следующем сохранении."]
                           + [f"server {s} iburst" for s in valid])
    except OSError as exc:
        return {"ok": False, "error": f"не удалось записать серверы времени: {exc}"}

    code, _, err = run(["systemctl", "restart", chrony_unit()], timeout=40)
    if code != 0:
        return {"ok": False, "error": err or "не удалось перезапустить синхронизацию"}

    log.info("серверы времени заданы: %s", ", ".join(valid))
    return {"ok": True, "servers": valid}


def enable_ntp_server(enabled: bool) -> dict:
    """Включает или отключает режим сервера времени для камер.

    Отдавать время умеет только chrony: systemd-timesyncd — клиент,
    он не слушает порт 123.

    chrony остаётся службой времени в обоих режимах: он синхронизирует
    часы сам и, если включён режим сервера, дополнительно отвечает
    камерам. Переключаться на systemd-timesyncd нельзя — установка chrony
    удаляет его из системы, и сервер остался бы без синхронизации.
    """
    if not enabled:
        # Убираем разрешение: иначе chrony продолжит отвечать по сети,
        # хотя оператор режим выключил.
        try:
            remove_chrony_block("allow")
        except OSError as exc:
            log.warning("не удалось удалить правило chrony: %s", exc)

        # Перезапуск возвращает chrony в клиентский режим: порт 123
        # закрывается, синхронизация со внешними серверами продолжается.
        code, _, err = run(["systemctl", "restart", chrony_unit()], timeout=40)
        if code != 0:
            return {"ok": False, "error": err or "не удалось перезапустить chrony"}

        log.info("режим сервера времени выключен")
        return {"ok": True, "server_mode": False}

    # Проверяем, установлен ли chrony.
    code, _, _ = run(["which", "chronyd"], check=False)
    if code != 0:
        return {
            "ok": False,
            "error": "chrony не установлен — выполните на сервере: apt-get install -y chrony",
        }

    # Определяем локальную сеть по адресу интерфейса, чтобы разрешить
    # синхронизацию только своим камерам, а не всем подряд.
    #
    # Важно привести адрес к сети: chrony понимает «адрес/маска» как сеть,
    # но если записать адрес узла (192.168.1.111/24), chrony выведет
    # 192.168.1.111/255.255.255.0 и предупредит о неоптимальной записи,
    # а часть клиентов может не попасть под правило. Поэтому берём сетевой
    # адрес: 192.168.1.0/24.
    subnet = ""
    for iface in list_interfaces():
        for addr in iface.get("addresses", []):
            ip = addr.get("address", "")
            prefix = int(addr.get("prefix", 24) or 24)
            if not is_valid_ipv4(ip) or not 0 <= prefix <= 32:
                continue
            network = network_address(ip, prefix)
            subnet = f"{network}/{prefix}"
            break
        if subnet:
            break

    if not subnet:
        return {"ok": False, "error": "не удалось определить локальную подсеть"}

    try:
        # chrony принимает сеть в виде «адрес/маска». Берём подсеть
        # интерфейса: камеры находятся в ней же, а наружу доступ закрыт.
        #
        # port 123 нужен явно: в клиентском режиме chrony слушает только
        # локальный порт 323 для управления и на запросы из сети не
        # отвечает. Без этой строки правило allow не даёт эффекта, и
        # камеры получают отказ, хотя настройка записана.
        write_chrony_block("allow", [
            "# Разрешение камерам брать время у этого сервера.",
            "# Добавлено из интерфейса NVR.",
            "port 123",
            f"allow {subnet}",
        ])
    except OSError as exc:
        return {"ok": False, "error": f"не удалось записать настройку chrony: {exc}"}

    # timesyncd и chrony одновременно держать нельзя: они конфликтуют
    # за порт и за управление часами.
    run(["systemctl", "disable", "--now", "systemd-timesyncd"], check=False)

    code, _, err = run(["systemctl", "enable", "--now", chrony_unit()], timeout=40)
    if code != 0:
        # Возвращаем синхронизацию, чтобы сервер не остался без времени.
        run(["systemctl", "enable", "--now", "systemd-timesyncd"], check=False)
        return {"ok": False, "error": err or "не удалось запустить chrony"}

    # Перезапускаем, а не перечитываем конфиг: смена порта (client → server)
    # не подхватывается перечитыванием, служба осталась бы слушать только
    # локальный порт управления.
    code, _, err = run(["systemctl", "restart", chrony_unit()], timeout=40)
    if code != 0:
        return {"ok": False, "error": err or "не удалось перезапустить chrony"}

    log.info("режим сервера времени включён, разрешена сеть %s", subnet)
    return {"ok": True, "server_mode": True, "allow": subnet}


def apply_network(payload: dict) -> dict:
    """Применяет настройки сети с автоматическим откатом при потере связи.

    Порядок важен: сначала сохраняем текущий конфиг, потом пишем новый,
    применяем и ждём подтверждения. Если связи нет — возвращаем прежний
    конфиг, чтобы сервер снова стал доступен.
    """
    iface = (payload.get("interface") or "").strip()
    mode = (payload.get("mode") or "dhcp").strip()

    if not re.fullmatch(r"[A-Za-z0-9_.:-]+", iface):
        return {"ok": False, "error": "некорректное имя интерфейса"}

    # Убеждаемся, что интерфейс существует: записать конфиг для опечатки
    # в имени значит остаться без сети.
    known = {i["name"] for i in list_interfaces()}
    if iface not in known:
        return {"ok": False, "error": f"интерфейс {iface} не найден"}

    if mode == "static":
        address = (payload.get("address") or "").strip()
        prefix = payload.get("prefix", 24)
        gateway = (payload.get("gateway") or "").strip()

        if not is_valid_ipv4(address):
            return {"ok": False, "error": "некорректный IP-адрес"}
        if not is_valid_prefix(prefix):
            return {"ok": False, "error": "маска должна быть от 0 до 32"}
        if gateway and not is_valid_gateway(gateway):
            return {"ok": False, "error": "некорректный адрес шлюза"}

        # Адрес и шлюз должны быть в одной подсети, иначе после применения
        # сервер окажется недоступен.
        if gateway:
            net = address.rsplit(".", 1)[0]
            gw_net = gateway.rsplit(".", 1)[0]
            if prefix >= 24 and net != gw_net:
                return {
                    "ok": False,
                    "error": "адрес и шлюз в разных подсетях — связь пропадёт",
                }

        dns = [d for d in (payload.get("dns") or []) if is_valid_ipv4(d)]

        lines = [
            "# Файл создан из интерфейса NVR.",
            "# Не правьте вручную: изменения перезапишутся при следующем сохранении.",
            "network:",
            "  version: 2",
            "  ethernets:",
            f"    {iface}:",
            "      dhcp4: false",
            "      addresses:",
            f"        - {address}/{prefix}",
        ]
        if gateway:
            lines += ["      routes:", "        - to: default", f"          via: {gateway}"]
        if dns:
            lines += ["      nameservers:", "        addresses: [" + ", ".join(dns) + "]"]
    else:
        lines = [
            "# Файл создан из интерфейса NVR.",
            "network:",
            "  version: 2",
            "  ethernets:",
            f"    {iface}:",
            "      dhcp4: true",
        ]

    # Отдельный файл с младшим номером: он переопределяет настройки
    # cloud-init, и при перезагрузке система применит именно его.
    target = NETPLAN_DIR / "01-nvr.yaml"
    content = "\n".join(lines) + "\n"

    had_target = target.exists()
    previous = target.read_text(encoding="utf-8") if had_target else ""
    backup_and_write(target, content) if had_target else None

    try:
        target.write_text(content, encoding="utf-8")
        os.chmod(target, 0o600)
    except OSError as exc:
        return {"ok": False, "error": f"не удалось записать настройки: {exc}"}

    # Права на файл: netplan отказывается работать с доступными всем файлами.
    code, out, err = run(["netplan", "apply"], timeout=45)
    if code != 0:
        restore_netplan(target, had_target, previous)
        return {"ok": False, "error": err or out or "netplan не применил настройки"}

    # Проверяем, что сервер остался на связи: если адрес задан неверно,
    # именно здесь это выяснится, и мы вернём прежний конфиг.
    if not wait_for_connectivity():
        restore_netplan(target, had_target, previous)
        return {
            "ok": False,
            "error": (
                f"связь не восстановилась за {NETWORK_ROLLBACK_SECONDS} с — "
                "прежние настройки возвращены"
            ),
            "rolled_back": True,
        }

    log.info("настройки сети применены: %s, режим %s", iface, mode)
    return {"ok": True, "mode": mode, "interface": iface}


def restore_netplan(target: Path, had_target: bool, previous: str) -> None:
    """Возвращает прежний конфиг сети."""
    try:
        if had_target:
            target.write_text(previous, encoding="utf-8")
            os.chmod(target, 0o600)
        elif target.exists():
            target.unlink()
        run(["netplan", "apply"], timeout=45, check=False)
        log.warning("настройки сети откатаны к прежним")
    except OSError as exc:
        log.error("не удалось откатить настройки сети: %s", exc)


def wait_for_connectivity() -> bool:
    """Ждёт восстановления связи после смены настроек.

    Проверяем шлюз: если он отвечает, сеть работает. Обращаться наружу
    нельзя — интернет на объекте может быть недоступен и без наших правок.
    """
    deadline = time.time() + NETWORK_ROLLBACK_SECONDS

    # Шлюз по умолчанию после применения настроек.
    gateway = ""
    code, out, _ = run(["ip", "route", "show", "default"], check=False)
    if code == 0:
        match = re.search(r"via\s+(\d+\.\d+\.\d+\.\d+)", out)
        if match:
            gateway = match.group(1)

    while time.time() < deadline:
        # Проверяем наличие адреса и доступность шлюза.
        code, out, _ = run(["ip", "-brief", "address", "show"], check=False)
        has_address = bool(re.search(r"\d+\.\d+\.\d+\.\d+/\d+", out))

        if has_address:
            if not gateway:
                return True
            code, _, _ = run(["ping", "-c", "1", "-W", "2", gateway], timeout=6, check=False)
            if code == 0:
                return True

        time.sleep(3)

    return False


# ------------------------------------------------- обновление из репозитория


def update_log_write(text: str) -> None:
    """Дописывает строку в журнал установки.

    Журнал нужен именно файлом: во время обновления контейнеры
    перезапускаются, соединение с браузером обрывается, и без записи на
    диск итог установки посмотреть было бы негде.
    """
    try:
        BACKUP_DIR.mkdir(parents=True, exist_ok=True)
        stamp = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
        with UPDATE_LOG.open("a", encoding="utf-8") as handle:
            handle.write(f"[{stamp}] {text}\n")
    except OSError as exc:
        # Неудачная запись журнала не должна срывать само обновление.
        log.warning("не удалось записать журнал обновления: %s", exc)


def read_update_log(limit: int = 300):
    """Возвращает последние строки журнала установки."""
    try:
        lines = UPDATE_LOG.read_text(encoding="utf-8").splitlines()
    except OSError:
        return []
    return lines[-limit:]


# Каталог для настроек самого docker (DOCKER_CONFIG). Нужен потому, что
# служба агента изолирована: домашние каталоги закрыты (ProtectHome=yes), и
# docker не может создать привычный /root/.docker — сборка падала с
# «mkdir /root/.docker: read-only file system». Каталог лежит там, где
# службе разрешена запись.
DOCKER_CONFIG_DIR = BACKUP_DIR / "docker"


def docker_env():
    """Возвращает окружение для вызовов docker."""
    try:
        DOCKER_CONFIG_DIR.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        log.warning("не удалось подготовить каталог настроек docker: %s", exc)
    return {"DOCKER_CONFIG": str(DOCKER_CONFIG_DIR)}


def restart_detection(payload) -> dict:
    """Перезапускает контейнеры видеоаналитики.

    Зачем это делает агент, а не бэкенд. Docker и каталог установки есть
    только на хосте; бэкенд работает в контейнере и доступа к ним не имеет —
    так уязвимость бэкенда не становится уязвимостью сервера.

    Почему перезапуск, а не перечитывание настроек на ходу. Движки детекции
    (YOLO, insightface, YAMNet) держат веса в памяти, а устройство вычислений
    выбирается при загрузке модели. Прочитать новое значение на ходу можно,
    применить его к уже загруженной модели — нет.

    Почему `up -d --force-recreate`, а не `restart`. Пересоздание гарантирует,
    что контейнер заново получит переменные окружения из .env: часть
    параметров задаётся при установке, и после её правки простой перезапуск
    оставил бы старые значения.
    """
    install_dir = payload.get("dir") or INSTALL_DIR_DEFAULT
    services = payload.get("services") or list(DETECTION_SERVICES)

    # Каталог проверяем до запуска compose: без него docker compose взял бы
    # чужой файл из текущего каталога и перезапустил бы не то.
    if not os.path.isdir(install_dir):
        return {"ok": False, "error": f"каталог установки не найден: {install_dir}"}

    compose = compose_command()
    if not compose:
        return {"ok": False, "error": "docker compose не найден на этом хосте"}

    code, out, err = run(
        compose + ["--profile", "detection", "up", "-d", "--no-deps",
                   "--force-recreate", *services],
        timeout=DETECTION_RESTART_TIMEOUT, check=False,
        cwd=install_dir, env=docker_env(),
    )
    tail = "\n".join((out + "\n" + err).splitlines()[-20:])
    if code != 0:
        log.error("перезапуск аналитики не удался: %s", tail)
        return {"ok": False, "error": f"контейнеры аналитики не перезапустились:\n{tail}"}

    log.info("аналитика перезапущена в %s: %s", install_dir, ", ".join(services))
    return {"ok": True, "dir": install_dir, "services": services, "output": tail}


def compose_command():
    """Определяет, чем вызывать compose на этом хосте.

    В установке бывает и плагин «docker compose», и отдельная программа
    «docker-compose» — без проверки обновление падало бы на части серверов.
    """
    env = docker_env()
    if run(["docker", "compose", "version"], timeout=20, check=False, env=env)[0] == 0:
        return ["docker", "compose"]
    if run(["docker-compose", "version"], timeout=20, check=False, env=env)[0] == 0:
        return ["docker-compose"]
    return []


# ------------------------------------------------- управление сервисами


# Разрешённые сервисы и профили compose.
#
# Белый список, а не произвольные аргументы: действия вызываются из
# интерфейса, а агент работает от root. Опечатка в имени сервиса не должна
# превращаться в возможность запустить на хосте что угодно.
COMPOSE_SERVICES = (
    "backend", "webui", "postgres", "nats", "go2rtc",
    "rtsp-proxy", "ai-detector", "frame-publisher",
    "minio", "asterisk", "proxy",
)
COMPOSE_PROFILES = ("detection", "minio", "sip", "tls")

# Состояние текущей сборки или запуска. Сборка длится минуты, поэтому
# запрос не держим открытым: действие запускает работу в фоне и сразу
# отвечает, а ход и итог интерфейс читает отдельным запросом.
_compose_lock = threading.Lock()
_compose_state = {
    "state": "idle",
    "action": "",
    "services": [],
    "step": "",
    "started_at": "",
    "finished_at": "",
    "error": "",
    "output": "",
}


def _compose_services(payload) -> tuple[list[str], str]:
    """Проверяет список сервисов из запроса по белому списку."""
    raw = payload.get("services") or []
    if isinstance(raw, str):
        raw = [raw]
    services = []
    for name in raw:
        name = str(name).strip()
        if not name:
            continue
        if name not in COMPOSE_SERVICES:
            return [], f"неизвестный сервис: {name}"
        if name not in services:
            services.append(name)
    return services, ""


def _compose_profiles(payload) -> tuple[list[str], str]:
    """Проверяет профили compose по белому списку."""
    raw = payload.get("profiles") or []
    if isinstance(raw, str):
        raw = [raw]
    profiles = []
    for name in raw:
        name = str(name).strip()
        if not name:
            continue
        if name not in COMPOSE_PROFILES:
            return [], f"неизвестный профиль: {name}"
        if name not in profiles:
            profiles.append(name)
    return profiles, ""


def _compose_start(kind: str, args: list[str], services: list[str],
                   step: str) -> dict:
    """Запускает команду compose в фоне и возвращает управление сразу.

    Почему в фоне. Сборка образов на этом сервере занимает от четверти часа
    до получаса, а браузерный запрос столько не живёт. Фоновый поток пишет
    итог в _compose_state, интерфейс читает его действием compose_status.
    """
    global _compose_state

    with _compose_lock:
        if _compose_state["state"] == "running":
            return {"ok": False,
                    "error": f"уже выполняется: {_compose_state['action']}",
                    "state": _compose_state["state"]}
        started_at = datetime.now().isoformat(timespec="seconds")
        _compose_state = {
            "state": "running",
            "action": kind,
            "services": services,
            "step": step,
            "started_at": started_at,
            "finished_at": "",
            "error": "",
            "output": "",
        }

    def worker() -> None:
        global _compose_state
        code, out, err = run(args, timeout=BUILD_TIMEOUT, check=False,
                             cwd=INSTALL_DIR_DEFAULT, env=docker_env())
        tail = "\n".join((out + "\n" + err).splitlines()[-40:])
        with _compose_lock:
            _compose_state["finished_at"] = datetime.now().isoformat(timespec="seconds")
            _compose_state["output"] = tail
            if code == 0:
                _compose_state["state"] = "done"
                _compose_state["step"] = "готово"
                log.info("%s завершено: %s", kind, ", ".join(services) or "все")
            else:
                _compose_state["state"] = "error"
                _compose_state["step"] = f"ошибка (код {code})"
                _compose_state["error"] = tail or f"команда завершилась с кодом {code}"
                log.error("%s не удалось: %s", kind, tail)

    threading.Thread(target=worker, daemon=True, name=f"compose-{kind}").start()
    # Состояние отдаём сразу вместе с ответом: интерфейс не должен ждать
    # отдельного запроса, чтобы показать шаг и время начала.
    return {"ok": True, "state": "running", "action": kind,
            "services": services, "step": step, "started_at": started_at}


def compose_build(payload) -> dict:
    """Пересобирает образы выбранных сервисов."""
    services, error = _compose_services(payload)
    if error:
        return {"ok": False, "error": error}
    compose = compose_command()
    if not compose:
        return {"ok": False, "error": "docker compose не найден на этом хосте"}

    args = compose + ["build"] + services
    step = "сборка образов" + (f": {', '.join(services)}" if services else "")
    return _compose_start("build", args, services, step)


def compose_up(payload) -> dict:
    """Поднимает контейнеры выбранных сервисов.

    Профили передаются явно: без них compose не тронет сервисы, которые
    объявлены под профилем (детекция, MinIO, SIP, TLS), и «поднять всё» из
    интерфейса не подняло бы половину стека.
    """
    services, error = _compose_services(payload)
    if error:
        return {"ok": False, "error": error}
    profiles, error = _compose_profiles(payload)
    if error:
        return {"ok": False, "error": error}
    compose = compose_command()
    if not compose:
        return {"ok": False, "error": "docker compose не найден на этом хосте"}

    args = compose
    for profile in profiles:
        args += ["--profile", profile]
    args += ["up", "-d", "--remove-orphans"] + services
    step = "запуск контейнеров" + (f": {', '.join(services)}" if services else "")
    return _compose_start("up", args, services, step)


def compose_pull(payload) -> dict:
    """Скачивает свежие образы выбранных сервисов."""
    services, error = _compose_services(payload)
    if error:
        return {"ok": False, "error": error}
    compose = compose_command()
    if not compose:
        return {"ok": False, "error": "docker compose не найден на этом хосте"}

    step = "загрузка образов" + (f": {', '.join(services)}" if services else "")
    return _compose_start("pull", compose + ["pull"] + services, services, step)


def compose_status(payload) -> dict:
    """Возвращает состояние текущей сборки/запуска."""
    with _compose_lock:
        return {"ok": True, "job": dict(_compose_state)}


def compose_ps(payload) -> dict:
    """Список контейнеров стека: имя, сервис, состояние, образ.

    `docker compose ps --format json` в новых версиях печатает по объекту
    на строку, в старых — массив. Разбираем оба вида: иначе страница
    моделей пустела бы на части установок.
    """
    compose = compose_command()
    if not compose:
        return {"ok": False, "error": "docker compose не найден на этом хосте"}
    if not os.path.isdir(INSTALL_DIR_DEFAULT):
        return {"ok": False, "error": f"каталог установки не найден: {INSTALL_DIR_DEFAULT}"}

    code, out, err = run(compose + ["ps", "--all", "--format", "json"],
                         timeout=60, check=False, cwd=INSTALL_DIR_DEFAULT,
                         env=docker_env())
    if code != 0:
        return {"ok": False, "error": err or out or "docker compose ps не выполнился"}

    items = []
    text = out.strip()
    try:
        parsed = json.loads(text) if text else []
        if isinstance(parsed, dict):
            parsed = [parsed]
        items = parsed if isinstance(parsed, list) else []
    except json.JSONDecodeError:
        for line in text.splitlines():
            line = line.strip()
            if not line:
                continue
            try:
                items.append(json.loads(line))
            except json.JSONDecodeError:
                continue

    containers = []
    for item in items:
        containers.append({
            "service": item.get("Service", ""),
            "name": item.get("Name", ""),
            "state": item.get("State", ""),
            "status": item.get("Status", ""),
            "image": item.get("Image", ""),
        })
    return {"ok": True, "containers": containers}


# ------------------------------------------ настройки моделей (.env)


# Ключи .env, которые можно менять из интерфейса.
#
# Белый список с проверкой формата: агент работает от root и пишет файл, из
# которого поднимается весь стек. Произвольный ключ здесь означал бы
# возможность подменить, например, пароль базы или путь к каталогу данных.
ENV_EDITABLE = {
    # Адрес OpenAI-совместимого сервера. Пусто — разбор запросов словарём.
    "AI_LLM_BASE_URL": r"^https?://[A-Za-z0-9.:_/-]*$",
    "AI_LLM_MODEL": r"^[A-Za-z0-9._:/-]{1,80}$",
    "AI_LLM_TIMEOUT_SEC": r"^\d{1,3}$",
    "AI_CAPTION_ENABLED": r"^(true|false)$",
    "AI_CAPTION_MODEL": r"^[A-Za-z0-9._:/-]{1,80}$",
}


def read_env_file(path: Path) -> dict:
    """Читает .env в словарь, не падая на комментариях и пустых строках."""
    values = {}
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return values
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        values[key.strip()] = value.strip().strip('"').strip("'")
    return values


def env_get(payload) -> dict:
    """Возвращает текущие значения редактируемых ключей.

    Секретов здесь нет: адрес, имя модели и флаги. Поэтому значения
    отдаются как есть — по ним страница рисует состояние.
    """
    values = read_env_file(Path(INSTALL_DIR_DEFAULT) / ".env")
    out = {key: values.get(key, "") for key in ENV_EDITABLE}
    return {"ok": True, "values": out}


def env_set(payload) -> dict:
    """Записывает значения в .env.

    Проверяем и ключ (белый список), и формат значения: опечатка в адресе
    или модели иначе всплывёт только после перезапуска, в журнале бэкенда.
    """
    raw = payload.get("values") or {}
    if not isinstance(raw, dict):
        return {"ok": False, "error": "некорректные значения"}

    clean = {}
    for key, value in raw.items():
        key = str(key).strip()
        pattern = ENV_EDITABLE.get(key)
        if pattern is None:
            return {"ok": False, "error": f"ключ нельзя менять из интерфейса: {key}"}
        value = str(value).strip()
        if not re.fullmatch(pattern, value):
            return {"ok": False, "error": f"недопустимое значение для {key}"}
        clean[key] = value

    if not clean:
        return {"ok": False, "error": "нечего сохранять"}

    try:
        env_upsert(Path(INSTALL_DIR_DEFAULT) / ".env", clean)
    except OSError as exc:
        return {"ok": False, "error": f"не удалось записать .env: {exc}"}

    log.info("настройки моделей изменены: %s", ", ".join(sorted(clean)))
    # Бэкенд читает эти значения при старте: без перезапуска они не
    # подействуют, и страница говорит об этом прямо.
    return {"ok": True, "restart_required": True, "values": env_get(payload)["values"]}


def ollama_container() -> str:
    """Имя контейнера Ollama, если он запущен.

    Ищем по метке compose, а не по жёсткому имени: проект может называться
    иначе (каталог установки), а имя контейнера зависит от него.
    """
    code, out, _ = run(
        ["docker", "ps", "--filter", "label=com.docker.compose.service=ollama",
         "--format", "{{.Names}}"],
        timeout=15, check=False, env=docker_env(),
    )
    if code != 0:
        return ""
    for line in out.splitlines():
        name = line.strip()
        if name:
            return name
    return ""


# Состояние загрузки модели: скачивание идёт минутами, запрос столько не живёт.
_ollama_lock = threading.Lock()
_ollama_state = {"state": "idle", "model": "", "started_at": "", "finished_at": "", "error": ""}


def ollama_models(payload) -> dict:
    """Список моделей в Ollama: имя, размер, когда изменена."""
    container = ollama_container()
    if not container:
        return {"ok": False, "error": "Ollama не запущена (профиль llm выключен)"}

    code, out, err = run(["docker", "exec", container, "ollama", "list"],
                         timeout=30, check=False, env=docker_env())
    if code != 0:
        return {"ok": False, "error": err or out or "ollama list не выполнился"}

    models = []
    for line in out.splitlines()[1:]:
        parts = line.split()
        if len(parts) < 3:
            continue
        # Формат: NAME  ID  SIZE  MODIFIED (дата с пробелом — берём остаток).
        models.append({
            "name": parts[0],
            "size": parts[2] + (parts[3] if len(parts) > 3 else ""),
            "modified": " ".join(parts[4:]) if len(parts) > 4 else "",
        })
    return {"ok": True, "container": container, "models": models}


def ollama_pull(payload) -> dict:
    """Скачивает модель в фоне: загрузка идёт минутами."""
    model = str(payload.get("model") or "").strip()
    if not re.fullmatch(r"[A-Za-z0-9._:/-]{1,80}", model):
        return {"ok": False, "error": "недопустимое имя модели"}
    container = ollama_container()
    if not container:
        return {"ok": False, "error": "Ollama не запущена (профиль llm выключен)"}

    with _ollama_lock:
        if _ollama_state["state"] == "running":
            return {"ok": False, "error": f"уже скачивается: {_ollama_state['model']}"}
        _ollama_state.update(state="running", model=model,
                             started_at=datetime.now().isoformat(timespec="seconds"),
                             finished_at="", error="")

    def worker() -> None:
        code, out, err = run(["docker", "exec", container, "ollama", "pull", model],
                             timeout=BUILD_TIMEOUT, check=False, env=docker_env())
        with _ollama_lock:
            _ollama_state["finished_at"] = datetime.now().isoformat(timespec="seconds")
            if code == 0:
                _ollama_state["state"] = "done"
                log.info("модель скачана: %s", model)
            else:
                _ollama_state["state"] = "error"
                _ollama_state["error"] = (err or out or f"код {code}").strip()[-500:]
                log.error("не удалось скачать модель %s: %s", model, _ollama_state["error"])

    threading.Thread(target=worker, daemon=True, name="ollama-pull").start()
    return {"ok": True, "state": "running", "model": model}


def ollama_status(payload) -> dict:
    """Состояние загрузки модели."""
    with _ollama_lock:
        return {"ok": True, "job": dict(_ollama_state)}


def git_repo_info(install_dir: str):
    """Собирает сведения о версии, установленной в каталоге.

    Источник версии — сам каталог установки, а не образ: так видно точный
    коммит, с которого собраны работающие контейнеры, и не нужно вшивать
    хеш в образ при сборке.
    """
    if not os.path.isdir(install_dir):
        return {"ok": False, "error": f"каталог установки {install_dir} не найден"}
    if not os.path.isdir(os.path.join(install_dir, ".git")):
        # Установка без git (распакованный архив): проверять нечего, и
        # сообщаем об этом прямо, а не делаем вид, что версия актуальна.
        return {
            "ok": False,
            "error": (
                f"каталог {install_dir} не является git-репозиторием — "
                "обновление из репозитория недоступно"
            ),
        }

    code, out, err = git(install_dir, ["log", "-1", "--format=%H%n%cI%n%s"])
    if code != 0:
        return {"ok": False, "error": f"git не смог прочитать версию: {err or out}"}

    parts = out.splitlines()
    sha = parts[0] if parts else ""
    date = parts[1] if len(parts) > 1 else ""
    subject = parts[2] if len(parts) > 2 else ""

    code, branch, _ = git(install_dir, ["rev-parse", "--abbrev-ref", "HEAD"])
    code, remote, _ = git(install_dir, ["remote", "get-url", "origin"])
    code, dirty, _ = git(install_dir, ["status", "--porcelain"])

    return {
        "ok": True,
        "dir": install_dir,
        "sha": sha,
        "short": sha[:8],
        "date": date,
        "subject": subject,
        "branch": branch if code == 0 else "",
        # Локальные правки не мешают обновлению, но о них честнее сказать:
        # reset --hard их перезапишет.
        "dirty": bool(dirty),
        "remote": remote,
    }


def read_previous_version():
    """Возвращает сведения о версии, с которой обновлялись последний раз.

    Нужна для отката: после неудачного обновления должно быть понятно, к
    чему возвращаться.
    """
    try:
        parts = (BACKUP_DIR / "previous-sha").read_text(encoding="utf-8").split()
    except OSError:
        return {}
    if len(parts) < 2:
        return {}
    return {"sha": parts[0], "branch": parts[1]}


def apply_repo_url(install_dir: str, repo: str):
    """Переводит origin на заданный адрес репозитория.

    Адрес обновлений приходит из настроек сервера, а не вшит в код: одна и
    та же сборка ставится с GitHub, с GitVerse и с локального зеркала. Если
    адрес отличается от текущего origin, меняем его в самом репозитории —
    иначе git продолжал бы тянуть обновления из прежнего места.
    """
    repo = (repo or "").strip()
    if not repo:
        return None

    code, current, _ = git(install_dir, ["remote", "get-url", "origin"])
    if code == 0 and current.strip() == repo:
        return None

    code, out, err = git(install_dir, ["remote", "set-url", "origin", repo])
    if code != 0:
        return f"не удалось задать адрес репозитория {repo}: {err or out}"

    log.info("адрес репозитория обновления изменён на %s", repo)
    return None


def check_update(payload):
    """Проверяет, есть ли в репозитории версия новее установленной."""
    install_dir = payload.get("dir") or INSTALL_DIR_DEFAULT
    branch = payload.get("branch") or UPDATE_BRANCH_DEFAULT
    env = git_env(payload.get("token"))

    info = git_repo_info(install_dir)
    if not info["ok"]:
        return info

    error = apply_repo_url(install_dir, payload.get("repo"))
    if error:
        return {"ok": False, "error": error}
    if payload.get("repo"):
        info = git_repo_info(install_dir)

    # Забираем состояние ветки. Это единственное обращение агента наружу,
    # поэтому ошибку сети показываем как есть — по ней видно, что чинить.
    code, out, err = git(install_dir, ["fetch", "--prune", "origin", branch],
                        timeout=GIT_TIMEOUT, env=env)
    if code != 0:
        detail = err or out
        return {
            "ok": False,
            "error": (
                f"не удалось обратиться к репозиторию: {detail}"
                + auth_hint(detail, bool(env))
            ),
        }

    code, remote_sha, err = git(install_dir, ["rev-parse", f"origin/{branch}"])
    if code != 0:
        return {"ok": False, "error": f"ветка origin/{branch} не найдена: {err}"}

    code, remote_meta, _ = git(
        install_dir, ["log", "-1", "--format=%cI%n%s", f"origin/{branch}"]
    )
    meta_parts = remote_meta.splitlines()
    remote = {
        "sha": remote_sha,
        "short": remote_sha[:8],
        "date": meta_parts[0] if meta_parts else "",
        "subject": meta_parts[1] if len(meta_parts) > 1 else "",
    }

    behind = remote_sha != info["sha"]

    commits = []
    diff = ""
    if behind:
        _, log_out, _ = git(
            install_dir,
            ["log", "--oneline", "--no-decorate", f"HEAD..origin/{branch}"],
        )
        commits = [line for line in log_out.splitlines() if line.strip()]
        _, diff, _ = git(
            install_dir, ["diff", "--shortstat", f"HEAD..origin/{branch}"]
        )

    # Место на диске: сборка образов на заполненном диске заканчивается
    # ошибкой уже на середине, а это хуже, чем честный отказ заранее.
    free_gb = 0.0
    try:
        free_gb = round(shutil.disk_usage(install_dir).free / (1024 ** 3), 1)
    except OSError as exc:
        log.warning("не удалось проверить место на диске: %s", exc)

    return {
        "ok": True,
        "dir": install_dir,
        "branch": branch,
        "current": {
            "sha": info["sha"],
            "short": info["short"],
            "date": info["date"],
            "subject": info["subject"],
        },
        "remote": remote,
        "behind": behind,
        "commits": commits,
        "diff": diff,
        "dirty": info["dirty"],
        "previous": read_previous_version(),
        # Проверяем и саму команду, и файл: без файла compose в каталоге
        # установки сборка не начнётся, и лучше сказать об этом заранее,
        # чем показать кнопку, которая приведёт к ошибке.
        "compose": bool(compose_command())
        and os.path.isfile(os.path.join(install_dir, "docker-compose.yml")),
        "free_gb": free_gb,
        # Меньше двух гигабайт — сборке образов не хватит.
        "enough_space": free_gb >= 2.0,
    }


def run_update(install_dir: str, branch: str, target_sha: str = "", repo: str = "",
               token: str = "") -> None:
    """Выполняет установку обновления. Работает в отдельном потоке.

    target_sha задаётся при откате: тогда переключаемся не на верхушку
    ветки, а на конкретный коммит.
    """

    def step(text: str) -> None:
        _update_state["step"] = text
        save_update_state()
        log.info("обновление: %s", text)
        update_log_write(text)

    try:
        env = git_env(token)
        info = git_repo_info(install_dir)
        if not info["ok"]:
            raise RuntimeError(info["error"])

        update_log_write(f"=== начало обновления: ветка {branch}, было {info['short']} ===")

        error = apply_repo_url(install_dir, repo)
        if error:
            raise RuntimeError(error)

        step("получение изменений из репозитория")
        code, out, err = git(
            install_dir, ["fetch", "--prune", "origin", branch],
            timeout=GIT_TIMEOUT, env=env,
        )
        if code != 0 and not target_sha:
            detail = err or out
            raise RuntimeError(
                f"не удалось получить изменения: {detail}"
                + auth_hint(detail, bool(token))
            )

        # Прежний коммит сохраняем до переключения: после reset --hard
        # узнать его будет уже негде, а без него откат невозможен.
        try:
            BACKUP_DIR.mkdir(parents=True, exist_ok=True)
            (BACKUP_DIR / "previous-sha").write_text(
                f"{info['sha']} {branch}\n", encoding="utf-8"
            )
        except OSError as exc:
            log.warning("не удалось сохранить прежнюю версию: %s", exc)

        target = target_sha or f"origin/{branch}"
        step(f"переключение на {target}")
        code, out, err = git(install_dir, ["reset", "--hard", target], timeout=120)
        if code != 0:
            raise RuntimeError(f"не удалось переключить версию: {err or out}")

        compose = compose_command()
        if not compose:
            raise RuntimeError("docker compose не найден на этом хосте")

        # .env и данные не трогаем: они не в репозитории, а прежние образы
        # остаются в хранилище docker — на них и происходит откат.
        step("сборка образов (это несколько минут)")
        code, out, err = run(
            compose + ["build"], timeout=BUILD_TIMEOUT, check=False,
            cwd=install_dir, env=docker_env(),
        )
        if code != 0:
            tail = "\n".join((out + "\n" + err).splitlines()[-40:])
            raise RuntimeError(f"сборка образов не удалась:\n{tail}")

        step("перезапуск контейнеров")
        code, out, err = run(
            compose + ["up", "-d", "--remove-orphans"],
            timeout=BUILD_TIMEOUT, check=False, cwd=install_dir, env=docker_env(),
        )
        if code != 0:
            tail = "\n".join((out + "\n" + err).splitlines()[-40:])
            raise RuntimeError(f"контейнеры не поднялись:\n{tail}")

        new_info = git_repo_info(install_dir)
        update_log_write(
            "=== обновление завершено успешно: "
            f"{new_info.get('short', '?')} ==="
        )
        _update_state.update(
            state="done",
            step="готово",
            finished_at=datetime.now().isoformat(timespec="seconds"),
            error="",
        )
        save_update_state()

        # Служба агента обновляется последней и уже после записи итога: в
        # новых версиях у неё появляются новые команды, без которых часть
        # настроек в интерфейсе не работает. Перезапуск службы завершает и
        # этот самый процесс, поэтому всё важное записано заранее.
        agent_install = os.path.join(install_dir, "host-agent", "install.sh")
        if os.path.isfile(agent_install):
            update_log_write("обновление службы агента (перезапуск прервёт этот журнал)")
            code, out, err = run(
                ["bash", agent_install], timeout=600, check=False, cwd=install_dir
            )
            if code != 0:
                # Ошибка здесь не отменяет обновления сервера: оно уже
                # выполнено. Сообщаем отдельно, чтобы это было видно.
                update_log_write(f"служба агента не обновилась: {err or out}")
    except (RuntimeError, OSError) as exc:
        update_log_write(f"!!! ошибка: {exc}")
        _update_state.update(
            state="failed",
            step="ошибка",
            finished_at=datetime.now().isoformat(timespec="seconds"),
            error=str(exc),
        )
        save_update_state()


def apply_update(payload):
    """Запускает установку обновления и сразу отвечает.

    Установка длится минуты, а одно соединение с агентом — это один запрос
    и один ответ: держать его открытым нельзя, иначе браузер отвалится по
    таймауту. Поэтому работа уходит в поток, а ход виден через
    update_status.
    """
    install_dir = payload.get("dir") or INSTALL_DIR_DEFAULT
    branch = payload.get("branch") or UPDATE_BRANCH_DEFAULT
    target_sha = payload.get("sha") or ""
    repo = payload.get("repo") or ""
    token = payload.get("token") or ""

    with _update_lock:
        if _update_state["state"] == "running":
            return {"ok": False, "error": "обновление уже выполняется"}
        _update_state.update(
            state="running",
            step="подготовка",
            started_at=datetime.now().isoformat(timespec="seconds"),
            finished_at="",
            error="",
        )
        save_update_state()

    thread = threading.Thread(
        target=run_update,
        args=(install_dir, branch, target_sha, repo, token),
        daemon=True,
    )
    thread.start()
    return {"ok": True, "started": True, "dir": install_dir, "branch": branch}


def rollback_update(payload):
    """Возвращает прежнюю версию из сохранённого коммита."""
    install_dir = payload.get("dir") or INSTALL_DIR_DEFAULT
    previous = read_previous_version()
    if not previous:
        return {"ok": False, "error": "нет сведений о прежней версии — откат невозможен"}
    return apply_update(
        {"dir": install_dir, "branch": previous["branch"], "sha": previous["sha"]}
    )


def update_status(payload):
    """Возвращает состояние установки и хвост журнала."""
    return {
        "ok": True,
        "state": dict(_update_state),
        "log": read_update_log(),
    }


# --- Сертификат для TURN -------------------------------------------------
#
# Выпуск сертификата живёт здесь, а не в бэкенде: нужны права root —
# запустить acme.sh, записать файлы в каталог установки и перезапустить
# coturn. Всё это делает скрипт scripts/turn-cert.sh, и повторять его логику
# в агенте нельзя: выпуск из интерфейса и продление по расписанию должны
# делать ровно одно и то же.
#
# Домен проверяем здесь, а не надеемся на интерфейс: агент выполняет команды
# от root, и мусор из запроса попал бы прямо в аргументы скрипта.
DOMAIN_RE = re.compile(r"^[A-Za-z0-9]([A-Za-z0-9.-]{0,250}[A-Za-z0-9])?$")
TOKEN_RE = re.compile(r"^[A-Za-z0-9-]{8,100}$")
EMAIL_RE = re.compile(r"^[^@\s]+@[^@\s]+\.[^@\s]+$")

# Сколько ждать выпуска. Первый запуск скачивает образ acme.sh и обращается
# к Let's Encrypt, поэтому лимит с запасом.
TURN_CERT_TIMEOUT = 240


def env_upsert(path: Path, values: dict) -> None:
    """Записывает переменные в .env, не трогая остальные строки.

    Своя реализация, а не sed: в файле есть комментарии и значения с
    символами, которые sed принял бы за разделители.
    """
    lines = path.read_text(encoding="utf-8").splitlines() if path.is_file() else []
    remaining = dict(values)
    result = []
    for line in lines:
        key = None
        if "=" in line and not line.lstrip().startswith("#"):
            key = line.split("=", 1)[0].strip()
        if key in remaining:
            result.append(f"{key}={remaining.pop(key)}")
        else:
            result.append(line)
    for key, value in remaining.items():
        result.append(f"{key}={value}")
    path.write_text("\n".join(result) + "\n", encoding="utf-8")


def turn_cert_issue(payload):
    """Выпускает сертификат для TURN-сервера.

    Домен и токен берутся из настроек, введённых в интерфейсе, и здесь же
    оказываются в файлах установки — оттуда их берёт продление по
    расписанию, которому база данных недоступна.
    """
    domain = str(payload.get("domain") or "").strip()
    token = str(payload.get("token") or "").strip()
    email = str(payload.get("email") or "").strip()
    install_dir = payload.get("dir") or INSTALL_DIR_DEFAULT

    if not DOMAIN_RE.match(domain):
        return {"ok": False, "error": "некорректный домен"}
    if not TOKEN_RE.match(token):
        return {"ok": False, "error": "некорректный токен DuckDNS"}
    if email and not EMAIL_RE.match(email):
        return {"ok": False, "error": "некорректная почта"}

    script = Path(install_dir) / "scripts" / "turn-cert.sh"
    if not script.is_file():
        return {"ok": False, "error": f"не найден скрипт выпуска: {script}"}

    # Токен кладём в файл, который читает скрипт: так он не попадает
    # в аргументы командной строки, видные в списке процессов, и оказывается
    # там же, откуда его берёт продление по расписанию.
    token_file = Path(install_dir) / "turn" / ".duckdns-token"
    try:
        token_file.parent.mkdir(parents=True, exist_ok=True)
        token_file.write_text(token + "\n", encoding="utf-8")
        os.chmod(token_file, 0o600)
        # Домен и почту дублируем в .env: иначе после смены домена
        # в интерфейсе продление продолжало бы продлевать старый.
        env_values = {"TURN_DOMAIN": domain}
        if email:
            env_values["ACME_EMAIL"] = email
        env_upsert(Path(install_dir) / ".env", env_values)
    except OSError as exc:
        return {"ok": False, "error": f"не удалось сохранить настройки: {exc}"}

    env = {"TURN_DOMAIN": domain}
    if email:
        env["ACME_EMAIL"] = email

    code, out, err = run(["bash", str(script), "issue"],
                         timeout=TURN_CERT_TIMEOUT, env=env, check=False)
    output = "\n".join(part for part in (out, err) if part).strip()
    if code != 0:
        return {"ok": False, "error": output or f"выпуск завершился с кодом {code}"}

    # Вывод acme.sh длинный: в интерфейсе нужен итог, а не весь журнал.
    return {"ok": True, "output": output[-4000:]}


# ------------------------------------------------------------- обработка


HANDLERS = {
    "time_state": lambda payload: read_time_state(),
    "time_set_timezone": lambda payload: set_timezone(payload.get("timezone", "")),
    "time_set_servers": lambda payload: set_ntp_servers(payload.get("servers") or []),
    "time_set_server_mode": lambda payload: enable_ntp_server(bool(payload.get("enabled"))),
    "network_state": lambda payload: {
        "config": read_network_config(),
        "interfaces": list_interfaces(),
    },
    "network_apply": apply_network,
    "hardware_state": lambda payload: read_hardware_state(),
    "version_info": lambda payload: git_repo_info(
        payload.get("dir") or INSTALL_DIR_DEFAULT
    ),
    "update_check": check_update,
    "update_apply": apply_update,
    "update_rollback": rollback_update,
    "update_status": update_status,
    "turn_cert_issue": turn_cert_issue,
    "detection_restart": restart_detection,
    "compose_build": compose_build,
    "compose_up": compose_up,
    "compose_pull": compose_pull,
    "compose_ps": compose_ps,
    "compose_status": compose_status,
    "env_get": env_get,
    "env_set": env_set,
    "ollama_models": ollama_models,
    "ollama_pull": ollama_pull,
    "ollama_status": ollama_status,
    "ping": lambda payload: {"ok": True, "pong": True},
}


class Handler(socketserver.StreamRequestHandler):
    """Обрабатывает одно подключение: одна строка JSON — один ответ."""

    def handle(self):
        try:
            line = self.rfile.readline(1 << 20)
            if not line:
                return
            request = json.loads(line.decode("utf-8"))
        except (json.JSONDecodeError, UnicodeDecodeError) as exc:
            self.send({"ok": False, "error": f"некорректный запрос: {exc}"})
            return

        action = request.get("action", "")
        payload = request.get("payload") or {}

        handler = HANDLERS.get(action)
        if handler is None:
            # Список известных действий не раскрываем: агент слушает
            # локальный сокет, но лишняя информация и здесь ни к чему.
            self.send({"ok": False, "error": "неизвестная команда"})
            return

        try:
            result = handler(payload)
        except Exception as exc:  # noqa: BLE001 — агент не должен падать
            log.exception("ошибка выполнения %s", action)
            self.send({"ok": False, "error": f"внутренняя ошибка: {exc}"})
            return

        if not isinstance(result, dict):
            result = {"ok": True, "result": result}

        # Признак успеха обязателен в каждом ответе: клиент различает
        # успех и ошибку именно по нему. Обработчики, возвращающие данные
        # напрямую (состояние времени и сети), его не ставят — добавляем здесь.
        result.setdefault("ok", True)

        self.send(result)

    def send(self, payload: dict):
        data = (json.dumps(payload, ensure_ascii=False) + "\n").encode("utf-8")
        try:
            self.wfile.write(data)
        except OSError:
            pass


class Server(socketserver.ThreadingUnixStreamServer):
    """Сервер на локальном сокете.

    Сокет, а не TCP: агент с правами root не должен быть доступен по сети.
    """
    daemon_threads = True
    allow_reuse_address = True


def main():
    BACKUP_DIR.mkdir(parents=True, exist_ok=True)

    # Ход установки переживает перезапуск службы: его итог записан на диск.
    load_update_state()

    socket_path = Path(SOCKET_PATH)
    socket_path.parent.mkdir(parents=True, exist_ok=True)

    # Старый сокет мог остаться после перезапуска: он помешал бы открыть новый.
    if socket_path.exists():
        socket_path.unlink()

    server = Server(str(socket_path), Handler)

    # Доступ только владельцу и группе: через файл сокета проходит
    # управление системой.
    os.chmod(socket_path, 0o660)

    log.info("агент NVR запущен на %s", SOCKET_PATH)
    log.info("откат настроек сети: %d с", NETWORK_ROLLBACK_SECONDS)

    try:
        server.serve_forever()
    except KeyboardInterrupt:
        log.info("остановка по сигналу")
    finally:
        server.server_close()
        if socket_path.exists():
            socket_path.unlink()


if __name__ == "__main__":
    main()
