"""Интеграция OpenIPC NVR с Home Assistant.

Компонент подключается к нашему серверу видеонаблюдения и отдаёт в ассистент
камеры, события детекции, управление дверями СКУД и статистику.

Название `openipc_nvr`, а не `openipc`: под коротким именем в ассистенте уже
живёт другой компонент для камер с озвучкой домофона. Совпадение имён привело
бы к тому, что установка одного затирала бы другой.
"""

from __future__ import annotations

import logging

import aiohttp
import voluptuous as vol
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import CONF_HOST, CONF_PASSWORD, CONF_PORT, CONF_USERNAME
from homeassistant.core import HomeAssistant, ServiceCall
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers import config_validation as cv
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .api import NvrApiClient, NvrAuthError, NvrConnectionError
from .const import (
    DEFAULT_PORT,
    DOMAIN,
    PLATFORMS,
    SERVICE_SET_FORWARDED_SENSORS,
    SERVICE_SET_SECURITY_MODE,
)
from .coordinator import NvrCoordinator
from .forwarding import SensorForwarder
from .frontend import async_setup_frontend
from .snapshot import async_setup_snapshot_webhook
from .webhook import WebhookRegistration, async_setup_webhook

_LOGGER = logging.getLogger(__name__)

# Тип записи конфигурации. Аннотация нужна для статической проверки в свежих
# версиях Home Assistant: без неё типы сущностей считаются неопределёнными.
type OpenIpvNvrConfigEntry = ConfigEntry[NvrCoordinator]


async def async_setup_entry(hass: HomeAssistant, entry: OpenIpvNvrConfigEntry) -> bool:
    """Поднимает интеграцию для одной записи конфигурации."""
    session = async_get_clientsession(hass)
    client = NvrApiClient(
        session,
        entry.data[CONF_HOST],
        entry.data.get(CONF_PORT, DEFAULT_PORT),
        entry.data[CONF_USERNAME],
        entry.data[CONF_PASSWORD],
    )

    try:
        await client.authenticate()
    except NvrAuthError:
        _LOGGER.error(
            "Сервер %s отклонил учётные данные. Проверьте логин и пароль",
            entry.data[CONF_HOST],
        )
        return False
    except NvrConnectionError as err:
        _LOGGER.error("Сервер %s недоступен: %s", entry.data[CONF_HOST], err)
        return False
    except aiohttp.ClientError as err:
        _LOGGER.error("Не удалось связаться с сервером %s: %s", entry.data[CONF_HOST], err)
        return False

    coordinator = NvrCoordinator(hass, client)
    await coordinator.async_config_entry_first_refresh()

    entry.runtime_data = coordinator
    hass.data.setdefault(DOMAIN, {})[entry.entry_id] = coordinator

    # Приём событий от сервера. Заводится после первого опроса намеренно:
    # если сервер недоступен или учётные данные неверны, настройка
    # завершится раньше, и подписка на несуществующий сервер не появится.
    registration = await async_setup_webhook(hass, entry, client)
    if registration is not None:
        hass.data[DOMAIN][f"{entry.entry_id}_webhook"] = registration

    # Приём снимков событий для карточек. Его адрес запоминаем на
    # координаторе: датчик событий строит по нему ссылки для панели.
    coordinator.snapshot_webhook_id = await async_setup_snapshot_webhook(hass, client)

    # Пересылка датчиков ассистента на сервер. Живёт на координаторе,
    # чтобы карточка могла прочитать текущий выбор через своё
    # представление, не заводя второй источник правды.
    forwarder = SensorForwarder(hass, client)
    await forwarder.async_load()
    coordinator.forwarder = forwarder

    # Файл карточки и её подключение к панели. Едет вместе с интеграцией,
    # чтобы установка через HACS сразу давала и сущности, и карточку.
    await async_setup_frontend(hass)

    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)

    # Службы регистрируются здесь, а не в async_setup: пока нет ни одного
    # сервера, вызывать их не на что. Повторная настройка второго сервера
    # не должна падать с «служба уже есть» — поэтому проверка.
    _async_register_services(hass)

    entry.async_on_unload(entry.add_update_listener(_async_update_listener))
    return True


async def async_unload_entry(hass: HomeAssistant, entry: OpenIpvNvrConfigEntry) -> bool:
    """Выгружает интеграцию."""
    unloaded = await hass.config_entries.async_unload_platforms(entry, PLATFORMS)
    if unloaded:
        store = hass.data.get(DOMAIN, {})

        # Подписки снимаются вместе с выгрузкой. Без этого сервер продолжал
        # бы слать события на адрес, которого больше нет: он накапливал бы
        # отказы доставки, а после повторного включения интеграции в истории
        # оставались бы чужие ошибки.
        registration: WebhookRegistration | None = store.pop(
            f"{entry.entry_id}_webhook", None
        )
        if registration is not None:
            await registration.async_unregister(entry.runtime_data.client)

        # Приём снимков снимается вместе с остальными: иначе после
        # удаления интеграции адрес оставался бы живым и принимал запросы.
        snapshot_hook = getattr(entry.runtime_data, "snapshot_webhook_id", None)
        if snapshot_hook:
            from homeassistant.components import webhook as webhook_component

            webhook_component.async_unregister(hass, snapshot_hook)

        store.pop(entry.entry_id, None)
    return unloaded


async def _async_update_listener(
    hass: HomeAssistant, entry: OpenIpvNvrConfigEntry
) -> None:
    """Перезагружает интеграцию после изменения настроек."""
    await hass.config_entries.async_reload(entry.entry_id)

# Схема службы выбора датчиков для пересылки.
#
# Список сущностей обязателен: пустой список — это осознанное «ничего не
# пересылать», и его тоже нужно уметь задать.
SERVICE_SET_FORWARDED_SENSORS_SCHEMA = vol.Schema(
    {
        vol.Required("entities"): vol.All(cv.ensure_list, [cv.entity_id]),
        vol.Required("source"): cv.string,
    }
)


# Схема службы переключения режима.
#
# Режим обязателен, причина — нет: она попадает в журнал сервера, и
# заставлять вводить её в каждой автоматизации значило бы получать
# однообразные «автоматизация». Пустая причина честнее выдуманной.
SERVICE_SET_SECURITY_MODE_SCHEMA = vol.Schema(
    {
        vol.Required("mode"): cv.string,
        vol.Optional("reason", default=""): cv.string,
    }
)


def _first_coordinator(hass: HomeAssistant) -> NvrCoordinator | None:
    """Первый настроенный сервер.

    В хранилище интеграции лежат не только координаторы, но и подписки на
    вебхуки, поэтому перебираем значения по типу, а не берём первое
    попавшееся.
    """
    for value in hass.data.get(DOMAIN, {}).values():
        if isinstance(value, NvrCoordinator):
            return value
    return None


def _async_register_services(hass: HomeAssistant) -> None:
    """Регистрирует службы интеграции.

    Каждая служба проверяется отдельно: общая проверка «хоть одна уже есть»
    оставила бы вторую незарегистрированной, если первая осталась от
    прежней загрузки компонента.
    """
    if not hass.services.has_service(DOMAIN, SERVICE_SET_SECURITY_MODE):
        _register_security_mode_service(hass)
    if not hass.services.has_service(DOMAIN, SERVICE_SET_FORWARDED_SENSORS):
        _register_forwarded_sensors_service(hass)


def _register_security_mode_service(hass: HomeAssistant) -> None:
    """Служба переключения режима охраны."""

    async def _set_security_mode(call: ServiceCall) -> None:
        coordinator = _first_coordinator(hass)
        if coordinator is None:
            raise HomeAssistantError("Сервер OpenIPC NVR не настроен")

        try:
            await coordinator.client.set_security_mode(
                str(call.data["mode"]), str(call.data.get("reason") or "")
            )
        except NvrAuthError as err:
            raise HomeAssistantError(f"Сервер отклонил учётные данные: {err}") from err
        except NvrConnectionError as err:
            raise HomeAssistantError(f"Не удалось переключить режим: {err}") from err

        # Опрос сразу после переключения: иначе датчик режима показал бы
        # старое значение до следующего цикла, и автоматизация, сработавшая
        # по датчику, приняла бы решение по устаревшим данным.
        await coordinator.async_request_refresh()

    hass.services.async_register(
        DOMAIN,
        SERVICE_SET_SECURITY_MODE,
        _set_security_mode,
        schema=SERVICE_SET_SECURITY_MODE_SCHEMA,
    )


def _register_forwarded_sensors_service(hass: HomeAssistant) -> None:
    """Служба выбора датчиков для пересылки в сервер."""

    async def _set_forwarded_sensors(call: ServiceCall) -> None:
        coordinator = _first_coordinator(hass)
        forwarder = getattr(coordinator, "forwarder", None) if coordinator else None
        if forwarder is None:
            raise HomeAssistantError("Сервер OpenIPC NVR не настроен")

        await forwarder.async_set(
            list(call.data["entities"]), str(call.data["source"])
        )
        _LOGGER.info(
            "Датчики: пересылка настроена — %d шт., источник %s",
            len(forwarder.entities),
            forwarder.source,
        )

    hass.services.async_register(
        DOMAIN,
        SERVICE_SET_FORWARDED_SENSORS,
        _set_forwarded_sensors,
        schema=SERVICE_SET_FORWARDED_SENSORS_SCHEMA,
    )
