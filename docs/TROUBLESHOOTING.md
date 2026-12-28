# Диагностика проблем

Разбор типовых ситуаций, с которыми пришлось столкнуться при разработке.

---

## Камеры показываются offline

**Симптом:** в интерфейсе все камеры серые, хотя они работают.

**Причина:** поле `status` в базе обновляется фоновым сервисом
`CameraStatusMonitor`. Раз в 15 секунд он проверяет TCP-порт `554` самой
камеры: go2rtc — ленивый медиасервер и подключается к камере только
тогда, когда её смотрят, поэтому готовности потока он не сообщает
(см. раздел про медиасервер в docs/ARCHITECTURE.md).

**Проверка:**

```bash
# 1. Что зарегистрировано в медиасервере (сам поток, а не живость камеры)
curl -s http://localhost:1984/api/streams | jq -r 'keys[]' | sort | head

# 2. Что записано в базе
docker compose exec postgres psql -U nvr -d nvr -c \
  "SELECT name, ip, status FROM cameras ORDER BY ip;"

# 3. Логи мониторинга
docker compose logs backend | grep -i "status changed" | tail
```

Если камера отвечает по сети (`nc -z <ip> 554`), а в базе `offline` —
монитор не работает:

```bash
docker compose logs backend | grep -i "camera status monitor"
```

**Частая причина:** имя потока в медиасервере не совпадает с `id` камеры.
Проверьте:

```bash
curl -s http://localhost:1984/api/streams | jq -r 'keys[]' | sort
docker compose exec -T postgres psql -U nvr -d nvr -tAc "SELECT id FROM cameras;" | sort
```

Списки должны совпадать. Проверка того же изнутри сервера:

```bash
python3 scripts/check_go2rtc_streams.py
```

---

## Видео не играет, в консоли 401 или 503

**Симптом:** плеер показывает «Нет сигнала», в логах ошибки авторизации.

**Проверка по шагам:**

```bash
CID=<id камеры>
TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"admin123"}' | jq -r .token)

# 1. Плейлист основного потока
curl -s "http://localhost:8080/api/v1/cameras/$CID/hls/index.m3u8?token=$TOKEN" | head

# 2. Плейлист субпотока
curl -s "http://localhost:8080/api/v1/cameras/$CID/hls/sub/index.m3u8?token=$TOKEN" | head

# 3. Скачивание сегмента (подставьте имя из плейлиста)
curl -s -o /dev/null -w "%{http_code}\n" \
  "http://localhost:8080/api/v1/cameras/$CID/hls/<имя-сегмента>?token=$TOKEN"
```

**Расшифровка кодов:**

| Код | Значение | Действие |
|---|---|---|
| 401 | Токен не передан или истёк | Получите новый токен |
| 503 | Поток неактивен | Проверьте путь в медиасервере |
| 504 | Камера не отдаёт видео | Проверьте камеру напрямую по RTSP |
| 404 | Путь или сегмент не найден | Камера удалена или путь не создан |

**Проверка камеры напрямую:**

```bash
ffprobe -v error -rtsp_transport tcp -timeout 5000000 \
  -i "rtsp://root:ПАРОЛЬ@192.168.1.10/stream=0" \
  -show_entries stream=codec_name,width,height -of csv=p=0
```

Если здесь ошибка — проблема на стороне камеры, не сервера.

---

## Камера не отдаёт поток: расшифровка ошибок ffprobe

| Сообщение | Значение | Решение |
|---|---|---|
| `401 Invalid credentials` | Неверный логин или пароль | Проверьте учётные данные камеры |
| `Connection refused` | Служба RTSP не отвечает | Проверьте питание камеры, перезагрузите |
| `Connection timed out` | Камера недоступна по сети | Проверьте кабель, адрес, VLAN |
| `No route to host` | Камера отключена физически | Проверьте питание и подключение |
| `method DESCRIBE failed` | Ошибка протокола | Проверьте путь потока (`stream=0`) |
| `method SETUP failed: 453 Live memory budget is full` | У камеры кончилась память на буфер TCP-сессии RTSP | Переключите транспорт на UDP: `RTSP_TRANSPORT=udp` в `.env`, затем `docker compose up -d backend` |

### `453 Live memory budget is full` — камера не пускает по TCP

Камера держит на каждую **TCP**-сессию RTSP буфер на переотправку потерянных
пакетов. У моделей с малым объёмом памяти (например GK7205: 27 МБ на
2560x1440@30) бюджет кончается уже на третьем-четвёртом подключении: новая
сессия получает `453`, go2rtc пишет `can't get track error="wrong response on
SETUP"`, а в интерфейсе карточка висит на «Загрузка». На других камерах того
же парка это же проявляется как «поток думает по несколько секунд».

Проверьте, откуда взялось подключение, и переключите транспорт на UDP — по
нему бюджет сессии на порядок меньше:

```bash
# что отвечает камера по TCP и по UDP
ffprobe -v error -rtsp_transport tcp -i "rtsp://root:ПАРОЛЬ@192.168.1.117:554/stream=1" -show_entries stream=codec_name -of csv=p=0
ffprobe -v error -rtsp_transport udp -i "rtsp://root:ПАРОЛЬ@192.168.1.117:554/stream=1" -show_entries stream=codec_name -of csv=p=0

# переключить весь парк на UDP
sed -i 's/^RTSP_TRANSPORT=.*/RTSP_TRANSPORT=udp/' .env   # или добавить строку
docker compose up -d backend
```

Транспорт подставляется в адрес источника при регистрации потока в go2rtc
(`#transport=udp`) и действует на все камеры. Если на UDP картинка начнёт
рассыпаться (обычно в Wi-Fi), верните `RTSP_TRANSPORT=tcp`.

**Важно:** у камер могут быть **разные** учётные данные, даже одной модели.
Перебор для поиска рабочих (подставьте свои значения):

```bash
IP=192.168.1.10
for CRED in "root:ПАРОЛЬ1" "admin:ПАРОЛЬ2" "admin:12345" "admin:admin"; do
  U="${CRED%%:*}"; P="${CRED##*:}"
  printf "%-22s " "$CRED"
  timeout 8 ffprobe -v error -rtsp_transport tcp \
    -i "rtsp://$U:$P@$IP/stream=0" \
    -select_streams v:0 -show_entries stream=codec_name,width,height \
    -of csv=p=0 2>&1 | head -1
done
```

### Одна камера перестала попадать в архив (нет клипов событий)

Признак: события и детекции по камере идут, другие камеры пишут, а по этой
в архиве пусто. В журнале бэкенда каждые пять минут:

```
WRN поток камеры нечитаем — запись приостановлена на 5 минут camera_id=…
```

Значит камера не отдаёт поток, и пребуферу не из чего собирать клип. Проверить:

```bash
# 1. Открывается ли поток вообще (по очереди по TCP и по UDP)
ffprobe -v error -rtsp_transport tcp -i "rtsp://root:ПАРОЛЬ@192.168.1.117/stream=1" \
  -show_entries stream=codec_name,width,height -of csv=p=0
ffprobe -v error -rtsp_transport udp -i "rtsp://root:ПАРОЛЬ@192.168.1.117/stream=1" \
  -show_entries stream=codec_name,width,height -of csv=p=0

# 2. Есть ли сегменты пребуфера (появляются каждые несколько секунд)
docker compose exec backend ls -t /nvr/video/buffer/<id-камеры> | head -1
```

Если `453 Live memory budget is full` — у камеры кончилась память на
TCP-сессии (у 192.168.1.117 всего 29 МБ ОЗУ). Порядок действий: перевести
парк на UDP (`RTSP_TRANSPORT=udp` в `.env`, затем `docker compose up -d
--force-recreate backend` и перезапуск go2rtc — пути потоков живут в его
памяти), перезагрузить саму камеру, если сессии уже висят (`POST
/api/v1/cameras/{id}/restart`), и уменьшить буфер камеры (`system.buffer`),
если памяти совсем мало. После этого в `/nvr/video/buffer/<id>` снова
появляются `seg_*.mp4`, и клипы собираются.

Обратите внимание: значение `RTSP_TRANSPORT`, экспортированное в оболочке,
перекрывает `.env`. Если после правки `.env` сервис всё равно стартует с
`tcp` — проверьте `echo $RTSP_TRANSPORT` и `docker compose config | grep
RTSP_TRANSPORT`.

---

### Запись включена постоянно, а в архиве только метки событий

Симптом: у камеры режим записи «всегда» (`record_mode = always`), события
и метки в архиве есть, а самого видео нет. В журнале бэкенда каждые
15 секунд повторяется пара строк:

```
INF непрерывная запись в архив запущена camera_id=7e7ed042 chunk_sec=300
WRN фрагмент непрерывной записи не закрывается — перезапускаю архиватор age=123579395 camera_id=7e7ed042
INF непрерывная запись в архив остановлена camera_id=7e7ed042
```

Причина: после обрыва потока или перезапуска бэкенда в каталоге архива
остаётся фрагмент прошлого запуска, а проверка «не закрывается» принимает
его за текущий. Новый ffmpeg гасится через доли секунды после старта, а сам
файл так и не забирается — запись камеры блокируется навсегда.

Проверить и увидеть, какой именно файл мешает:

```bash
docker compose exec backend sh -c \
  'ls -la --full-time /nvr/video/buffer/archive/<id-камеры>/'
```

Исправлено 28.12.2026: остатки прошлого запуска забираются в архив до
старта новой записи (и битые удаляются). Если на стенде стоит старая сборка,
обновление бэкенда снимает блокировку само — вручную удалять файл не нужно.

Если же каталог архива пуст, а фрагменты не появляются — смотреть
`WRN поток камеры нечитаем` и предыдущий раздел.

---

## Номер машины не распознаётся, хотя виден на кадре

Симптом: в журнале событие `car` без `plate_text`, в логе детектора нет
ошибок, на снимке номер читается глазом.

Проверка — прогнать модель поиска номера на реальном кадре события из
контейнера детектора:

```bash
sg docker -c 'docker compose exec -T ai-detector python3 -c "
import sys, cv2; sys.path.insert(0, \"/app\")
from recognition import PlateRecognizer
from plate_format import PlateFormat
img = cv2.imread(\"/tmp/car.jpg\")
rec = PlateRecognizer(region=\"ru\", device=\"cuda\")
fmt = PlateFormat(min_length=8, max_length=12, pattern=\"\")
print(rec.detect(img, [], fmt))
"'
```

Если список пуст — модель не находит область номера. Движок по
умолчанию — OpenVINO IR (`yolox_multi`): вход фиксирован 512×512, рамки
масштабируются под весь кадр, `PLATE_DETECT_IMGSZ` тут ни при чём; пока
пара файлов (xml + bin) не скачана, работает морфология. Порог
уверенности — `AI_PLATE_MODEL_CONF` (пустая переменная оставляет
кодовый дефолт движка). `AI_PLATE_MODEL_URL` для IR — базовый URL
каталога релиза (…/releases/download/plate-yolox-multi), к нему
дописываются имена файлов; прямая ссылка на чекпоинт здесь не работает.
Заданная `AI_PLATE_MODEL_SHA256` сверяется и с уже лежащими файлами
(несовпавший перекачивается), карта обязана покрывать оба файла —
`yolox_multi.xml` и `yolox_multi.bin`.

Явный откат на YOLOv8 — `.pt` в `AI_PLATE_DETECTOR_MODEL` вместе с URL
и хешами того мира: `AI_PLATE_MODEL_URL` — прямая ссылка на чекпоинт
(например, `https://huggingface.co/Koushim/yolov8-license-plate-detection/resolve/main/best.pt`),
а `AI_PLATE_MODEL_SHA256` надо очистить — пара хешей IR здесь только
мешает. На холодной установке одного `.pt`-пути мало: композ всегда
подставляет обе переменные, и оставшийся URL релиза IR оставит номера
на морфологии. У `.pt` проверяют `PLATE_DETECT_IMGSZ` (по
умолчанию 1280) и размер кадра, который приходит в конвейер номеров —
при 640 Ultralytics сжимает кадр так, что номер превращается в 20 px
и модель его не видит.

Ещё две вещи, которые стоит исключить:

* **Кадр слишком мелкий.** Конвейер номеров берёт кадры из основного потока
  (`AI_PLATE_SOURCE=main`) и сжимает зону до `AI_PLATE_WIDTH_MAIN`. В
  субпотоке 800×448 номер занимает ~17 px — OCR читать нечего;
* **Зона номеров.** Если `plate_zone` задана, номера читаются только по ней,
  и машина вне зоны не распознаётся вовсе.

Если область находится, а текст неверный — виноват OCR. Движок по
умолчанию — `ocr3` (OpenVINO); вернуть прежний cct —
переменной `AI_PLATE_OCR_ENGINE=fast-plate-ocr`, его модель выбирается
`AI_PLATE_OCR_MODEL`:

| модель | вход | на российских номерах |
|---|---|---|
| `cct-xs-v2-global-model` | цветной | лучший результат: 3 кадра из 4 точно, уверенность 0.94–1.00 |
| `european-plates-mobile-vit-v2-model` | серый | теряет букву «Т»: `K136K112` вместо `К136ТК147` |
| `global-plates-mobile-vit-v2-model` | серый | `K136K117` — путает конец номера |

Проверить модель на своих кадрах можно так (из контейнера детектора):

```bash
sg docker -c 'docker compose exec -T ai-detector python3 -c "
import sys, cv2; sys.path.insert(0, \"/app\")
from recognition import PlateRecognizer
from plate_format import PlateFormat
img = cv2.imread(\"/tmp/car.jpg\")
rec = PlateRecognizer(region=\"ru\", device=\"cuda\")
fmt = PlateFormat(min_length=8, max_length=12, pattern=\"\")
print([(p.text, round(float(p.confidence), 2)) for p in rec.detect(img, [], fmt)])
"'
```

Модели `cct-*` ждут цветной кадр, `*-mobile-vit-*` — серый; формат входа
берётся из конфигурации модели, подставлять его руками не нужно.

Движком OCR по умолчанию стал `ocr3`: на корпусе 600 кадров он
читает 86% номеров против 63.5% у cct; главный разрыв — камеры с
трёхзначным регионом (116, 154, 190): cct-* почти не читает девятый
символ (27% верных прочтений против 83% у OCR3), а усечённый номер
проходит проверку формата. Файлы движка
(`saved_model.xml`, `saved_model.bin`, `patterns_data.json`) в образ
не входят: первый старт скачивает их из релиза
OpenIPC/models. Свои файлы или другой источник — том `plate_models`
(`/app/models/ocr3/`) или `AI_PLATE_OCR3_MODEL_URL` (базовый каталог
с этими тремя файлами, имена фиксированы). Закачка идёт во временный
файл и под рабочее имя попадает после сверки sha256
(`AI_PLATE_OCR3_SHA256`); оборванная закачка не оставляет битых
файлов, недоступный источник повторяется с растущей паузой. Свои
веса или другой источник — замените хеши этой переменной или
очистите её: без хешей проверка не делается. Пока файлов нет,
контейнер работает: номера читаются запасным tesseract.

Марка и модель машины в событии о номере — переменной
`AI_PLATE_VEHICLE_MAKE=mm2`: по рамке машины, которую детектор
номеров и так ищет на крупных кадрах, модель считает марку, модель,
тип кузова, цвет, ракурс (Front/Rear — машина видна спереди или
сзади), направление движения в градусах и год выпуска интервалом.
Порог уверенности `AI_PLATE_MM2_THRESHOLD` (по умолчанию 0.5)
относится только к марке/модели/типу кузова; цвет, ракурс,
направление и год публикуются всегда, с сырыми оценками
(`color_confidence`, `orientation_confidence`, `direction_confidence`,
`year_confidence`), отбирать их по уверенности достаётся читателю
метаданных. Год и направление — предварительные оценки. Атрибутика
необязательна: без файлов движка, при сбое или слабой уверенности
событие уходит как обычно, без полей машины в метаданных. Файлы
движка (`saved_model.xml`, `saved_model.bin`, `model_ids.json`) в
образ не входят: первый старт после включения скачивает их из релиза
OpenIPC/models. Свои файлы или другой источник — том `plate_models`
(`/app/models/mm2/`) или `AI_PLATE_MM2_MODEL_URL`; закачка идёт во
временный файл и под рабочее имя попадает после сверки sha256
(`AI_PLATE_MM2_SHA256`).

Атрибутика появляется не на всякой камере: движок читает её по
рамкам машин, а тот — только на широких кадрах (от 1200 px,
`PLATE_VEHICLE_MIN_WIDTH`). Значит, детекция должна идти по
основному потоку (`AI_DETECT_SOURCE=main`; субпоток по умолчанию
704 px — поиск машин там не стартует), и у камеры не должно быть
зоны номеров: с зоной полный кадр не сканируется вовсе, а кадры
зоны приходят уже вырезанными и без атрибутики по построению —
рамка машины обрезалась бы границей зоны. Мелкие кадры без машин
(субпоток, кадры объектов) просто не дают рамке набрать размер.

---

## HLS-муксер падает

**Симптом:** в логах медиасервера:

```
ERR [HLS] [muxer ...] muxer instance crashed:
    muxer error: unable to extract DTS: too many reordered frames (13)
WAR [path ...] [RTSP source] 16 RTP packets lost
```

**Причина:** поток высокого разрешения (4K) шёл по UDP, пакеты терялись,
и декодер не мог собрать кадр. Строка про `i/o timeout`, наоборот, обычно
безобидна: так go2rtc прощается с камерой, когда зритель закрыл плеер.

**Решение:** go2rtc читает RTSP-источники по TCP сам, отдельной настройки
в потоке не нужно. Убедиться, что UDP-сессий к камерам нет:

```bash
ss -un | grep ':554'                      # пусто — значит идёт TCP
ss -tn state established | grep ':554'
```

**Счётчик ошибок потока:**

```bash
docker compose logs go2rtc --since 5m | grep -c "error="
```

---

## Снапшоты не отображаются

**Симптом:** вместо превью пустые области.

**Проверка:**

```bash
CID=<id камеры>
TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"admin123"}' | jq -r .token)

curl -s -o /tmp/snap.jpg -w "HTTP %{http_code} size=%{size_download}\n" \
  "http://localhost:8080/api/v1/cameras/$CID/snapshot?jwt=$TOKEN"
file /tmp/snap.jpg        # ожидается JPEG image data
```

**Если 503 и в логах камеры `JPEG encoder is not running`:**

Это особенность OpenIPC: при двух активных H.264-потоках все аппаратные
скейлеры SoC заняты, и камера не может отдать JPEG. Бэкенд автоматически
извлекает кадр из HLS-потока через `ffmpeg`.

Проверьте, что `ffmpeg` доступен в контейнере:

```bash
docker compose exec backend which ffmpeg
```

Если его нет — пересоберите образ:

```bash
docker compose build backend && docker compose up -d backend
```

---

## Субпоток не работает, а основной работает

**Симптом:** основной поток играет, при переключении на субпоток — ошибка.

**Проверка пути:**

```bash
# Правильно
curl -s "http://localhost:8080/api/v1/cameras/$CID/hls/sub/index.m3u8?token=$TOKEN" | head
```

Признак субпотока передаётся **в пути** (`/hls/sub/`), а не в query.
Ссылка вида `?stream=sub` поддерживается только для совместимости.

**Проверьте, что субпоток настроен и доступен:**

```bash
docker compose exec -T postgres psql -U nvr -d nvr -c \
  "SELECT name, main_stream, sub_stream FROM cameras WHERE id='$CID';"

# есть ли поток субпотока в медиасервере (готовности go2rtc не сообщает)
curl -s "http://localhost:1984/api/streams?src=${CID}_sub" | jq 'keys'
```

Если поток субпотока пуст — камера не отдаёт дополнительный поток.
Проверьте:

```bash
ffprobe -v error -rtsp_transport tcp -timeout 5000000 \
  -i "rtsp://root:ПАРОЛЬ@192.168.1.10/stream=1" \
  -show_entries stream=codec_name,width,height -of csv=p=0
```

---

## Карточка камеры подключается к потоку долго (10–25 секунд)

**Симптом:** карточка камеры открывается, статус «подключение…» держится
десятки секунд, потом картинка появляется и играет нормально. В сетке и в
архиве та же камера ведёт себя так же. В журнале go2rtc ошибок нет.

**Причина — интервал ключевых кадров (GOP) на камере.** Чтобы показать
первый кадр, и WebRTC, и MSE ждут IDR-кадр: с середины GOP декодер начать
не может. Если камера вставляет ключевой кадр раз в 25 секунд, ожидание
будет до 25 секунд — ровно столько, сколько ждёт и оператор.

**Проверка.** Измерить интервал ключевых кадров прямо с камеры:

```bash
# счётчик секунд между кадрами type:I в выводе showinfo
docker compose exec -T ai-detector ffmpeg -v info -rtsp_transport tcp \
  -i "rtsp://root:ПАРОЛЬ@192.168.1.10/stream=0" -t 12 -vf showinfo -an -f null - 2>&1 \
  | grep -c "type:I"
```

Один-два ключевых кадра за 12 секунд — это и есть причина. Норма — кадр
раз в секунду.

Полезный контрольный замер: сколько времени go2rtc тратит на первый кадр
(это же время видит и браузер):

```bash
curl -s -o /dev/null -w "%{time_total}\n" \
  "http://127.0.0.1:1984/api/frame.jpeg?src=$CID"
```

**Исправление — на камере, значение 1.** У Majestic `gopSize` задаётся **в
секундах**, а не в кадрах:

```bash
curl -s -u root:ПАРОЛЬ -X POST -H 'Content-Type: application/json' \
  -d '{"video0":{"gopSize":"1"}}' http://192.168.1.10/api/v1/config

# проверить, что записалось
curl -s -u root:ПАРОЛЬ http://192.168.1.10/api/v1/config.json \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["video0"]["gopSize"])'
```

То же самое делает профиль «Улица, номера» (см. `image_profile.go`):
раньше он писал `25` и тем самым сам создавал эту проблему.

**Что было на парке 2026-12-12:** у камер 192.168.1.117 («забор»),
192.168.1.106 («на гараже») и 192.168.1.121 («кухня») стояло `gopSize=25`,
у 192.168.1.75 — `20`. После записи `1` время до первого кадра в карточке
упало с 14–24 с до 0,7–1,1 с.

**На что ещё влияет большой GOP:**

- Восстановление после потери пакета: артефакты на экране держатся до
  следующего ключевого кадра.
- Перемотка в архиве: точность перехода — тоже один GOP.
- Распознавание номеров: номер виден несколько кадров, и при редком
  ключевом кадре он попадает в межкадровую разницу и расплывается.

**Отдельный, более короткий этап ожидания в плеере.** Если браузер не
получил кадры по WebRTC за 3 секунды (`WEBRTC_VIDEO_TIMEOUT_MS` в
`LivePlayer.tsx`), плеер переключается на MSE. Эти 3 секунды — не
причина «долгого подключения», их видно только тогда, когда UDP до
медиасервера закрыт. При большом GOP к ним прибавляется ожидание
ключевого кадра на обоих транспортах.

---

## PTZ не работает

**Проверка поддержки ONVIF:**

```bash
IP=192.168.1.8
curl -s -u root:ПАРОЛЬ "http://$IP/onvif/device_service" \
  -H 'Content-Type: application/soap+xml; action="http://www.onvif.org/ver10/device/wsdl/GetCapabilities"' \
  -d '<?xml version="1.0"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><GetCapabilities xmlns="http://www.onvif.org/ver10/device/wsdl"><Category>All</Category></GetCapabilities></s:Body></s:Envelope>' \
  | grep -o '<tt:XAddr>[^<]*ptz[^<]*</tt:XAddr>'
```

Если адрес PTZ есть — камера поддерживается.

**Через API:**

```bash
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8080/api/v1/cameras/$CID/ptz/status" | jq
```

`supports_ptz: false` означает, что ONVIF-сервис не ответил: проверьте
учётные данные и включён ли флаг `ptz` у камеры в интерфейсе.

---

## Команды SSH не выполняются

**Симптом:** кнопки «Перезапустить стример» и «Перезагрузить камеру»
возвращают ошибку.

**Проверка из контейнера:**

```bash
docker compose exec backend sh -c \
  'sshpass -p "ПАРОЛЬ" ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null root@192.168.1.8 "echo OK"'
```

**Если `sshpass: not found`** — пересоберите образ:

```bash
docker compose build backend && docker compose up -d backend
```

**Если `Permission denied`** — неверные учётные данные. Камеры OpenIPC
используют те же логин и пароль, что и для RTSP.

**Если камера не OpenIPC** — команда `/etc/init.d/S95majestic` может
отсутствовать. Проверьте:

```bash
docker compose exec backend ssh ... root@IP "ls /etc/init.d/ | grep -i maj"
```

---

## Камера не обновляется: «cannot turn into the split one»

**Симптом:** `sysupgrade -r` (или кнопка обновления в веб-интерфейсе
камеры) скачивает образ, распаковывает его и завершается без записи:

```
The bootloader passes the kernel a flash layout this upgrade cannot turn into
the split one
(mtdparts=NOR_FLASH:256k(boot),64k(env),2048k(kernel),${rootmtd}(rootfs),-(rootfs_data)).
The new kernel would look for its root in the old place and not boot.
Nothing was written. Aborting.
```

**Причина:** в U-Boot раздел `rootfs` задан переменной (`rootmtd=8192k`), то
есть строка `bootargs` содержит `${rootmtd}`, а не число. Загрузчик такую
переменную разворачивает сам (в `/proc/cmdline` видно уже подставленное
`8192k(rootfs)`), а обновлятор читает `fw_printenv bootargs` — и не может
проверить, что после смены схемы разметки (новые прошивки используют единый
раздел `firmware`) ядро найдёт свой root. Он отказывается писать, чтобы не
оставить камеру без загрузки. Сообщение «Nothing was written» означает, что
флеш не тронут: камера работает как раньше.

**Проверка:**

```bash
ssh root@КАМЕРА 'fw_printenv bootargs'
# mtdparts=...2048k(kernel),${rootmtd}(rootfs),-(rootfs_data)   ← переменная
ssh root@КАМЕРА 'cat /proc/cmdline'
# mtdparts=...2048k(kernel),8192k(rootfs),-(rootfs_data)        ← уже значение
```

**Лечение:** заменить переменную на то же самое значение. Ничего, кроме
записи в env, не меняется — U-Boot и раньше подставлял ровно это число:

```bash
ssh root@КАМЕРА "fw_setenv bootargs 'console=ttyS0,115200 panic=20 root=/dev/mtdblock3 init=/init mtdparts=NOR_FLASH:256k(boot),64k(env),2048k(kernel),8192k(rootfs),-(rootfs_data) LX_MEM=\${memlx} mma_heap=mma_heap_name0,miu=0,sz=\${memsz} cma=2M'"
ssh root@КАМЕРА 'fw_printenv bootargs'
```

После этого обновление проходит штатно, и прошивка сама переводит разметку
на `...-(firmware)`: ядро, rootfs и настройки живут внутри одного раздела
(на NOR 16 МБ это 15.7 МБ вместо прежних 2 МБ + 8 МБ + 5.7 МБ). Настройки
переносятся: IP, пароль и потоки остаются прежними, overlay монтируется
заново внутри раздела.

**Перед правкой** сохраните env, чтобы было к чему вернуться:

```bash
ssh root@КАМЕРА 'fw_printenv' > env_backup.txt
```

### Другие отказы обновлятора и что с ними делать

Обновлятор отказывается писать флеш, когда не может гарантировать
загрузку. Сообщение всегда заканчивается одинаково: «Nothing was
written. Aborting.» — камера остаётся рабочей на прежней прошивке.
Три встреченных случая (все на живых камерах парка):

| Сообщение | Причина | Что делать |
|---|---|---|
| `cannot turn into the split one … ${rootmtd}` | раздел задан переменной в `bootargs` | `fw_setenv bootargs` с явным числом (см. выше) |
| `fixed-slot layout, and there is no env partition to keep a copy of` | у камеры нет отдельного раздела `env` — загрузчик хранит настройки внутри раздела `boot` (`gk7205v300` без `env` в `/proc/mtd`) | обновить **через веб-интерфейс самой камеры**: он прошивает полный образ и создаёт раздел `env` — проверено на 192.168.1.12 (2.6.10.24 → 2.6.12.08, после обновления в `/proc/mtd` появились `u-boot` и `env`) |
| `Cannot unmount /mnt/mmcblk0p1: it is in use (by majestic)` | в камеру вставлена SD-карта, `majestic` её держит | остановить стример, отмонтировать карту, повторить: `/etc/init.d/S95majestic stop; umount /mnt/mmcblk0p1; sysupgrade -r` |

> **Осторожно с образами из `OpenIPC/builder`.** Для части плат
> (`gk7205v200`, плата Tiandy) обновлятор берёт образ не из `firmware`, а
> из `builder` (`openipc.gk7205v200_lite_tiandy-tc-c321n-nor-split.tgz`).
> На камере 192.168.1.5 (сенсор OS02G10) после такого обновления камера
> не поднялась: в логе есть «preparing to flash (kernel=0 rootfs=1)», но
> нет ни «Handing PID 1 over to the RAM root», ни «Writing … at 0x50000».
> Флеш при этом, скорее всего, цел — сначала передёрните питание, и только
> если камера не вернулась, восстанавливайте через UART/TFTP.

Если `bootargs` ссылается на `mtdparts`, а не на `rootmtd` (например,
`mtdparts=${mtdparts}`), править ничего не нужно: эту переменную
обновлятор разворачивает сам — проверено на `gk7205v200` и
`gk7205v300`.

**Если обновление всё равно отказывается** — посмотрите `sysupgrade -h`:
`--force_all` отключает проверки. Это последний аргумент, потому что вместе
с проверками отключается и защита от неверной разметки.

---

## Внешний RTSP-доступ не работает

**Симптом:** внешняя система не подключается к потоку
`rtsp://...:9784/cameras/0/streaming/main`.

Разбирайте по коду ответа — они означают разное.

### 401 Unauthorized

Неверные учётные данные. Проверьте переменные окружения:

```bash
docker compose config | grep -A2 EXTERNAL_RTSP
```

Значения должны совпадать у `go2rtc` (там они называются
`RTSP_EXTERNAL_USER` / `RTSP_EXTERNAL_PASS`) и `backend`. После правки
перезапустите оба:

```bash
docker compose up -d go2rtc backend
```

Проверить, что учётные данные приняты:

```bash
ffprobe -rtsp_transport tcp \
  "rtsp://viewer:viewer@localhost:9784/cameras/0/streaming/main"
```

### 404 Not Found

Две разные причины — **камера офлайн** или **неверный номер канала**.

Откройте страницу **Внешний доступ**: у офлайн-канала есть пометка
«камера не в сети». Номер канала сверяйте по таблице на той же странице —
помните про смещение на минус один: канал 1 → `cameras/0`.

Проверить, что внешние потоки зарегистрированы в медиасервере:

```bash
curl -s http://localhost:1984/api/streams | \
  python3 -c "import json,sys; [print(k) for k in json.load(sys.stdin) if k.startswith('cameras/')]"
```

Если путей нет — публикация не выполнена. Смотрите логи бэкенда:

```bash
docker compose logs backend | grep -i "внешн"
```

### Connection refused

Порт 9784 не слушается. Проверьте контейнер прокси:

```bash
docker compose ps rtsp-proxy
curl -sv telnet://localhost:9784 2>&1 | head -3
```

### Пути исчезают через 15 секунд

Монитор статуса удалял их как «висячие». Внешние адреса исключены из
очистки через `IsExternalRTSVPath` — если проблема вернулась, проверьте,
что в `camera_status_monitor.go` это исключение на месте.

```bash
docker compose logs backend | grep -i "orphan"
```

---

## Камера не отдаёт настройки

**Симптом:** вкладка «Настройки» в карточке камеры показывает ошибку.

**«камера не поддерживает управление через API»** — на камере нет
Majestic или стоит сборка без нужных эндпоинтов. Проверьте, что API
отвечает:

```bash
curl -u root:ПАРОЛЬ http://IP/api/v1/config.json | head -c 100
```

Если ответ есть — управление должно работать. Если `404` — на этой
сборке нет API, используйте SSH.

**«номер канала N уже занят»** — номер уникален. Посмотрите, какой
канал его занимает:

```bash
curl -s http://localhost:8080/api/v1/rtsp/settings -H "Authorization: Bearer $TOKEN" | \
  python3 -c "import json,sys; [print(c['number'], c['camera_name']) for c in json.load(sys.stdin)['channels']]"
```

### Настройки не применяются

Проверьте, что камера приняла запись — она может отклонить значение
и ответить `400`:

```bash
docker compose logs backend | grep -i "отклонила настройки"
```

В логе будет тело запроса — видно, какие поля ушли на камеру.

---

## Превью в списке камер не отображается

**Симптом:** плитки камер в списке остаются пустыми.

Кликните по пустой плитке и проверьте запрос в инструментах разработчика:
адрес `/api/v1/cameras/{id}/preview?w=480&jwt=...`.

**Ошибка в ответе** — прочитайте её: бэкенд объясняет причину.

```bash
curl -s "http://localhost:8080/api/v1/cameras/<ID>/preview?w=480" \
  -H "Authorization: Bearer $TOKEN" | head -c 200
```

| Сообщение | Причина |
|---|---|
| «камера занята: все RTSP-сессии используются» | Камера исчерпала лимит сессий — кто-то подключился к ней напрямую, минуя NVR |
| «камера вернула 503» | Камера не успела подготовить кадр. Обновляется само |
| «неверный логин или пароль» | Проверьте учётные данные в карточке камеры |
| «камера недоступна» | Камера не отвечает по сети |

**Запрос отменяется** (`net::ERR_ABORTED` в консоли) — сработала защита
от одновременных запросов. Проверьте, что слот очереди освобождается в
`onLoad`/`onError`, а не сразу после отправки запроса.

---

## Архив не работает

**Симптом:** ссылки на записи не открываются или пустой список.

**Проверка S3-хранилища (SeaweedFS 3.80):**

```bash
# Контейнер жив и S3 API поднялся
docker compose ps minio
docker compose logs minio | grep "S3 API"
# Порт отвечает: без ключей хранилище отдаёт 403 — значит оно живо
curl -s -o /dev/null -w "s3: %{http_code}\n" http://localhost:9000/
# Что видит сама NVR
docker compose logs backend | grep -i minio
```

Полная настройка хранилища — в [S3-STORAGE.md](S3-STORAGE.md).

**Если в логах `minio init failed`:**

- Проверьте, что контейнер запущен: `docker compose ps minio`
- Убедитесь, что в `.env` указан `MINIO_ENDPOINT=localhost:9000`
  (бэкенд в host-сети, имя `minio` не резолвится)
- Сверьте ключи: `docker exec nvr-backend-1 printenv MINIO_ACCESS_KEY` и
  `docker exec nvr-minio-1 cat /tmp/s3.json` — они должны совпадать. Если
  старые `MINIO_*` экспортированы в оболочке, они перекрывают `.env`

**Если ссылки ведут на localhost и не открываются с другого компьютера:**

Задайте внешний адрес сервера:

```bash
# В .env
MINIO_PUBLIC_ENDPOINT=192.168.1.111:9000
```

Перезапустите бэкенд. Подпись ссылок зависит от хоста, поэтому это важно.

**Если записей нет вообще:** видеозапись выключена у самой камеры. Архив
пишет бэкенд (`recorder_service.go`): он запускает ffmpeg на поток камеры
и складывает готовые отрезки в выбранное хранилище — локальный каталог или
S3. Включите запись в карточке камеры в интерфейсе.

**Записи есть, но клипов событий нет.** В журнале ищите:

```
WRN не удалось собрать клип error="concat segments: exit status 254: …"
WRN склейка без перекодирования не удалась, пересобираю с перекодированием
```

Первое сообщение теперь содержит вывод ffmpeg, а не только код возврата, —
в нём и причина (чаще всего сегменты с разными параметрами: камера
перезапустила поток). Второе означает, что клип всё равно собран: при
расхождении параметров сборка повторяется с перекодированием.

---

## События камеры не приходят: ONVIF отвечает 500

**Симптом:** в журнале парами идут строки

```
INF камерные события: подключение установлено camera="парковка" source=onvif
ERR камерные события: камера не поддерживает подписку ONVIF — события этой
    камеры будут только от детектора; повтор через 30 минут
```

**Что это значит.** Камера отдаёт возможности ONVIF (GetCapabilities) и адрес
службы событий, но на создание подписки (`CreatePullPointSubscription`)
отвечает внутренней ошибкой: голый HTTP 500 с HTML-страницей «500 Server
Error», причём и с учётными данными, и без них. Это ограничение прошивки,
а не сбой сети и не ошибка пароля.

**Проверить руками:**

```bash
curl -s -o /tmp/r.xml -w "код %{http_code}\n" \
  -H 'Content-Type: application/soap+xml; charset=utf-8' \
  --data-binary '<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><tev:CreatePullPointSubscription xmlns:tev="http://www.onvif.org/ver10/events/wsdl"/></s:Body></s:Envelope>' \
  http://АДРЕС_КАМЕРЫ/onvif/event_service
```

Код 500 с HTML вместо SOAP-конверта — тот самый случай.

**Чем это обходится.** Детекции объектов приходят от нашего детектора по
видеопотоку, поэтому события движения и распознавания не теряются. Теряются
только родные триггеры камеры (входы тревоги, открытие ворот). Если они
нужны — включите на камере HTTP-уведомления или используйте детектор.

Бэкенд повторяет подключение раз в 30 минут, а не каждые две секунды:
раньше такая камера давала в журнале строку каждые 2 секунды.

---

## Ошибка сборки: requires go >= 1.25

**Симптом:**

```
go: go.mod requires go >= 1.25.0 (running go 1.22.12; GOTOOLCHAIN=local)
```

**Причина:** модулю действительно нужен Go 1.25 — его требует
`github.com/modelcontextprotocol/go-sdk` (MCP-эндпоинт бэкенда). Это не
случайное завышение от `go get`: на Go 1.22 сам SDK отказывается собираться.

**Решение:** собирать на `golang:1.25-alpine`, как в `backend/Dockerfile` и
`scripts/check.sh`. Не понижайте версию через `go mod edit -go=1.22` — SDK всё
равно откажется, а понижение только спрячет настоящую причину.

Если после `go get` версия в `go.mod` поднялась ещё выше, обновите образ в
`backend/Dockerfile` и `scripts/check.sh` под неё, а не наоборот.

```bash
head -4 backend/go.mod   # go 1.25.0 или новее
```

---

## Сервисы не поднимаются после перезагрузки

**Проверка:**

```bash
systemctl status nvr
systemctl is-enabled nvr
docker compose ps
```

**Если служба не установлена:**

```bash
sudo ./scripts/install-service.sh
```

**Если контейнеры не перезапускаются:**

```bash
docker inspect gigacode-backend-1 --format '{{.HostConfig.RestartPolicy.Name}}'
# Ожидается: unless-stopped
```

Если политика `no` — обновите `docker-compose.yml` и примените:

```bash
docker compose up -d --force-recreate
```

---

## Кончается оперативная память, помогает только перезагрузка

Симптомы: система отвечает всё медленнее, `docker compose ps` показывает
перезапуски, в журнале ядра — `Out of memory: Killed process`. После
перезагрузки на несколько часов легчает.

**Сначала посмотреть, кого убило и почему:**

```bash
journalctl -k | grep -E "Out of memory|oom-kill" | tail -20
journalctl --since "2 days ago" | grep -c "invoked oom-killer"
```

**Главная причина — не утечка, а переподписка памяти.** Сумма `mem_limit`
всех контейнеров была больше объёма памяти хоста (8+5+4+4+1+1 ≈ 23 ГБ при
14 ГБ). Ядро при нехватке убивает не «виновника», а самый крупный процесс —
обычно `llama-server` из Ollama, — после чего часть сервисов остаётся в
рабочем, но сломанном состоянии, и «лечится» это только перезагрузкой.

Настройки хоста, которые стоит применить один раз (нужен root):

```bash
# Зонд памяти как служба: строка раз в две минуты в /var/log/nvr-memory.log
sudo /opt/nvr/scripts/install-memory-probe.sh

# vm.swappiness 60 -> 10: ядро не вытесняет рабочие страницы сервисов
sudo /opt/nvr/scripts/tune-host.sh
```

Оба пути пишем целиком: из домашнего каталога относительный
`./scripts/...` не найдётся.

Что проверять в первую очередь:

```bash
# Кто сколько занимает прямо сейчас
docker stats --no-stream

# Сумма лимитов против объёма памяти
free -g

# Что было ДО падения: зонд пишет строку раз в две минуты
sudo ./scripts/install-memory-probe.sh
tail -40 /var/log/nvr-memory.log
```

**Что сделано в коде (05.12.2026):**

* у всех контейнеров есть `mem_limit`, включая `nats` и `webui` — раньше они
  считались «со всем хостом»;
* Ollama ограничена 5 ГБ и держит **одну** модель за раз
  (`OLLAMA_MAX_LOADED_MODELS=1`), выгрузка через 10 минут простоя;
* лимиты приведены к реальному потреблению: детектор 4 ГБ (пик 2,6),
  публикатор 3 ГБ (пик 2,0), бэкенд 4 ГБ (внутри него живут ffmpeg записи).

**Если память всё равно кончается**, смотреть в журнале зонда, кто растёт:
у публикатора это обычно ffmpeg на камере с основным потоком 4К (до 700 МБ
на процесс), у детектора — всплеск на снимках событий, у Ollama — загруженная
зрительная модель (7B: 5,4 ГБ видеопамяти и ~3,7 ГБ памяти хоста).

Полезные ручки:

```bash
# Сколько моделей Ollama держит одновременно и как долго
docker compose exec ollama ollama ps
# В .env: OLLAMA_MAX_LOADED_MODELS=1, OLLAMA_KEEP_ALIVE=10m

# Ограничить разрешение кадров детекции (меньше памяти у ffmpeg)
# В .env: FRAME_WIDTH=960 (0 — без изменения размера)
```

---

## Общие команды диагностики

```bash
# Состояние всех сервисов
./scripts/nvr.sh status

# Логи конкретного сервиса
docker compose logs -f backend
docker compose logs --since 5m go2rtc | grep -i error

# Потоки медиасервера: источник и число потребителей
python3 scripts/check_go2rtc_streams.py

# Сводка по API
curl -s -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/v1/stats | jq

# Проверка БД
docker compose exec postgres psql -U nvr -d nvr -c "\dt"
docker compose exec postgres psql -U nvr -d nvr -c "SELECT * FROM schema_migrations;"
```

Проверка ресурсов:

```bash
docker stats --no-stream
df -h
nvidia-smi          # если используется GPU
```

## Домофония не работает: Asterisk не подключается к базе

**Симптом.** Панели и приложения не регистрируются, в интерфейсе нет линий,
звонки не проходят. В журнале Asterisk повторяется:

```
ERROR: res_config_pgsql.c:1636 pgsql_reconnect: PostgreSQL RealTime:
       Failed to connect database nvr on 127.0.0.1:
```

Причина в сообщении **не видна**: драйвер подставляет в него
`PQresultErrorMessage(NULL)` вместо настоящей ошибки, поэтому строка
обрывается после двоеточия.

**Проверка по шагам.**

```bash
# 1. Что драйвер думает о подключении (покажет хост, порт и пользователя)
docker exec nvr-asterisk-1 asterisk -rx "realtime show pgsql status"

# 2. Тот же путь подключения, что у Asterisk: через опубликованный порт базы
PW=$(sudo grep '^DB_PASSWORD=' /opt/nvr/.env | cut -d= -f2)
docker run --rm --network host -e PGPASSWORD="$PW" postgres:16-alpine \
  psql -h 127.0.0.1 -p 5434 -U nvr -d nvr -tAc "select 1"

# 3. Живые ли абоненты в базе
docker exec nvr-postgres-1 psql -U nvr -d nvr -tAc \
  "select count(*) from ps_endpoints"
```

**Причина 1: слишком длинный пароль базы.** Asterisk держит параметры
подключения в буферах по 64 байта (`MAX_DB_OPTION_SIZE` в
`res_config_pgsql.c`) и обрезает строку до 63 символов. Установщик раньше
генерировал 32 байта — это ровно 64 символа в hex, то есть пароль обрезался
на один символ и подключение не проходило. Проверяется так:

```bash
# полный пароль работает, а обрезанный до 63 — уже нет
PW=$(sudo grep '^DB_PASSWORD=' /opt/nvr/.env | cut -d= -f2)
docker run --rm --network host -e PGPASSWORD="${PW%?}" postgres:16-alpine \
  psql -h 127.0.0.1 -p 5434 -U nvr -d nvr -tAc "select 1"
# FATAL: password authentication failed for user "nvr"
```

Лечение: пароль базы не длиннее 63 символов (установщик теперь берёт
24 байта — 48 символов). Бэкенд при старте пишет в журнал ошибку, если
пароль в `DATABASE_URL` длиннее. Смена применяется так:

```bash
NEW=$(openssl rand -hex 24)
docker exec nvr-postgres-1 psql -U nvr -d nvr -c "ALTER USER nvr WITH PASSWORD '$NEW';"
sudo sed -i "s|^DB_PASSWORD=.*|DB_PASSWORD=$NEW|; \
             s|^DATABASE_URL=.*|DATABASE_URL=postgres://nvr:$NEW@localhost:5434/nvr?sslmode=disable|" /opt/nvr/.env
cd /opt/nvr && sudo docker compose up -d --no-deps --force-recreate backend
```

**Причина 2: порядок запуска.** Конфигурацию `res_pgsql.conf` пишет сервер при
старте. Если Asterisk поднялся **раньше** на доли секунды, он прочитал прежний
файл и держит старые параметры до перезапуска — в журнале та же ошибка при
верной базе. Признак: время файла `res_pgsql.conf` позже времени запуска
контейнера.

```bash
stat -c '%y' /opt/nvr/asterisk/config/res_pgsql.conf
docker inspect -f '{{.State.StartedAt}}' nvr-asterisk-1
docker restart nvr-asterisk-1   # после того как сервер записал конфиг
docker exec nvr-asterisk-1 asterisk -rx "realtime show pgsql status"
# Connected to nvr@127.0.0.1, port 5434 with username nvr
# docker exec nvr-asterisk-1 asterisk -rx "pjsip show endpoints"
```

**Причина 3: в устройствах прописан прежний адрес сервера.** После замены
роутера сервер может получить другой адрес, а панели и телефоны обращаются по
тому, который был записан при настройке, — и просто не шлют SIP-пакеты.
Проверка: в журнале Asterisk нет ни одного `REGISTER sip:`:

```bash
docker exec nvr-asterisk-1 asterisk -rx "pjsip set logger on"
sleep 40
docker exec nvr-asterisk-1 asterisk -rx "pjsip set logger off"
docker logs --since 45s nvr-asterisk-1 2>&1 | grep -c "REGISTER sip:"
```

Если ноль — верните серверу прежний адрес (второй адрес на интерфейсе
достаточно: устройства найдут сервер, а пробросы портов останутся как есть):

```bash
sudo nmcli connection modify "Профиль 1" +ipv4.addresses 192.168.1.49/24
sudo nmcli connection up "Профиль 1"
```
