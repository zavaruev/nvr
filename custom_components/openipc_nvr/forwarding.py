"""Передача датчиков Home Assistant в сервер видеонаблюдения.

Зачем это нужно. Датчик протечки, геркон на калитке, реле давления — всё,
что живёт в ассистенте, для сервера остаётся невидимым: камера снимет
воду в подвале, но не свяжет её с тем, что сработал датчик. Отправив
событие датчика на сервер обычным сигналом, мы получаем запись с кадрами,
строку в ленте и срабатывание правил охраны — без отдельного кода под
каждый тип датчика.

Почему пересылка живёт в интеграции, а не в карточке. Карточка работает,
только пока открыта панель. Датчик протечки срабатывает ночью, когда
панель никто не смотрит, и пересылка из карточки пропустила бы ровно те
события, ради которых её заводят.

Выбор датчиков хранится в файле ассистента (.storage), а не в карточке:
тогда он виден серверу, переживает перезапуск и не зависит от того,
на какой панели открыта карточка.
"""

from __future__ import annotations

import logging
from typing import Any

from homeassistant.core import Event, HomeAssistant, callback
from homeassistant.helpers.storage import Store

from .api import NvrApiClient, NvrAuthError, NvrConnectionError
from .const import DOMAIN

_LOGGER = logging.getLogger(__name__)

# Файл с настройкой пересылки. Версия входит в имя: если формат изменится,
# старая настройка не будет прочитана как новая.
STORAGE_VERSION = 1
STORAGE_KEY = f"{DOMAIN}.forwarded"

# Состояния, которые не означают события.
#
# «Недоступен» — это не «сработал»: датчик мог отвалиться от сети, и
# отправлять такой переход на сервер значило бы поднимать тревогу из-за
# севшей батарейки.
IGNORED_STATES = frozenset({"unavailable", "unknown", ""})


class SensorForwarder:
    """Следит за выбранными датчиками и шлёт их состояния на сервер."""

    def __init__(self, hass: HomeAssistant, client: NvrApiClient) -> None:
        self.hass = hass
        self.client = client
        self._store: Store[dict[str, Any]] = Store(hass, STORAGE_VERSION, STORAGE_KEY)
        self._entities: list[str] = []
        self._source: str = ""
        # Отмена подписки на изменения состояний.
        self._unsub = None
        # Последние отправленные состояния: защита от повторов, когда
        # ассистент присылает несколько изменений подряд с тем же
        # значением (обновилось описание — состояние прежнее).
        self._last: dict[str, str] = {}

    @property
    def entities(self) -> list[str]:
        return list(self._entities)

    @property
    def source(self) -> str:
        return self._source

    async def async_load(self) -> None:
        """Читает настройку из файла и подписывается на изменения."""
        data = await self._store.async_load() or {}
        self._entities = [str(e) for e in data.get("entities") or []]
        self._source = str(data.get("source") or "")
        self._subscribe()

    async def async_set(self, entities: list[str], source: str) -> None:
        """Заменяет список датчиков и источник сигнала."""
        # Дубли убираем здесь: один и тот же датчик, выбранный в карточке
        # дважды, дал бы два одинаковых сигнала на каждое срабатывание,
        # а сервер посчитал бы второй дублем и записал предупреждение.
        self._entities = list(dict.fromkeys(str(e) for e in entities if e))
        self._source = source or ""
        self._last = {}
        await self._store.async_save(
            {"entities": self._entities, "source": self._source}
        )
        self._subscribe()

    @callback
    def _subscribe(self) -> None:
        """Подписывается (или переподписывается) на изменения состояний."""
        if self._unsub is not None:
            self._unsub()
            self._unsub = None
        if not self._entities:
            return
        # Шина ассистента шлёт все изменения состояний, поэтому фильтр
        # ставим сразу в подписке: обработчик вызывается только для
        # выбранных датчиков.
        self._unsub = self.hass.bus.async_listen(
            "state_changed", self._handle_state
        )

    @callback
    def _handle_state(self, event: Event) -> None:
        """Отправляет сигнал, если изменился выбранный датчик."""
        entity_id = str(event.data.get("entity_id") or "")
        if entity_id not in self._entities or not self._source:
            return

        new_state = event.data.get("new_state")
        old_state = event.data.get("old_state")
        if new_state is None:
            return

        value = str(new_state.state)
        if value in IGNORED_STATES:
            return
        # Переход «нет предыдущего состояния» бывает при перезапуске
        # ассистента: это не событие датчика, и тревогу по нему поднимать
        # нельзя.
        if old_state is None:
            self._last[entity_id] = value
            return
        if str(old_state.state) == value:
            return
        if self._last.get(entity_id) == value:
            return

        self._last[entity_id] = value
        name = new_state.attributes.get("friendly_name") or entity_id
        # Ключ сигнала включает значение: сервер отбрасывает повторы
        # в пределах десяти секунд, и «открылось/закрылось» подряд
        # осталось бы без второй половины, если бы ключ был один.
        self.hass.async_create_task(
            self._send(
                key=f"{entity_id}={value}",
                note=f"{name}: {value}",
            )
        )

    async def _send(self, key: str, note: str) -> None:
        """Отправляет сигнал на сервер."""
        try:
            await self.client.send_signal(self._source, key, note)
        except NvrAuthError as err:
            _LOGGER.error("Датчики: сервер отклонил учётные данные: %s", err)
        except NvrConnectionError as err:
            # Недоступный сервер — обычное дело при обрыве сети. Ошибка
            # в журнале поминает датчик, иначе причину ищут в нём.
            _LOGGER.warning("Датчики: сигнал %s не отправлен: %s", key, err)
