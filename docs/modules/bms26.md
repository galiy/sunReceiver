# BMS через malina26 (пулер `bms26`)

ANT BMS и EnBMS переехали в ПАК «Малина26» в **единый тип BMS**: телеметрия снимается
одним пулером через HTTP-API, хранится одинаково. ANT и EnBMS больше не различаются в
хранении — тип BMS нужен только для **раскладки тревог/ошибок** (отдельный этап).

## Источник данных (API «Малина26»)

Хост/порт/пароль — тот же ПАК «Малина26», что и у метода `map=malina26` (см.
[`map-mppt.md`](map-mppt.md)). Авторизация — как у остальных ручек «Малины26»:
`POST /api/token {password}` → `Bearer` (переавторизация на 401).

- `GET /api/bms/devices` → `[{type:"bms", id, gen, serial, base, bms_type, source,
  framing, last_seen}]`. `bms_type` — `AntBMS-DSP` | `EnBMS-RS485` | `Growatt-Vektor` |
  `PACE-RS232` | `PACE-MODBUS` | `PACE-RS485(AB)` | `PACE-PYLON` | `VOLTRONIC` |
  `SCHNEIDER-ELECTRIC` (нужен для трактовки `alarm` и наличия MOS-ключей); `serial` —
  наш ID (`BASE-NNNNN`).
- `GET /api/bms/raw?id=<id>&gen=<gen>` → бинарный контракт **107 Б** (per slot);
  несовпадение `id+gen`/пустой слот → **404**.

Клиент и пулер — `cmd/sunreceiver/bms26.go`.

## Бинарный контракт (копия)

Контракт BMS **скопирован** в sunReceiver (не импортируется по сети/через replace),
чтобы сборка была самодостаточной:

- копия: **`internal/bmscontract/bmscontract.go`** (пакет
  `github.com/galiy/sunReceiver/internal/bmscontract`);
- **оригинал (bring-up)**:
  `https://github.com/galiy/malina-26/blob/main/daemons/lib/bmscontract/bmscontract.go`
  (модуль `github.com/galiy/malina-26/daemons`, локально —
  `../cleaning.malina/daemons/lib/bmscontract/bmscontract.go`);
- в шапке копии указаны origin и commit снимка.

Контракт развивается (**V2/V3**): при изменении оригинала **обновить копию**
(перенести оффсеты/поля и шапку), отдельного авто-подхвата нет. Декодер
`decodeBms26Contract` (`bms26.go`) вызывает `bmscontract.Decode` — правки оффсетов
делаются в пакете-копии, не в декодере. Тест `bms26_test.go` строит payload через
`bmscontract.Encode`, поэтому самодостаточен к версии.

Документация контракта (оригинал): `cleaning.malina/docs/bms-reader.md` §1 (раскладка
107 Б, big-endian), архитектура — `cleaning.malina/docs/bms-reader-arch.md` (§12),
типы и раскладка `alarm` — документация протоколов ANT/EnBMS (локальные материалы реверса).

Поля контракта (кратко): `cell_count`, `temp_count`, `flags` (charge/discharge MOS,
balancer), `cells_mv[16]`, `temps_dc[8]`, `current_da` (разряд «+», заряд «−»), `power_w`,
`soc_dp`, `soh_dp`, `cap_mah`, `remaining_mah`, `rated_mah`, `cycles`, `total_cv`,
`port_cv`, `balance_mask`, `mode` (канонический код в младшем байте), `alarm[19]`.

## Конфигурация

Отдельного раздела у BMS **нет** — используется общий блок **`map`**
(`host`, `port`, `password`, `serial`, необязательный `fallback_serial`): тот же
ПАК «Малина26», общий HTTP-клиент и токен (см. [`map-mppt.md`](map-mppt.md)).
Пулер BMS запускается автоматически, если раздел `map` активен
(`disabled=false`).

```json
"map": { "disabled": false, "host": "192.168.0.30", "port": 80,
         "password": "CHANGE_ME_PASSWORD", "serial": "12345",
         "fallback_serial": "67890" }
```

Отдельные разделы `antBms`/`enBms` и методы `rs485`/`malina` **удалены**.

## Хранение

Прежние legacy-ключи ANT/EnBMS удалены; теперь:

- **Redis current**: HASH `sunreceiver:bms26:current`, поле = `serial`, значение = JSON
  `bms26Snapshot`;
- **Redis series**: месячный ZSET `RedisTimeSeries `sunreceiver:ts:bms26:*`` (score = Unix-сек,
  member = JSON снимка; каждое снятое показание);
- **PG**: партиционированная колоночная `sunreceiver.bms26_averages_r`
  (`name`, `ts`, метаданные, скаляры-колонки) + дочерние `bms26_averages_r_cells`
  /`_temps`/`_alarm`(`name`, `ts`, `idx`, `v`) — массивы контракта по idx;
  5-минутные средние (`bms26_store.go`, `bms26_avg_r.go`).

Агрегация в 5-минутном баке (спека `bms-reader.md` §1): `flags`/`balance_mask`/`alarm` —
побитовое ИЛИ; `cells_*`/`temps_*`/`current`/`power`/`soc`/`soh`/`remaining`/`total`/
`port` — среднее; счётчики/ёмкости/`mode` — последнее; `cell_count`/`temp_count` —
последнее. Производные max/min/avg по ячейкам вычисляются, в контракте не хранятся.

Ключ устройства — `serial` (напр. `AntBMS-DSP-160-00001`, `EMU110110S-…`).

## Устойчивость потребителя (дубли, свежесть, ошибки)

Пулер `runBms26Poll` устойчив к дефектам источника и не «лечит» залипание данных
(это задача `bms-reader`). Контракт **107 Б**, `serial`, поля/параметры
`/api/bms/devices` и `/api/bms/raw` **не меняются**.

- **Дубли `serial` (R1).** Устройства не переименовываются, суффиксы не вводятся.
  Все успешно прочитанные снимки публикуются (series/средние), а в Redis `current`
  детерминированно выбирается снимок с **минимальным `id`** источника. Конфликт
  считается в метрике `dup_serial` (число лишних устройств сверх первого) и
  логируется с cooldown (`bms26WarnCooldown`, 60 с). В `bms26Snapshot` пишется
  `dup_serial_count`; UI показывает плашку «дубль serial».
  **Ограничение:** при дубле оба устройства идут в один ряд `serial` — возможное
  смешение значений остаётся принятым риском и ответственностью пользователя.
- **Свежесть (R2).** `last_seen` из `/api/bms/devices` хранится как
  `source_last_seen` **отдельно** от `timestamp` (время опроса sunReceiver). Если
  возраст `now - last_seen` больше `bms26StaleAfter` (**10 с**), снимок получает
  `stale=true`; он остаётся в `current` для индикации, но **не пишется** в series
  и 5-минутные средние (старое значение не выдаётся за новое измерение). Если
  `last_seen` отсутствует (`0`), снимок считается свежим — обратная совместимость.
  UI: баннер на `/bms/<name>` и плашка «устарело» на батарейках главной.
  **Очистка `current`.** Поле, данные которого не обновлялись дольше
  `bms26CurrentMaxAge` (**1 час**), удаляется из HASH `sunreceiver:bms26:current`
  (`PruneBms26Current`): возраст считается по `source_last_seen`, а при его
  отсутствии — по `timestamp` (времени опроса). Снимки старше часа не пишутся в
  `current`; чистка выполняется каждый тик опроса, в т.ч. при недоступном
  источнике (тогда удаляются поля, давно не обновлявшиеся).
- **404 / gen mismatch (R3).** Слот пропускается (список перечитывается на
  следующем цикле), счётчик `404`, предупреждение не чаще раза в 60 с.
- **5xx / сеть / таймауты (R4).** Backoff: 1, 2, 4, … до 30 с отдельно для списка
  устройств и для каждого raw-слота; сбрасывается первым успешным ответом.
  Счётчик `http_err`; лог — сводкой с cooldown.
- **Битый payload (R5).** Проверяется точная длина `bmscontract.Size` (107 Б) и
  ошибка `Decode`; точка пропускается, счётчик `decode_err`, предупреждение с
  cooldown.
- **Метрики (R6).** `GET /api/bms/health` →
  `{"stats": {devices, dup_serial, stale, 404, decode_err, http_err,
  last_poll, stale_after_sec}}`. `devices`/`dup_serial`/`stale` — состояние
  последнего опроса, остальные — накопленные события.
- **Тесты (R8).** `cmd/sunreceiver/bms26_poll_test.go`: дубли serial, старый/новый
  `last_seen`, 404, битый payload, пустой список, 5xx/таймаут с backoff,
  отсутствие роста лога на стабильном состоянии.

## Этапы

1. **Пулер и хранение** (сделано): сбор телеметрии в Redis + PG, чтобы статистика
   собиралась.
2. **UI** (сделано): страница BMS (`/bms/<serial>`), батарейки на главной (`/api/bms`)
   и графики деталей (`/api/bms/<serial>/series`) переведены на новый ключ `bms26` и
   единый тип. Снимок `bms26Snapshot` адаптируется в прежнюю форму `bmsDevice`
   (`bmsDeviceFromBms26`, `kind="bms26"`), поэтому страница/JS переиспользованы;
   legacy ANT/EnBMS-ключи не подмешиваются (их пулеры удалены).
2.5. **Тревоги/ошибки** (сделано): `alarm` (19 Б) трактуется по `bms_type`
   (`bms26_alarm.go`); человекочитаемые списки кладутся в `bms26Snapshot.alarms`
   (предупреждения), `.protections` (защиты) и `.malfunctions` (неисправности;
   Redis/PG, страница BMS) и группируются на странице по категориям.
   - **EnBMS**: ячейки (4 бита/ячейку: HVwarn/OVprot/LVwarn/UVprot), датчики (4 бита),
     одиночные warn (биты 96..99), `Ext_Bit` Byte0..5 (Warn/Protect). По-ячеечные и
     по-датчиковые маски (`cell_*_mask`/`temp_*_mask`) подсвечивают проблемные ячейки
     (красная рамка — защита, оранжевая — предупреждение) и датчики.
   - **PACE-RS232/MODBUS/RS485(AB)/PYLON**: общая раскладка — ячейки 0..63 и датчики
     64..87 (по 4 бита, как у EnBMS), Warning 88..103 → alarms, Protection 104..119 →
     protections, Fault 120..135 → malfunctions; по-ячеечные/по-датчиковые маски те же.
   - **Growatt-Vektor**: warning-биты 0..13 (`0x0022`, LSB-first) → alarms; MOS/балансира
     нет (блок ключей скрыт).
   - **VOLTRONIC**: warning 88..95 → alarms, protection 104..135 → protections (только
     документированные биты; reserved/PRES/BoostNRDY/CANID не показываются). MOS/балансира
     нет (блок ключей скрыт).
   - **SCHNEIDER-ELECTRIC**: алармов и MOS-ключей в протоколе нет (блок ключей скрыт).
   - **AntBMS**: коды MOS (charge/discharge/balancer); незнакомые коды не теряются
     (`code N`), нормальные состояния (balance 0/1/2/4, charge 0/1/4/15, discharge 0/1/11/15)
     авариями не считаются. `System log` — статусное слово, в тревоги не включается.
     По-ячеечных бит в alarm нет.
   - **MOS-ключи**: `flags` b0/b1/b2 = charge/discharge/balancer (1 — включён). Для
     типов без MOS (Growatt/SE/VOLTRONIC) блок «ключей и балансировки» не рисуется,
     чтобы не показывать ложное «ВЫКЛ».
   - Показ на странице BMS (`#bmsAlarms`, `renderAlarms` — раскладка по категориям),
     плюс режим (`mode`), номинальная ёмкость (`rated_mah`), напряжение пакета из
     контракта (`total_cv`) и напряжение порта (`port_cv`) плашками. Появление тревоги
     пишется в `device_errors` (`kind="bms"`, `device=serial`, только появление).
     Аварии объединяются по serial за один опрос (дубли источников R1 не дают
     повторов). `Warn` дедуплицируется окном 10 минут (`DeviceErrorSince`), `Protect`
     пишется по появлению; нормальные коды AntBMS (balance 0/1/2/4, charge 0/1/4/15,
     discharge 0/1/11/15) в историю не попадают — видно
     и в истории на странице BMS, и на общей странице «Ошибки» (`/errors`).
   - Тексты тревог переведены (ru/en/zh): i18n `i18n.js` переводит и сами фразы
     (`высокое напряжение…`, `защита от…`, одиночные warn, Ext_Bit), и подписи групп.
3. **Миграция истории** (сделано ранее): разовыми Python-скриптами перенесены ряды
   из
   старые ключи/таблицы (`sunreceiver:bms`, `enbms:*`, `bms_averages_r`/`enbms_averages_r`) в
   `sunreceiver:bms26:*`/`bms26_averages_r` (JSON приводится к форме `bms26Snapshot`;
   дедуп). Связка id: ANT — по ёмкости (`AntBms <cap> A/h` → `AntBMS-DSP-<cap>-NNNNN`),
   EnBMS — единственный MAC → единственный EnBMS-serial. Также перенесена **история
   ошибок** `device_errors`: живой kind — `bms`, `device` → serial.
   `current` не мигрируется (перезаписывается пулером). Старые данные удалены
   (старые ключи/таблицы и строки `device_errors`). В бинарнике миграций нет
   (правило проекта: миграции — только скриптами).

## Связанные документы

- [`docs/bms-reader.md` (malina-26)](../../cleaning.malina/docs/bms-reader.md) — контракт и общие циклы;
- [`docs/bms-reader-arch.md` (malina-26)](../../cleaning.malina/docs/bms-reader-arch.md) — архитектура;
- [`map-mppt.md`](map-mppt.md) — клиент «Малина26» (token/Bearer), общий с BMS;
- Легаси-модули ANT/EnBMS удалены; остаётся единый BMS26.
