/**
 * Карточка охраны OpenIPC NVR.
 *
 * Три части в одной карточке, потому что оператор смотрит на них вместе:
 *
 *  1. режим охраны — включить и снять, с причиной в журнале сервера;
 *  2. датчики ассистента, которые передаются в сервер как внешние сигналы;
 *  3. лента событий с нашими кадрами.
 *
 * Почему выбор датчиков сохраняется службой, а не в карточке. Пересылку
 * ведёт интеграция: датчик протечки срабатывает ночью, когда панель
 * закрыта, и пересылка из браузера пропустила бы ровно то событие, ради
 * которого её завели. Карточка только сохраняет выбор и показывает, что
 * уже выбрано.
 *
 * Собрана без сборщика: один файл, который браузер загружает как модуль.
 */

const SECURITY_API = "openipc_nvr/security";
const EVENTS_API = "openipc_nvr/events";

// Интервал перезапроса состояния охраны. Режим меняется редко, но карточка
// может быть открыта на планшете сутками: без опроса она показывала бы
// режим на момент открытия.
const SECURITY_REFRESH_MS = 60000;

// Интервал перезапроса ленты. Свежие события приходят шиной ассистента,
// а этот запрос добирает историю.
const EVENTS_REFRESH_MS = 120000;

// Сколько датчиков показывать в списке за раз. В доме их бывает несколько
// сотен, и полный список превратил бы карточку в бесконечную простыню,
// в которой ничего не найти. Остальное — через поиск.
const MAX_ENTITY_ROWS = 200;

const FORWARDABLE_DOMAINS = ["binary_sensor", "sensor", "input_boolean", "switch"];

class OpenIpcNvrSecurityCard extends HTMLElement {
  constructor() {
    super();
    this.attachShadow({ mode: "open" });
    this._security = null;
    this._events = [];
    this._eventsFromServer = null;

    // Выбор датчиков: черновик, который ещё не сохранён.
    this._selected = [];
    this._source = "";
    this._filter = "";
    this._dirty = false;
    this._pickOpen = false;

    this._timers = [];
    this._busy = false;
    this._lastKey = null;
  }

  setConfig(config) {
    this._config = {
      title: config.title || "Охрана",
      columns: config.columns || 3,
      hours: config.hours || 24,
      limit: config.limit || 12,
      // Можно скрыть любую из частей, если на панели нужна только одна.
      show_modes: config.show_modes !== false,
      show_sensors: config.show_sensors !== false,
      show_events: config.show_events !== false,
    };
    this._lastKey = null;
    this._render();
    this._fetchSecurity();
    this._fetchEvents();
  }

  set hass(hass) {
    this._hass = hass;
    if (!this._timers.length) {
      this._startTimers();
    }
    this._apply();
  }

  _startTimers() {
    this._fetchSecurity();
    this._fetchEvents();
    this._timers.push(setInterval(() => this._fetchSecurity(), SECURITY_REFRESH_MS));
    this._timers.push(setInterval(() => this._fetchEvents(), EVENTS_REFRESH_MS));
  }

  connectedCallback() {}

  disconnectedCallback() {
    this._timers.forEach((t) => clearInterval(t));
    this._timers = [];
  }

  async _fetchSecurity() {
    if (!this._hass) return;
    try {
      const data = await this._hass.callApi("GET", SECURITY_API);
      this._security = data || null;
      // Черновик не перетираем: иначе введённый, но ещё не сохранённый
      // выбор исчезнет при очередном опросе.
      if (!this._dirty && data?.forwarded) {
        this._selected = Array.isArray(data.forwarded.entities)
          ? [...data.forwarded.entities]
          : [];
        this._source = data.forwarded.source || "";
        this._healSource(data.sources || []);
      }
      this._lastKey = null;
      this._apply();
    } catch (err) {
      console.warn("openipc-nvr-security: состояние охраны не получено", err);
    }
  }

  async _fetchEvents() {
    if (!this._hass || !this._config) return;
    const parts = [`hours=${this._config.hours}`, `limit=${this._config.limit}`];
    try {
      const data = await this._hass.callApi("GET", `${EVENTS_API}?${parts.join("&")}`);
      this._eventsFromServer = Array.isArray(data?.events) ? data.events : [];
    } catch (err) {
      console.warn("openipc-nvr-security: события не получены", err);
    }
    this._lastKey = null;
    this._apply();
  }

  _apply() {
    if (!this._config) return;
    this._events = this._collectEvents();
    const key = JSON.stringify([
      this._security?.state,
      this._security?.modes,
      this._security?.sources,
      this._selected,
      this._source,
      this._filter,
      this._pickOpen,
      this._dirty,
      this._events.length,
      this._events[0]?.id,
    ]);
    if (key === this._lastKey) return;
    this._lastKey = key;
    this._render();
  }

  _collectEvents() {
    const all = this._eventsFromServer || [];
    const since = Date.now() - this._config.hours * 3600 * 1000;
    return all
      .filter((ev) => {
        const ts = Date.parse(ev.timestamp || "");
        return !Number.isNaN(ts) && ts >= since;
      })
      .slice(0, this._config.limit);
  }

  // --- действия ---

  async _setMode(code) {
    if (this._busy) return;
    const reason = window.prompt(
      `Причина переключения режима «${this._modeName(code)}»:`,
      "",
    );
    if (reason === null) return;
    this._busy = true;
    try {
      await this._hass.callService("openipc_nvr", "set_security_mode", {
        mode: code,
        reason: reason || "переключено из карточки Home Assistant",
      });
      await this._fetchSecurity();
    } catch (err) {
      console.warn("openipc-nvr-security: режим не переключён", err);
      window.alert(`Не удалось переключить режим: ${err?.message || err}`);
    } finally {
      this._busy = false;
    }
  }

  async _saveSensors() {
    if (this._busy) return;
    if (!this._source) {
      window.alert("Выберите источник сигналов на сервере");
      return;
    }
    this._busy = true;
    try {
      await this._hass.callService("openipc_nvr", "set_forwarded_sensors", {
        entities: this._selected,
        source: this._source,
      });
      this._dirty = false;
      this._sourceHealed = false;
      this._pickOpen = false;
      await this._fetchSecurity();
    } catch (err) {
      console.warn("openipc-nvr-security: выбор датчиков не сохранён", err);
      window.alert(`Не удалось сохранить выбор: ${err?.message || err}`);
    } finally {
      this._busy = false;
    }
  }

  _toggleEntity(entityId) {
    const has = this._selected.includes(entityId);
    this._selected = has
      ? this._selected.filter((e) => e !== entityId)
      : [...this._selected, entityId];
    this._dirty = true;
    this._lastKey = null;
    this._render();
    // Возвращаем фокус в поиск: иначе после каждого выбранного датчика
    // приходилось бы заново нажимать в поле.
    const field = this.shadowRoot.getElementById("filter");
    if (field) {
      field.focus();
      field.setSelectionRange(field.value.length, field.value.length);
    }
  }

  _modeName(code) {
    const list = this._security?.modes || [];
    const found = list.find((m) => m.code === code);
    return found?.name || code;
  }

  // --- отрисовка ---

  _render() {
    if (!this._config) return;

    this.shadowRoot.innerHTML = `
      <style>
        ha-card { padding: 12px 16px 16px; }
        .head {
          display: flex; align-items: baseline; justify-content: space-between;
          gap: 8px; margin-bottom: 10px;
        }
        .title { font-size: 18px; font-weight: 500; }
        .sub { font-size: 12px; color: var(--secondary-text-color); }
        .section { margin-top: 14px; }
        .section-title {
          font-size: 13px; font-weight: 500; text-transform: uppercase;
          letter-spacing: 0.4px; color: var(--secondary-text-color);
          margin-bottom: 8px;
        }
        .modes { display: flex; flex-wrap: wrap; gap: 8px; }
        button.mode {
          font: inherit; font-size: 13px; padding: 7px 12px; border-radius: 16px;
          border: 1px solid var(--divider-color); background: none;
          color: var(--primary-text-color); cursor: pointer;
        }
        button.mode.current {
          background: var(--primary-color); border-color: var(--primary-color);
          color: var(--text-primary-color, #fff); cursor: default;
        }
        button.mode:disabled { opacity: 0.6; cursor: progress; }
        .state-line {
          font-size: 12px; color: var(--secondary-text-color); margin-bottom: 8px;
        }
        .state-line b { color: var(--primary-text-color); font-weight: 500; }
        .sensors-head {
          display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
        }
        .chips { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
        .chip {
          font-size: 12px; padding: 3px 9px; border-radius: 12px;
          background: var(--secondary-background-color);
          display: inline-flex; align-items: center; gap: 6px;
        }
        .chip button {
          border: none; background: none; cursor: pointer; font: inherit;
          color: var(--secondary-text-color); padding: 0; line-height: 1;
        }
        .picker {
          margin-top: 10px; border: 1px solid var(--divider-color);
          border-radius: 10px; padding: 10px;
        }
        .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
        input[type=text], select {
          font: inherit; font-size: 13px; padding: 6px 8px; border-radius: 8px;
          border: 1px solid var(--divider-color);
          background: var(--card-background-color);
          color: var(--primary-text-color);
        }
        input[type=text] { flex: 1 1 160px; min-width: 120px; }
        .list { max-height: 260px; overflow: auto; margin-top: 8px; }
        .item-row {
          display: flex; align-items: center; gap: 8px; padding: 4px 0;
          font-size: 13px;
        }
        .item-row .eid { color: var(--secondary-text-color); font-size: 11px; }
        .actions { display: flex; gap: 8px; margin-top: 10px; flex-wrap: wrap; }
        button.primary, button.plain {
          font: inherit; font-size: 13px; padding: 7px 12px; border-radius: 8px;
          cursor: pointer; border: 1px solid var(--divider-color);
          background: none; color: var(--primary-text-color);
        }
        button.primary {
          background: var(--primary-color); border-color: var(--primary-color);
          color: var(--text-primary-color, #fff);
        }
        .grid {
          display: grid;
          grid-template-columns: repeat(${this._config.columns}, minmax(0, 1fr));
          gap: 10px;
        }
        .event {
          background: var(--secondary-background-color);
          border-radius: 10px; overflow: hidden; cursor: pointer;
        }
        .shot {
          display: block; width: 100%; aspect-ratio: 4 / 3; object-fit: cover;
          background: var(--disabled-color, #000);
        }
        .shot-missing {
          display: flex; align-items: center; justify-content: center;
          aspect-ratio: 4 / 3; color: var(--secondary-text-color); font-size: 12px;
        }
        .meta { padding: 6px 8px 8px; }
        .class { font-size: 13px; font-weight: 500; }
        .when, .camera { font-size: 11px; color: var(--secondary-text-color); }
        .camera { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
        .empty {
          padding: 18px; text-align: center; font-size: 13px;
          color: var(--secondary-text-color);
        }
        .warn { font-size: 12px; color: var(--warning-color, #c77); margin-top: 6px; }
        @media (max-width: 600px) {
          .grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
        }
      </style>
      <ha-card>
        <div class="head">
          <div class="title">${this._esc(this._config.title)}</div>
          <div class="sub">${this._armedLabel()}</div>
        </div>
        ${this._config.show_modes ? this._renderModes() : ""}
        ${this._config.show_sensors ? this._renderSensors() : ""}
        ${this._config.show_events ? this._renderEvents() : ""}
      </ha-card>
    `;

    this._bind();
  }

  /**
   * Приводит выбор источника в рабочее состояние.
   *
   * Сохранённый источник мог быть удалён на сервере или ограничен списком
   * ключей — тогда сигналы датчиков отклоняются, а человек видит только
   * тишину. Поэтому подставляем первый источник без ограничений и
   * помечаем выбор несохранённым: останется нажать «Сохранить», и всё
   * заработает. Молча сохранять не будем — это изменение настройки,
   * а не косметика.
   */
  _healSource(sources) {
    if (!sources.length) return;
    const current = sources.find((s) => s.code === this._source);
    const currentOk = current && !(current.keys || []).length;
    if (currentOk) return;

    const free = sources.find((s) => !(s.keys || []).length);
    if (!free || free.code === this._source) return;

    this._source = free.code;
    this._dirty = true;
    this._sourceHealed = true;
  }

  _armedLabel() {
    const count = (this._security?.armed_camera_ids || []).length;
    if (!this._security?.state?.mode_code) return "";
    return count > 0 ? `камер под охраной: ${count}` : "камеры не под охраной";
  }

  _renderModes() {
    const state = this._security?.state || {};
    const modes = this._security?.modes || [];
    if (!modes.length) {
      return `<div class="section"><div class="section-title">Режим</div>
        <div class="empty">Сервер не отдал список режимов</div></div>`;
    }

    const buttons = modes
      .map((m) => {
        const current = m.code === state.mode_code;
        return `<button class="mode ${current ? "current" : ""}"
                  data-mode="${this._esc(m.code)}" ${current ? "disabled" : ""}>
                  ${this._esc(m.name || m.code)}</button>`;
      })
      .join("");

    const changed = state.changed_at
      ? `${new Date(state.changed_at).toLocaleString("ru-RU")} · ${this._esc(
          state.changed_by || "—",
        )}${state.reason ? ` · ${this._esc(state.reason)}` : ""}`
      : "";

    return `<div class="section">
      <div class="section-title">Режим охраны</div>
      <div class="modes">${buttons}</div>
      ${changed ? `<div class="state-line" style="margin-top:8px">${changed}</div>` : ""}
      ${this._security?.warning ? `<div class="warn">${this._esc(this._security.warning)}</div>` : ""}
    </div>`;
  }

  /**
   * Предупреждение о том, что выбранный источник не примет ключи датчиков.
   *
   * У источника может быть заполнен список разрешённых ключей (у реле —
   * один-два конкретных). Сигнал датчика приходит с ключом вида
   * `binary_sensor.xxx=on`, и такой источник ответит отказом. Сервер
   * пишет об этом в свой журнал, а человек видит только тишину — поэтому
   * предупреждаем заранее, прямо в карточке.
   */
  _sourceWarning() {
    const sources = this._security?.sources || [];
    const src = sources.find((s) => s.code === this._source);
    if (!src) return "";
    const keys = Array.isArray(src.keys) ? src.keys : [];
    if (!keys.length) return "";
    return `<div class="warn">Источник «${this._esc(src.name || src.code)}»
      принимает только ключи ${this._esc(keys.join(", "))} — сигналы датчиков
      будут отклонены. Выберите источник без ограничений (пустой список ключей).</div>`;
  }

  _renderSensors() {
    const sources = this._security?.sources || [];
    const selected = this._selected;

    const chips = selected.length
      ? selected
          .map(
            (id) => `<span class="chip">${this._esc(this._entityName(id))}
              <button data-remove="${this._esc(id)}" title="Убрать">✕</button></span>`,
          )
          .join("")
      : `<span class="sub">Ни один датчик не передаётся</span>`;

    const picker = this._pickOpen ? this._renderPicker() : "";

    return `<div class="section">
      <div class="section-title">Датчики в сервер</div>
      <div class="sensors-head">
        <div class="chips">${chips}</div>
      </div>
      <div class="actions">
        <button class="plain" data-act="pick">
          ${this._pickOpen ? "Скрыть список" : "Выбрать датчики"}
        </button>
        ${this._dirty ? `<button class="primary" data-act="save">Сохранить</button>` : ""}
      </div>
      ${picker}
      ${this._sourceHealed && this._dirty
        ? `<div class="warn">Источник подставлен автоматически: прежний удалён
            или принимал только свои ключи. Нажмите «Сохранить», чтобы
            передача датчиков заработала.</div>`
        : ""}
      ${this._sourceWarning()}
      <div class="sub" style="margin-top:8px">
        Сигналы срабатывают как внешние события сервера: запись клипа и правила охраны.
        ${sources.length ? "" : "Источников сигналов на сервере нет — создайте их в разделе «Охрана»."}
      </div>
    </div>`;
  }

  _renderPicker() {
    const sources = this._security?.sources || [];
    const options = sources
      .map((s) => {
        const keys = Array.isArray(s.keys) ? s.keys : [];
        const mark = keys.length ? " — только свои ключи" : "";
        return `<option value="${this._esc(s.code)}" ${
          s.code === this._source ? "selected" : ""
        }>${this._esc(s.name || s.code)}${mark}</option>`;
      })
      .join("");

    const rows = this._entityList()
      .map((id) => {
        const on = this._selected.includes(id);
        return `<label class="item-row">
          <input type="checkbox" data-entity="${this._esc(id)}" ${on ? "checked" : ""}>
          <span>${this._esc(this._entityName(id))}</span>
          <span class="eid">${this._esc(id)}</span>
        </label>`;
      })
      .join("");

    return `<div class="picker">
      <div class="row">
        <span class="sub">Источник</span>
        <select id="source">
          <option value="">— не выбран —</option>
          ${options}
        </select>
      </div>
      <div class="row" style="margin-top:8px">
        <input type="text" id="filter" placeholder="Поиск датчика по имени или id"
               value="${this._esc(this._filter)}">
      </div>
      <div class="list">${rows || `<div class="empty">Ничего не найдено</div>`}</div>
    </div>`;
  }

  _entityList() {
    const states = this._hass?.states || {};
    const filter = this._filter.trim().toLowerCase();

    const items = [];
    for (const id of Object.keys(states)) {
      const domain = id.split(".")[0];
      if (!FORWARDABLE_DOMAINS.includes(domain)) continue;
      const state = states[id];
      const name = state.attributes?.friendly_name || id;
      if (filter && !id.toLowerCase().includes(filter) && !String(name).toLowerCase().includes(filter)) {
        continue;
      }
      items.push(id);
    }
    items.sort((a, b) => this._entityName(a).localeCompare(this._entityName(b), "ru"));

    // Выбранные показываем всегда, даже если они не попали в поиск:
    // иначе снять выбор можно было бы только через список, куда они
    // не входят.
    const rest = items.filter((id) => !this._selected.includes(id)).slice(0, MAX_ENTITY_ROWS);
    return [...this._selected, ...rest];
  }

  _renderEvents() {
    const events = this._events;
    const cards = events.map((ev) => this._renderEvent(ev)).join("");
    const empty = events.length
      ? ""
      : `<div class="empty">За последние ${this._config.hours} ч событий не было</div>`;

    return `<div class="section">
      <div class="section-title">События</div>
      <div class="grid">${cards}</div>
      ${empty}
    </div>`;
  }

  _renderEvent(ev) {
    const snapshot = ev.snapshot || "";
    const image = snapshot
      ? `<img class="shot" src="${this._esc(snapshot)}" loading="lazy" alt="">`
      : `<div class="shot-missing">нет кадра</div>`;
    const label = ev.class_label || ev.object_class || "событие";
    const title =
      ev.matched_name && ev.match_type !== "unknown"
        ? `${label}: ${ev.matched_name}`
        : label;

    return `<div class="event" data-snapshot="${this._esc(snapshot)}">
      ${image}
      <div class="meta">
        <div class="class">${this._esc(title)}</div>
        <div class="when">${this._when(ev.timestamp)}</div>
        <div class="camera">${this._esc(ev.camera_name || "")}</div>
      </div>
    </div>`;
  }

  _bind() {
    const root = this.shadowRoot;

    root.querySelectorAll("button[data-mode]").forEach((node) => {
      node.addEventListener("click", () => this._setMode(node.getAttribute("data-mode")));
    });

    root.querySelectorAll("button[data-remove]").forEach((node) => {
      node.addEventListener("click", () => this._toggleEntity(node.getAttribute("data-remove")));
    });

    const pick = root.querySelector('button[data-act="pick"]');
    if (pick) {
      pick.addEventListener("click", () => {
        this._pickOpen = !this._pickOpen;
        this._lastKey = null;
        this._render();
      });
    }

    const save = root.querySelector('button[data-act="save"]');
    if (save) {
      save.addEventListener("click", () => this._saveSensors());
    }

    const filter = root.getElementById("filter");
    if (filter) {
      filter.addEventListener("input", (e) => {
        this._filter = e.target.value;
        // Список перерисовывается целиком, поэтому фокус и позицию
        // курсора возвращаем вручную — иначе ввод обрывался бы на
        // первой букве.
        const pos = e.target.value.length;
        this._lastKey = null;
        this._render();
        const again = this.shadowRoot.getElementById("filter");
        if (again) {
          again.focus();
          again.setSelectionRange(pos, pos);
        }
      });
    }

    const source = root.getElementById("source");
    if (source) {
      source.addEventListener("change", (e) => {
        this._source = e.target.value;
        this._dirty = true;
        this._lastKey = null;
        this._render();
      });
    }

    root.querySelectorAll("input[data-entity]").forEach((node) => {
      node.addEventListener("change", () => this._toggleEntity(node.getAttribute("data-entity")));
    });

    root.querySelectorAll(".event").forEach((node) => {
      node.addEventListener("click", () => {
        const url = node.getAttribute("data-snapshot");
        if (url) window.open(url, "_blank");
      });
    });
  }

  _entityName(entityId) {
    const state = this._hass?.states?.[entityId];
    return state?.attributes?.friendly_name || entityId;
  }

  _when(timestamp) {
    const ts = Date.parse(timestamp || "");
    if (Number.isNaN(ts)) return "";
    const seconds = Math.max(0, Math.round((Date.now() - ts) / 1000));
    if (seconds < 60) return "только что";
    const minutes = Math.round(seconds / 60);
    if (minutes < 60) return `${minutes} мин назад`;
    const hours = Math.round(minutes / 60);
    if (hours < 24) return `${hours} ч назад`;
    return new Date(ts).toLocaleString("ru-RU", {
      day: "2-digit",
      month: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
    });
  }

  _esc(value) {
    return String(value == null ? "" : value).replace(/[&<>"']/g, (ch) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    })[ch]);
  }

  getCardSize() {
    return 7;
  }

  static getStubConfig() {
    return { title: "Охрана", columns: 3, hours: 24, limit: 12 };
  }
}

customElements.define("openipc-nvr-security", OpenIpcNvrSecurityCard);

window.customCards = window.customCards || [];
window.customCards.push({
  type: "openipc-nvr-security",
  name: "OpenIPC NVR — охрана",
  description: "Режим охраны, передача датчиков в сервер и лента событий с кадрами",
  preview: false,
});

console.info(
  "%c OPENIPC-NVR-SECURITY %c карточка охраны загружена ",
  "color:#fff;background:#03a9f4",
  "color:#03a9f4;background:#fff",
);
